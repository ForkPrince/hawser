package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubSystemd replaces the systemctl runner and availability probe, returning
// a recorder for the invocations and a restore function.
func stubSystemd(t *testing.T, showOutput func(unit string) (string, error)) (calls *[]string, restore func()) {
	t.Helper()
	var recorded []string
	origRun := systemctlRun
	origAvail := systemdAvailable
	systemdAvailable = func() bool { return true }
	systemctlRun = func(ctx context.Context, user bool, args ...string) ([]byte, error) {
		prefix := "system"
		if user {
			prefix = "user"
		}
		recorded = append(recorded, prefix+" "+strings.Join(args, " "))
		// Emulate an unreachable user manager, as on a root-run agent.
		if user {
			return nil, errors.New("Failed to connect to bus: No medium found")
		}
		if args[0] == "show" {
			out, err := showOutput(args[1])
			if err != nil {
				return nil, err
			}
			return []byte(out), nil
		}
		return nil, nil
	}
	return &recorded, func() {
		systemctlRun = origRun
		systemdAvailable = origAvail
	}
}

func loadedUnit(dir string) func(string) (string, error) {
	return func(unit string) (string, error) {
		if unit == "podman-compose@4get.service" {
			return "loaded\n" + dir + "\n", nil
		}
		return "", fmt.Errorf("Unit %s could not be found.", unit)
	}
}

func TestFindComposeUnitMatchesWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, restore := stubSystemd(t, loadedUnit(resolved))
	defer restore()

	unit := findComposeUnit(context.Background(), dir, "4get")
	if unit == nil {
		t.Fatal("no unit found")
	}
	if unit.Name != "podman-compose@4get.service" || unit.User {
		t.Fatalf("unit = %+v, want system podman-compose@4get.service", unit)
	}
}

func TestFindComposeUnitRejectsDifferentWorkingDirectory(t *testing.T) {
	_, restore := stubSystemd(t, loadedUnit("/etc/compose/4get"))
	defer restore()

	if unit := findComposeUnit(context.Background(), t.TempDir(), "4get"); unit != nil {
		t.Fatalf("unit = %+v, want nil (WorkingDirectory mismatch)", unit)
	}
}

func TestFindComposeUnitRejectsUnsafeProjectName(t *testing.T) {
	calls, restore := stubSystemd(t, loadedUnit(t.TempDir()))
	defer restore()

	if unit := findComposeUnit(context.Background(), t.TempDir(), "a; rm -rf /"); unit != nil {
		t.Fatalf("unit = %+v, want nil (unsafe name)", unit)
	}
	if len(*calls) != 0 {
		t.Fatalf("systemctl called for unsafe name: %v", *calls)
	}
}

func TestFindComposeUnitNilWithoutSystemd(t *testing.T) {
	origAvail := systemdAvailable
	systemdAvailable = func() bool { return false }
	defer func() { systemdAvailable = origAvail }()

	if unit := findComposeUnit(context.Background(), t.TempDir(), "4get"); unit != nil {
		t.Fatalf("unit = %+v, want nil (no systemd)", unit)
	}
}

func TestFindComposeUnitSkipsUserScopeWithoutRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	calls, restore := stubSystemd(t, loadedUnit(t.TempDir()))
	defer restore()

	findComposeUnit(context.Background(), t.TempDir(), "4get")
	for _, call := range *calls {
		if strings.HasPrefix(call, "user ") {
			t.Fatalf("user scope probed without XDG_RUNTIME_DIR: %v", *calls)
		}
	}
}

func TestFindComposeUnitProbesUserScopeWithRuntimeDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1000")
	calls, restore := stubSystemd(t, loadedUnit(t.TempDir()))
	defer restore()

	findComposeUnit(context.Background(), t.TempDir(), "4get")
	for _, call := range *calls {
		if strings.HasPrefix(call, "user ") {
			return
		}
	}
	t.Fatalf("user scope not probed with XDG_RUNTIME_DIR set: %v", *calls)
}

// TestExecuteDownFindsUnitViaStacksDir: a down request that carries neither
// files nor WorkDir still resolves the project directory from STACKS_DIR, so
// the owning unit is found and stopped.
func TestExecuteDownFindsUnitViaStacksDir(t *testing.T) {
	dir := t.TempDir()
	stackDir := filepath.Join(dir, "4get")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(stackDir)
	if err != nil {
		t.Fatal(err)
	}
	calls, restore := stubSystemd(t, loadedUnit(resolved))
	defer restore()

	c := trueComposeClient()
	c.stacksDir = dir
	res, execErr := c.Execute(context.Background(), &ComposeOperation{
		Operation:   "down",
		ProjectName: "4get",
	}, nil)
	if execErr != nil {
		t.Fatalf("Execute: %v", execErr)
	}
	if !res.Success {
		t.Fatalf("Success = false, error = %q", res.Error)
	}
	want := "system stop podman-compose@4get.service"
	for _, call := range *calls {
		if call == want {
			return
		}
	}
	t.Fatalf("systemctl calls = %v, want %q", *calls, want)
}

