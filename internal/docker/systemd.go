package docker

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Finsys/hawser/internal/log"
)

// systemdUnit identifies a systemd unit that owns a compose project's
// lifecycle (e.g. podman-compose@4get.service).
type systemdUnit struct {
	Name string
	User bool // managed by the per-user systemd manager (systemctl --user)
}

// validUnitNameRegex guards the unit name passed to systemctl. Project names
// come from Dockhand, so keep the character set tight.
var validUnitNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_.@-]+$`)

// systemctlRun executes systemctl and returns its combined output. A package
// var so tests can stub it.
var systemctlRun = func(ctx context.Context, user bool, args ...string) ([]byte, error) {
	argv := append([]string{}, args...)
	if user {
		argv = append([]string{"--user"}, argv...)
	}
	cmd := exec.CommandContext(ctx, "systemctl", argv...)
	// Inherit the full environment: systemctl --user reaches the user manager
	// via XDG_RUNTIME_DIR/DBUS_SESSION_BUS_ADDRESS, which the sanitized
	// compose environment deliberately drops.
	cmd.Env = os.Environ()
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// systemdAvailable reports whether this host is booted under systemd and
// systemctl is callable. Both must hold: hawser also ships as a container
// image, where neither is true. A package var so tests can stub it.
var systemdAvailable = func() bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	return true
}

// findComposeUnit returns the systemd unit owning the compose project in
// projectDir, or nil when none does. Matching is strict: the unit must be
// named podman-compose@<project> or docker-compose@<project> AND have a
// WorkingDirectory that resolves to projectDir. A name-only match is not
// enough — Dockhand's stacks directory and an operator-maintained unit can
// legitimately share a project name while managing different directories.
func findComposeUnit(ctx context.Context, projectDir, projectName string) *systemdUnit {
	if !systemdAvailable() || !validUnitNameRegex.MatchString(projectName) {
		return nil
	}

	absDir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil
	}
	wantDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil
	}
	wantDir = filepath.Clean(wantDir)

	candidates := []string{
		fmt.Sprintf("podman-compose@%s.service", projectName),
		fmt.Sprintf("docker-compose@%s.service", projectName),
	}

	for _, user := range []bool{false, true} {
		// systemctl --user reaches the per-user manager through
		// $XDG_RUNTIME_DIR/bus; without it every probe can only fail with
		// "Failed to connect to bus", so skip the whole scope.
		if user && os.Getenv("XDG_RUNTIME_DIR") == "" {
			continue
		}
		for _, name := range candidates {
			out, err := systemctlRun(ctx, user, "show", name, "-p", "LoadState,WorkingDirectory", "--value")
			if err != nil {
				// Unknown unit, or no reachable user manager (e.g. root
				// probing another user's bus).
				continue
			}
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) < 2 || strings.TrimSpace(lines[0]) != "loaded" {
				continue
			}
			unitDir := strings.TrimSpace(lines[1])
			if unitDir == "" {
				continue
			}
			if resolved, err := filepath.EvalSymlinks(unitDir); err == nil {
				unitDir = resolved
			}
			if filepath.Clean(unitDir) != wantDir {
				log.Debugf("Compose: unit %s manages %s, not %s — skipping", name, unitDir, wantDir)
				continue
			}
			return &systemdUnit{Name: name, User: user}
		}
	}
	return nil
}

// control runs a systemctl lifecycle verb (restart, stop) against the unit.
func (u *systemdUnit) control(ctx context.Context, verb string) (string, error) {
	out, err := systemctlRun(ctx, u.User, verb, u.Name)
	return strings.TrimSpace(string(out)), err
}
