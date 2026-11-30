package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// maintenanceFile marks an external install in progress. The installer creates
// it before it reads runtime.json and stops the service; the daemon refuses to
// start new runs while it exists. A lock whose owner died is ignored, so a
// crashed installer cannot block the host forever.
const maintenanceFile = "maintenance.lock"

// maintenanceMaxAge is a PID-reuse safety net, not a live-install timeout.
const maintenanceMaxAge = 24 * time.Hour

var (
	errMaintenanceBusy  = errors.New("another installer holds the maintenance gate")
	errMaintenanceOwner = errors.New("maintenance gate is owned by another process")
)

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

func readMaintenanceLock() (maintenanceLock, bool) {
	path, err := maintenancePath()
	if err != nil {
		return maintenanceLock{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return maintenanceLock{}, false
	}
	var lock maintenanceLock
	if json.Unmarshal(data, &lock) != nil {
		return maintenanceLock{}, false
	}
	return lock, true
}

func maintenanceLive(lock maintenanceLock) bool {
	return lock.PID > 0 && time.Since(lock.CreatedAt) <= maintenanceMaxAge && processAlive(lock.PID)
}

// acquireMaintenanceClaim serializes gate publication and removal across
// installer processes. The critical section is tiny; a claim older than 30s is
// assumed to belong to a crashed process.
func acquireMaintenanceClaim() (func(), error) {
	path, err := maintenancePath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	claim := path + ".claim"
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := os.Mkdir(claim, 0o700); err == nil {
			return func() { _ = os.Remove(claim) }, nil
		} else if !os.IsExist(err) {
			return nil, err
		}
		if st, err := os.Stat(claim); err == nil && time.Since(st.ModTime()) > 30*time.Second {
			_ = os.Remove(claim)
			continue
		}
		if time.Now().After(deadline) {
			return nil, errMaintenanceBusy
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// SetMaintenance creates the install gate. pid must be a living process that
// lasts for the whole install, normally the installer itself.
func SetMaintenance(pid int) error {
	release, err := acquireMaintenanceClaim()
	if err != nil {
		return err
	}
	defer release()

	if existing, ok := readMaintenanceLock(); ok && existing.PID != pid && maintenanceLive(existing) {
		return errMaintenanceBusy
	}
	path, err := maintenancePath()
	if err != nil {
		return err
	}
	data, err := json.Marshal(maintenanceLock{PID: pid, CreatedAt: time.Now().UTC()})
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, pid)
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClearMaintenance removes the gate only when pid owns it, unless force is set.
// Another installer's live gate is left in place.
func ClearMaintenance(pid int, force bool) error {
	release, err := acquireMaintenanceClaim()
	if err != nil {
		return err
	}
	defer release()

	existing, ok := readMaintenanceLock()
	if !ok {
		return nil
	}
	if !force && existing.PID != pid {
		return errMaintenanceOwner
	}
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
// runs. A stale file is ignored and left for the next SetMaintenance to replace.
func MaintenanceHeld() bool {
	return maintenanceHeld()
}

func maintenanceHeld() bool {
	lock, ok := readMaintenanceLock()
	return ok && maintenanceLive(lock)
}
