//go:build !windows

package host

import (
	"strings"
	"testing"
)

func TestSystemdRunArgs(t *testing.T) {
	t.Setenv("HOME", "/root")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NEXUSD_CONFIG", "")

	system := systemdRunArgs(true, "unit", "/usr/local/bin/nexusd", []string{"update", "--verify-rollback"})
	exeAt, setenvAt := -1, -1
	for i, arg := range system {
		switch arg {
		case "/usr/local/bin/nexusd":
			exeAt = i
		case "--setenv=HOME=/root":
			setenvAt = i
		}
	}
	if strings.Contains(strings.Join(system, " "), "--user") {
		t.Fatalf("system watchdog must use the system manager, not --user: %v", system)
	}
	// The transient unit has no login environment; without HOME ConfigDir()
	// fails and the watchdog cannot read or write its verification result.
	if setenvAt < 0 {
		t.Fatalf("system watchdog must forward HOME: %v", system)
	}
	if exeAt < 0 || exeAt < setenvAt {
		t.Fatalf("systemd-run flags must precede the executable: %v", system)
	}

	user := systemdRunArgs(false, "unit", "/home/me/nexusd", nil)
	if len(user) == 0 || user[0] != "--user" {
		t.Fatalf("per-user watchdog must select the user manager: %v", user)
	}
	if strings.Contains(strings.Join(user, " "), "--setenv") {
		t.Fatalf("per-user watchdog already inherits the session environment: %v", user)
	}
}
