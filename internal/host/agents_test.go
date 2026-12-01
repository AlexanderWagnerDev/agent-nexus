package host

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

// An agent installed after the daemon started is not on the process PATH yet.
// The fallback must still find it in the installer's per-user directory.
func TestFindAgentBinaryFindsUserInstallDir(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var dir string
	if runtime.GOOS == "windows" {
		appData := t.TempDir()
		t.Setenv("APPDATA", appData)
		dir = filepath.Join(appData, "npm")
	} else {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir = filepath.Join(home, ".local", "bin")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "opencode"
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	want := filepath.Join(dir, name)
	if err := os.WriteFile(want, []byte("@echo off\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := findAgentBinary(agentSpec{name: "opencode", binary: "opencode"}, []string{dir})
	if !ok || got != want {
		t.Fatalf("findAgentBinary = %q, %v; want %q", got, ok, want)
	}
	if !sliceContains(agentSearchDirs(), dir) {
		t.Fatalf("install directory %q missing from the search path", dir)
	}
}

func TestFindAgentBinaryRejectsNonExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves executables by extension")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte("not a program"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := findAgentBinary(agentSpec{name: "opencode", binary: "opencode"}, []string{dir}); ok {
		t.Fatal("a non-executable file was accepted as an agent binary")
	}
}

func TestFindAgentBinaryUsesCursorAlias(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var dir string
	if runtime.GOOS == "windows" {
		appData := t.TempDir()
		t.Setenv("APPDATA", appData)
		dir = filepath.Join(appData, "npm")
	} else {
		home := t.TempDir()
		t.Setenv("HOME", home)
		dir = filepath.Join(home, ".local", "bin")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "agent"
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("@echo off\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := findAgentBinary(agentSpec{name: "cursor", binary: "cursor-agent", aliases: []string{"agent"}}, []string{dir}); !ok {
		t.Fatal("cursor was not found through its agent alias")
	}
}

func TestFindAgentBinaryRejectsForeignAlias(t *testing.T) {
	isolatePath(t)
	dir := t.TempDir()
	writeFakeAgent(t, dir, "agent", "grok 1.0.24")
	spec := agentSpec{name: "cursor", binary: "cursor-agent", aliases: []string{"agent"}, rejectVersion: []string{"grok"}}
	if path, ok := findAgentBinary(spec, []string{dir}); ok {
		t.Fatalf("grok's agent binary was accepted as cursor: %q", path)
	}

	dir = t.TempDir()
	writeFakeAgent(t, dir, "agent", "cursor 2025.10.01")
	if path, ok := findAgentBinary(spec, []string{dir}); !ok {
		t.Fatalf("cursor's agent alias in %q was not found", dir)
	} else if path == "" {
		t.Fatal("empty cursor path")
	}
}

func TestFindAgentBinaryRequiresCopilotIdentity(t *testing.T) {
	isolatePath(t)
	spec := agentSpec{name: "copilot", binary: "copilot", requireVersion: []string{"copilot"}, rejectVersion: []string{"was not found"}, versionArgs: []string{"version"}}
	dir := t.TempDir()
	writeFakeAgent(t, dir, "copilot", "GitHub Copilot CLI 0.0.369")
	if path, ok := findAgentBinary(spec, []string{dir}); !ok || path == "" {
		t.Fatalf("copilot CLI was not found in %q", dir)
	}

	// The VS Code shim is also called `copilot` and prints "was not found".
	dir = t.TempDir()
	writeFakeAgent(t, dir, "copilot", "GitHub Copilot CLI was not found. Run copilot in a terminal to install it.")
	if path, ok := findAgentBinary(spec, []string{dir}); ok {
		t.Fatalf("the VS Code shim was accepted as Copilot CLI: %q", path)
	}
}

func TestVersionWithCachesUntilBinaryChanges(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(t.TempDir(), "runs.txt")
	t.Setenv("COUNTER", counter)
	path := writeVersionAgent(t, dir, "v1")

	if got := versionWith(path, []string{"--version"}, 5*time.Second); got != "v1" {
		t.Fatalf("version = %q, want v1", got)
	}
	if got := versionWith(path, []string{"--version"}, 5*time.Second); got != "v1" {
		t.Fatalf("cached version = %q, want v1", got)
	}
	if runs := countRuns(t, counter); runs != 1 {
		t.Fatalf("unchanged binary ran %d times, want 1", runs)
	}

	path = writeVersionAgent(t, dir, "v2-long")
	if got := versionWith(path, []string{"--version"}, 5*time.Second); got != "v2-long" {
		t.Fatalf("updated version = %q, want v2-long", got)
	}
	if runs := countRuns(t, counter); runs != 2 {
		t.Fatalf("changed binary ran %d times, want 2", runs)
	}
}

func writeVersionAgent(t *testing.T, dir, version string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, "agent.cmd")
		body := "@echo x>>\"%COUNTER%\"\r\n@echo " + version + "\r\n"
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := filepath.Join(dir, "agent")
	body := "#!/bin/sh\nprintf 'x\\n' >> \"$COUNTER\"\necho " + version + "\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func countRuns(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "x")
}

func TestAgentSearchDirsIncludesPackageManagerDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dirs := agentSearchDirs()
	for _, want := range []string{
		filepath.Join(home, ".local", "share", "pnpm"),
		filepath.Join(home, ".local", "share", "mise", "shims"),
	} {
		if !sliceContains(dirs, want) {
			t.Fatalf("install directory %q missing from the search path", want)
		}
	}
}