// trueComposeClient returns a ComposeClient whose compose binary is the unix
// "true" command: every compose invocation succeeds silently, so tests can
// exercise Execute's systemd routing without a container runtime.
func trueComposeClient() *ComposeClient {
	return &ComposeClient{composeCmd: "true", composeChecked: true}
}

func TestExecuteUpResyncsUnit(t *testing.T) {
	dir := t.TempDir()
	resolved, _ := filepath.EvalSymlinks(dir)
	calls, restore := stubSystemd(t, loadedUnit(resolved))
	defer restore()

	c := trueComposeClient()
	res, err := c.Execute(context.Background(), &ComposeOperation{
		Operation:   "up",
		ProjectName: "4get",
		WorkDir:     dir,
	}, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("Success = false, error = %q", res.Error)
	}
	if !strings.Contains(res.Output, "systemctl restart podman-compose@4get.service") {
		t.Fatalf("Output = %q, want resync note", res.Output)
	}
	want := "system restart podman-compose@4get.service"
	for _, call := range *calls {
		if call == want {
			return
		}
	}
	t.Fatalf("systemctl calls = %v, want %q", *calls, want)
}

func TestExecuteDownStopsUnit(t *testing.T) {
	dir := t.TempDir()
	resolved, _ := filepath.EvalSymlinks(dir)
	calls, restore := stubSystemd(t, loadedUnit(resolved))
	defer restore()

	c := trueComposeClient()
	res, _ := c.Execute(context.Background(), &ComposeOperation{
		Operation:   "down",
		ProjectName: "4get",
		WorkDir:     dir,
	}, nil)
	if !res.Success {
		t.Fatalf("Success = false, error = %q", res.Error)
	}
	want := "system stop podman-compose@4get.service"
	for _, call := range *calls {
		if call == want {
			return
		}
	}
	t.Fatalf("systemctl calls = %v, want %q", *calls, want)
}

func TestExecuteResyncFailureFailsResult(t *testing.T) {
	dir := t.TempDir()
	resolved, _ := filepath.EvalSymlinks(dir)
	var recorded []string
	origRun := systemctlRun
	origAvail := systemdAvailable
	systemdAvailable = func() bool { return true }
	systemctlRun = func(ctx context.Context, user bool, args ...string) ([]byte, error) {
		recorded = append(recorded, strings.Join(args, " "))
		if args[0] == "show" {
			return []byte("loaded\n" + resolved + "\n"), nil
		}
		return []byte("Job for podman-compose@4get.service failed"), errors.New("exit status 1")
	}
	defer func() { systemctlRun, systemdAvailable = origRun, origAvail }()

	c := trueComposeClient()
	res, _ := c.Execute(context.Background(), &ComposeOperation{
		Operation:   "up",
		ProjectName: "4get",
		WorkDir:     dir,
	}, nil)
	if res.Success {
		t.Fatal("Success = true, want false when systemctl restart fails")
	}
	if !strings.Contains(res.Error, "systemd resync failed") {
		t.Fatalf("Error = %q, want resync failure", res.Error)
	}
}

func TestExecuteSkipsSystemdWhenOff(t *testing.T) {
	dir := t.TempDir()
	resolved, _ := filepath.EvalSymlinks(dir)
	calls, restore := stubSystemd(t, loadedUnit(resolved))
	defer restore()

	c := trueComposeClient()
	c.SetSystemdMode("off")
	res, _ := c.Execute(context.Background(), &ComposeOperation{
		Operation:   "up",
		ProjectName: "4get",
		WorkDir:     dir,
	}, nil)
	if !res.Success {
		t.Fatalf("Success = false, error = %q", res.Error)
	}
	if len(*calls) != 0 {
		t.Fatalf("systemctl called with mode off: %v", *calls)
	}
}

func TestExecuteSkipsSystemdForUnmanagedProject(t *testing.T) {
	dir := t.TempDir()
	resolved, _ := filepath.EvalSymlinks(dir)
	calls, restore := stubSystemd(t, loadedUnit(resolved))
	defer restore()

	c := trueComposeClient()
	res, _ := c.Execute(context.Background(), &ComposeOperation{
		Operation:   "up",
		ProjectName: "other",
		WorkDir:     dir,
	}, nil)
	if !res.Success {
		t.Fatalf("Success = false, error = %q", res.Error)
	}
	for _, call := range *calls {
		if strings.HasPrefix(call, "system restart") || strings.HasPrefix(call, "system stop") {
			t.Fatalf("lifecycle systemctl call for unmanaged project: %v", *calls)
		}
	}
}
