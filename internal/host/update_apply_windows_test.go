//go:build windows

package host

import (
	"strings"
	"testing"
)

func TestWindowsUpdateScriptStopsOnlyTargetBinary(t *testing.T) {
	script := windowsUpdateApplyScript
	if strings.Contains(script, "/F /IM") {
		t.Fatal("update helper must not kill processes by image name")
	}
	for _, want := range []string{
		"function Stop-TargetProcess",
		"Get-Process -Name $name",
		"taskkill.exe /F /PID $proc.Id",
		"-ieq $want",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("update helper script is missing %q", want)
		}
	}
	if strings.Count(script, "Stop-TargetProcess") < 3 {
		t.Fatal("apply and rollback paths must both call Stop-TargetProcess")
	}
}
