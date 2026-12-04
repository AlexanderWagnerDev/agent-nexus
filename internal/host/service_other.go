//go:build !windows

package host

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

func windowsTaskService(action, exe string) error {
	return fmt.Errorf("windows task service is not available on this platform")
}

func serviceInstalled() bool {
	switch runtime.GOOS {
	case "linux":
		system := linuxServiceIsSystem()
		if !system {
			unit, ok := userUnitPath()
			if !ok {
				return false
			}
			if _, err := os.Stat(unit); err != nil {
				return false
			}
		}
		return systemctlCmd(system, "is-enabled", "--quiet", serviceUnitName) == nil
	case "darwin":
		home, _ := os.UserHomeDir()
		plist := filepath.Join(home, "Library", "LaunchAgents", "dev.agentnexus.nexusd.plist")
		_, err := os.Stat(plist)
		return err == nil
	}
	return false
}