func TestConfiguredAgentPathPinsCliOutsideSearchDirs(t *testing.T) {
	isolatePath(t)
	dir := t.TempDir()
	name := "copilot"
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	writeFakeAgent(t, dir, strings.TrimSuffix(name, filepath.Ext(name)), "GitHub Copilot CLI 1.0.0")
	path := filepath.Join(dir, name)
	spec := agentSpec{name: "copilot", binary: "copilot", requireVersion: []string{"copilot"}, versionArgs: []string{"version"}}
	got, ok := configuredAgentPath(spec, map[string]string{"copilot": `"` + path + `"`})
	if !ok || got != path {
		t.Fatalf("configuredAgentPath = %q, %v; want %q", got, ok, path)
	}
	if _, ok := configuredAgentPath(spec, map[string]string{"copilot": filepath.Join(dir, "missing.exe")}); ok {
		t.Fatal("a missing configured path was accepted")
	}
	// A relative entry must survive a later change of the run directory.
	t.Chdir(dir)
	got, ok = configuredAgentPath(spec, map[string]string{"copilot": name})
	if !ok || !filepath.IsAbs(got) || !strings.EqualFold(got, path) {
		t.Fatalf("relative configuredAgentPath = %q, %v; want absolute %q", got, ok, path)
	}
}

func TestFindAgentBinaryFindsPowerShellShim(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PowerShell shims are a Windows install shape")
	}
	isolatePath(t)
	dir := t.TempDir()
	want := filepath.Join(dir, "opencode.ps1")
	if err := os.WriteFile(want, []byte("# shim\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := findAgentBinary(agentSpec{name: "opencode", binary: "opencode"}, []string{dir})
	if !ok || got != want {
		t.Fatalf("findAgentBinary = %q, %v; want %q", got, ok, want)
	}
}

func TestAgentSearchDirsIncludesWindowsInstallerLayouts(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows installer layout")
	}
	local := t.TempDir()
	programFiles := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("ProgramFiles", programFiles)
	packageBin := filepath.Join(local, "Microsoft", "WinGet", "Packages", "Vendor.App", "1.0", "bin")
	if err := os.MkdirAll(packageBin, 0o755); err != nil {
		t.Fatal(err)
	}
	portable := filepath.Join(local, "Microsoft", "WinGet", "Packages", "Portable.App")
	if err := os.MkdirAll(portable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(portable, "tool.exe"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	dirs := agentSearchDirs()
	for _, want := range []string{
		filepath.Join(local, "Programs", "devin"),
		filepath.Join(local, "devin"),
		filepath.Join(local, "Microsoft", "WinGet", "Packages", "Vendor.App", "1.0"),
		packageBin,
		portable,
	} {
		if !sliceContains(dirs, want) {
			t.Fatalf("install directory %q missing from the search path", want)
		}
	}
}

// isolatePath keeps LookPath from finding a real agent installed on the test
// machine; version checks run through COMSPEC on Windows.
func isolatePath(t *testing.T) {
	t.Helper()
	path := t.TempDir()
	if runtime.GOOS == "windows" {
		path = filepath.Join(os.Getenv("SystemRoot"), "System32") + string(os.PathListSeparator) + path
	}
	t.Setenv("PATH", path)
}

func writeFakeAgent(t *testing.T, dir, name, output string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(filepath.Join(dir, name+".cmd"), []byte("@echo "+output+"\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+output+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

type stubAdapter struct {
	name      string
	path      string
	supported bool
}

func (s stubAdapter) Name() string { return s.name }
func (s stubAdapter) Detect(context.Context) (protocol.AgentInfo, error) {
	return protocol.AgentInfo{Name: s.name, Path: s.path, Supported: s.supported}, nil
}
func (stubAdapter) ListSessions(context.Context) ([]protocol.Session, error) { return nil, nil }
func (stubAdapter) Transcript(context.Context, string, int, int) (protocol.Transcript, error) {
	return protocol.Transcript{}, nil
}
func (stubAdapter) Search(context.Context, string, int) ([]protocol.SearchHit, error) {
	return nil, nil
}
func (stubAdapter) BuildCommand(Action) (Command, error) { return Command{}, nil }

func TestMergeAdaptersUpgradesStoreOnlyAgent(t *testing.T) {
	storeOnly := func(a Adapter) bool {
		info, err := a.Detect(context.Background())
		return err == nil && info.Path == ""
	}
	current := []Adapter{
		stubAdapter{name: "cursor"},
		stubAdapter{name: "codex", path: "/bin/codex", supported: true},
	}
	found := []Adapter{
		stubAdapter{name: "cursor", path: "/bin/cursor-agent", supported: true},
		stubAdapter{name: "codex", path: "/bin/codex", supported: true},
	}
	merged := mergeAdapters(current, found, storeOnly)
	if len(merged) != 2 {
		t.Fatalf("merged adapters = %d, want 2", len(merged))
	}
	info, _ := merged[0].Detect(context.Background())
	if info.Path != "/bin/cursor-agent" || !info.Supported {
		t.Fatalf("store-only cursor was not upgraded: %+v", info)
	}
}
