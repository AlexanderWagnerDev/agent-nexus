//go:build !windows

package host

import (
	"fmt"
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
			runArgs := []string{"--collect", "--unit", unit, "--on-active=5s"}
			// A system unit must spawn a system-scope timer; --user would use
			// the user manager that does not exist on these hosts.
			if !linuxServiceIsSystem() {
				runArgs = append([]string{"--user"}, runArgs...)
			}
			runArgs = append(runArgs, exe)
			runArgs = append(runArgs, args...)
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
