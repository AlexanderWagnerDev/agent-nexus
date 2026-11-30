package host

import (
	"os"
	"testing"
)

func TestMaintenanceGateBlocksRunsAndIgnoresStaleOwners(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)

	if err := SetMaintenance(os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if !MaintenanceHeld() {
		t.Fatal("live maintenance gate was not observed")
	}

	d := &Daemon{
		runs:         map[string]*Run{},
		structured:   map[string]*StructuredRun{},
		codexRuns:    map[string]*CodexRun{},
		acpRuns:      map[string]*ACPRun{},
		starting:     map[string]bool{},
		startingRuns: map[string]bool{},
	}
	if err := d.reserveRunLocked("echo:new:test", "run-1"); err != errRunMaintenance {
		t.Fatalf("run reservation during maintenance = %v, want %v", err, errRunMaintenance)
	}

	if err := ClearMaintenance(); err != nil {
		t.Fatal(err)
	}
	if MaintenanceHeld() {
		t.Fatal("cleared maintenance gate was still observed")
	}
	if err := d.reserveRunLocked("echo:new:test", "run-1"); err != nil {
		t.Fatalf("run reservation after maintenance = %v", err)
	}

	// A crashed installer leaves a dead PID; the gate must not block the host.
	if err := SetMaintenance(1 << 30); err != nil {
		t.Fatal(err)
	}
	if MaintenanceHeld() {
		t.Fatal("stale maintenance gate blocked the host")
	}
	path, err := maintenancePath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("stale maintenance file was not removed")
	}
}
