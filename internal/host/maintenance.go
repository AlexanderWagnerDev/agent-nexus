package host

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// maintenanceFile marks an external install in progress. The installer creates
// it before it reads runtime.json and stops the service; the daemon refuses to
// start new runs while it exists. A lock whose owner died is ignored and
// removed, so a crashed installer cannot block the host forever.
const maintenanceFile = "maintenance.lock"

const maintenanceMaxAge = time.Hour

type maintenanceLock struct {
	PID       int       `json:"pid"`
	CreatedAt time.Time `json:"created_at"`
}

func maintenancePath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, maintenanceFile), nil
}

// SetMaintenance creates the install gate. pid must be a living process that
// lasts for the whole install, normally the installer itself.
func SetMaintenance(pid int) error {
	path, err := maintenancePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(maintenanceLock{PID: pid, CreatedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func ClearMaintenance() error {
	path, err := maintenancePath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// MaintenanceHeld reports whether a live external install currently blocks new
// runs. A stale file is removed.
func MaintenanceHeld() bool {
	return maintenanceHeld()
}

func maintenanceHeld() bool {
	path, err := maintenancePath()
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var lock maintenanceLock
	if json.Unmarshal(data, &lock) != nil || lock.PID <= 0 ||
		time.Since(lock.CreatedAt) > maintenanceMaxAge || !processAlive(lock.PID) {
		_ = os.Remove(path)
		return false
	}
	return true
}
