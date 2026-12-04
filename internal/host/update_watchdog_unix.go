//go:build !windows

package host

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// spawnDetachedWatchdog starts a copy of the previous binary outside the
// service's cgroup where possible. systemd-run's transient timer survives the
// restart of the daemon unit; the Setsid fallback covers hosts without
// systemd-run (for example macOS).
func spawnDetachedWatchdog(exe string, args []string) error {
	if runtime.GOOS == "linux" {
		if path, err := exec.LookPath("systemd-run"); err == nil {
			unit := fmt.Sprintf("agentnexus-update-verify-%d", time.Now().UnixNano())
			runArgs := systemdRunArgs(linuxServiceIsSystem(), unit, exe, args)
			cmd := exec.Command(path, runArgs...)
			// Run, not Start: systemd-run reports "Failed to connect to bus"
			// through its exit status, and a silently non-existent watchdog
			// would remove the rollback guarantee.
			if err := cmd.Run(); err == nil {
				return nil
			}
		}
	}
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// systemdRunArgs builds the transient unit command. A system-scope unit inherits
// no login environment, so the config-directory variables the watchdog needs to
// read runtime status and write its result must be forwarded explicitly.
func systemdRunArgs(system bool, unit, exe string, args []string) []string {
	runArgs := []string{"--collect", "--unit", unit, "--on-active=5s"}
	if system {
		for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "NEXUSD_CONFIG"} {
			if value := os.Getenv(name); value != "" {
				runArgs = append(runArgs, "--setenv="+name+"="+value)
			}
		}
	} else {
		runArgs = append([]string{"--user"}, runArgs...)
	}
	runArgs = append(runArgs, exe)
	return append(runArgs, args...)
}

func serviceNeedsRecovery() bool {
	switch runtime.GOOS {
	case "linux":
		ctl := []string{"systemctl"}
		if !linuxServiceIsSystem() {
			ctl = append(ctl, "--user")
		}
		out, err := exec.Command(ctl[0], append(ctl[1:], "is-active", serviceUnitName)...).Output()
		state := strings.TrimSpace(string(out))
		if state == "failed" || state == "activating" || state == "reloading" || state == "deactivating" {
			return true
		}
		// An unknown job means the unit disappeared; only treat that as a
		// failure when the command itself failed for a reason other than a
		// deliberately inactive service.
		return err != nil && state != "inactive" && state != "unknown"
	case "darwin":
		// The runtime check has already failed. Restoring the last known-good
		// binary is safer than leaving an unreachable host after an update.
		return true
	}
	return false
}
