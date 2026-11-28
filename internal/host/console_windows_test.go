//go:build windows

package host

import (
	"context"
	"testing"
)

const createNoWindow = 0x08000000

// TestVersionCommandUsesHiddenWindow pins the flags on the exact command that
// every inventory refresh uses. A console-less parent (the scheduled daemon)
// otherwise allocates a visible cmd.exe window for each .cmd agent.
func TestVersionCommandUsesHiddenWindow(t *testing.T) {
	cmd, err := newVersionCommand(context.Background(), "agent.cmd", []string{"--version"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("version command has no SysProcAttr")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("version command does not set HideWindow")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Fatalf("version command CreationFlags = %#x, want CREATE_NO_WINDOW", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.Path == "" || len(cmd.Args) < 2 {
		t.Fatalf("version command is incomplete: %+v", cmd)
	}
}
