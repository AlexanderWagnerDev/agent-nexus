package host

import (
	"errors"
	"os"
	"testing"
)

func TestMaintenanceGateOwnershipAndStaleOwners(t *testing.T) {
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
	if err := SetMaintenance(os.Getpid() + 1); err != errMaintenanceBusy {
		t.Fatalf("second installer acquired a live gate: %v", err)
	}
	if err := ClearMaintenance(os.Getpid()+1, false); !errors.Is(err, errMaintenanceOwner) {
		t.Fatalf("non-owner cleared the gate: %v", err)
	}
	if !MaintenanceHeld() {
		t.Fatal("non-owner clear removed the live gate")
	}

	if err := ClearMaintenance(os.Getpid(), false); err != nil {
		t.Fatal(err)
	}
	if MaintenanceHeld() {
		t.Fatal("cleared maintenance gate was still observed")
	}
	if err := d.reserveRunLocked("echo:new:test", "run-1"); err != nil {
		t.Fatalf("run reservation after maintenance = %v", err)
	}

	// A crashed installer leaves a dead PID; the gate must not block the host
	// and the next install may replace it.
	if err := SetMaintenance(1 << 30); err != nil {
		t.Fatal(err)
	}
	if MaintenanceHeld() {
		t.Fatal("stale maintenance gate blocked the host")
	}
	if err := SetMaintenance(os.Getpid()); err != nil {
		t.Fatalf("cannot replace a stale gate: %v", err)
	}
	if !MaintenanceHeld() {
		t.Fatal("replaced gate was not observed")
	}
	if err := ClearMaintenance(os.Getpid(), false); err != nil {
		t.Fatal(err)
	}
}
