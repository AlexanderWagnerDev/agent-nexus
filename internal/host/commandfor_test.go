package host

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCmdUnsafe(t *testing.T) {
	safe := []string{
		"C:\\Program Files (x86)\\nodejs\\npm.cmd",
		"claude.cmd",
		"--resume",
		"3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6a7b",
		"127.0.0.1",
		"--hostname",
		"C:\\Users\\dev\\project",
	}
	for _, arg := range safe {
		if bad, ok := cmdUnsafe([]string{arg}); ok {
			t.Errorf("cmdUnsafe(%q) = %q, true; want false", arg, bad)
		}
	}
	unsafe := []string{"a&calc", "a|b", "a>b", "a<b", "a^b", `a"b`, "%PATH%", "a\rb", "a\nb"}
	for _, arg := range unsafe {
		if bad, ok := cmdUnsafe([]string{"--flag", arg}); !ok || bad != arg {
			t.Errorf("cmdUnsafe(%q) = %q, %v; want %q, true", arg, bad, ok, arg)
		}
	}
}

func TestCommandForKeepsCmdShimArguments(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip(".cmd launchers only run on Windows")
	}
	// Regression guard for the shape of the launcher line: a .cmd shim must be
	// started through cmd.exe with the script path and the arguments after it.
	// The spaced-path limitation is documented at commandFor; this test pins the
	// argument forwarding that a shim's %* relies on.
	dir := t.TempDir()
	counter := filepath.Join(dir, "counter.exe")
	if out, err := exec.Command("go", "build", "-o", counter, "./testdata/argcounter").CombinedOutput(); err != nil {
		t.Skipf("cannot build the argument counter: %v %s", err, out)
	}
	shim := filepath.Join(dir, "forward.cmd")
	if err := os.WriteFile(shim, []byte("@echo off\r\n\""+counter+"\" %*\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	name, args, err := commandFor(shim, []string{"hello world", "plain"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("shim launcher failed: %v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != `argc=2 [0]="hello world" [1]="plain"` {
		t.Fatalf("shim arguments were not preserved: %s", got)
	}
}

func TestPowerShellPathPrefersPowerShell7(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip(".ps1 shims only run on Windows")
	}
	t.Setenv("PATH", t.TempDir())
	programFiles := t.TempDir()
	t.Setenv("ProgramFiles", programFiles)
	t.Setenv("ProgramW6432", "")
	want := filepath.Join(programFiles, "PowerShell", "7", "pwsh.exe")
	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	got, args, err := commandFor(`C:\tools\agent.ps1`, []string{"--version"})
	if err != nil {
		t.Fatal(err)
	}
	if got != want || len(args) == 0 || args[len(args)-1] != "--version" {
		t.Fatalf("commandFor(.ps1) = %q, %q; want %q", got, args, want)
	}
}
