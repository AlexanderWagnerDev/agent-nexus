package host

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

type agentSpec struct {
	name    string
	binary  string
	aliases []string
	// rejectVersion lists version-output tokens that prove a candidate belongs
	// to another vendor. Grok CLI also installs a binary named `agent`.
	rejectVersion []string
	// requireVersion pins an ambiguous binary name to one vendor. The VS Code
	// shim named `copilot` does not print the Copilot CLI version line.
	requireVersion []string
	// versionArgs override `--version` for CLIs that only expose a
	// subcommand, for example `copilot version`.
	versionArgs []string
}

var agentSpecs = []agentSpec{
	{name: "claude", binary: "claude"},
	{name: "codex", binary: "codex"},
	{name: "opencode", binary: "opencode"},
	{name: "commandcode", binary: "command-code", aliases: []string{"cmdc", "commandcode"}},
	{name: "gemini", binary: "gemini"},
	{name: "cursor", binary: "cursor-agent", aliases: []string{"agent"}, rejectVersion: []string{"grok"}},
	{name: "devin", binary: "devin"},
	{name: "grok", binary: "grok"},
	{name: "qwen", binary: "qwen", aliases: []string{"qwen-code"}},
	{name: "kimi", binary: "kimi", aliases: []string{"kimi-code"}},
	{name: "dsh", binary: "dsh"},
	{name: "copilot", binary: "copilot", requireVersion: []string{"copilot"}, rejectVersion: []string{"was not found"}, versionArgs: []string{"version"}},
	{name: "pi", binary: "pi"},
}

// DetectAdapters returns one adapter per installed agent. Unknown agents are
// ignored instead of failing the daemon. An optional agent_paths map pins a
// CLI that lives outside the usual install directories.
func DetectAdapters(logger *slog.Logger, configured ...map[string]string) []Adapter {
	var overrides map[string]string
	if len(configured) > 0 {
		overrides = configured[0]
	}
	var out []Adapter
	detected := map[string]bool{}
	dirs := agentSearchDirs()
	for _, spec := range agentSpecs {
		path, ok := configuredAgentPath(spec, overrides)
		if !ok && strings.TrimSpace(overrides[spec.name]) != "" {
			logger.Warn("configured agent path is not usable", "agent", spec.name, "path", overrides[spec.name])
		}
		if !ok {
			path, ok = findAgentBinary(spec, dirs)
		}
		if !ok {
			continue
		}
		// `dsh` is also the name of an unrelated distributed shell. DeepSeek
		// Harness keeps its store on first launch, so a bare binary without one
		// is not adopted.
		if spec.name == "dsh" && !NewDSHAdapter("").storeExists() {
			continue
		}
		switch spec.name {
		case "claude":
			out = append(out, NewClaudeAdapter(path))
		case "codex":
			out = append(out, NewCodexAdapter(path))
		case "opencode":
			out = append(out, NewOpenCodeAdapter(path))
		case "commandcode":
			out = append(out, NewCommandCodeAdapter(path))
		case "gemini":
			out = append(out, NewGeminiAdapter(path))
		case "cursor":
			out = append(out, NewCursorAdapter(path))
		case "devin":
			out = append(out, NewDevinAdapter(path))
		case "grok":
			out = append(out, NewGrokAdapter(path))
		case "qwen":
			out = append(out, NewQwenAdapter(path))
		case "kimi":
			out = append(out, NewKimiAdapter(path))
		case "dsh":
			out = append(out, NewDSHAdapter(path))
		case "copilot":
			out = append(out, NewCopilotAdapter(path))
		case "pi":
			out = append(out, NewPiAdapter(path))
		}
		detected[spec.name] = true
		logger.Info("agent detected", "agent", spec.name, "path", path)
	}
	// Cursor, Devin, Grok, Qwen, Copilot and pi keep their session stores even
	// when the CLI is not on PATH. Discovery and transcripts still work; the
	// agents stay out of the new-session picker until their CLI is installed.
	if !detected["cursor"] {
		if adapter := NewCursorAdapter(""); adapter.storeExists() {
			out = append(out, adapter)
			logger.Info("agent store detected", "agent", "cursor", "path", adapter.root)
		}
	}
	if !detected["devin"] {
		if adapter := NewDevinAdapter(""); adapter.storeExists() {
			out = append(out, adapter)
			logger.Info("agent store detected", "agent", "devin", "path", adapter.db)
		}
	}
	for _, adapter := range []Adapter{
		NewGrokAdapter(""), NewQwenAdapter(""), NewKimiAdapter(""), NewDSHAdapter(""), NewCopilotAdapter(""), NewPiAdapter(""),
	} {
		if detected[adapter.Name()] {
			continue
		}
		exists, ok := adapter.(interface{ storeExists() bool })
		if !ok || !exists.storeExists() {
			continue
		}
		out = append(out, adapter)
		logger.Info("agent store detected", "agent", adapter.Name())
	}
	return out
}

// findAgentBinary resolves a CLI on PATH first and then in the directories
// that installers add to a login shell or to the registry after this process
// started. A logon task keeps its environment from start time, so LookPath
// alone misses agents that were installed later.
func findAgentBinary(spec agentSpec, dirs []string) (string, bool) {
	names := append([]string{spec.binary}, spec.aliases...)
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if !matchesAgentIdentity(spec, path) {
			continue
		}
		return path, true
	}
	for _, name := range names {
		for _, ext := range executableExtensions() {
			for _, dir := range dirs {
				path := filepath.Join(dir, name+ext)
				info, err := os.Stat(path)
				if err != nil || info.IsDir() {
					continue
				}
				// exec.LookPath rejects non-executable files on Unix; the
				// fallback must not shadow a usable install further down.
				if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
					continue
				}
				if !matchesAgentIdentity(spec, path) {
					continue
				}
				return path, true
			}
		}
	}
	return "", false
}

// configuredAgentPath validates an explicit agent_paths entry. Quoting is
// stripped so a path copied from PowerShell works unchanged.
func configuredAgentPath(spec agentSpec, overrides map[string]string) (string, bool) {
	if len(overrides) == 0 {
		return "", false
	}
	path := strings.Trim(strings.TrimSpace(overrides[spec.name]), `"`)
	if path == "" {
		return "", false
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	path = absolute
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", false
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return "", false
	}
	if !matchesAgentIdentity(spec, path) {
		return "", false
	}
	return path, true
}

// matchesAgentIdentity verifies ambiguous binary names. It only runs when a
// spec opts in, so unambiguous primary binaries cost no extra process.
func matchesAgentIdentity(spec agentSpec, path string) bool {
	if len(spec.rejectVersion) == 0 && len(spec.requireVersion) == 0 {
		return true
	}
	args := spec.versionArgs
	if len(args) == 0 {
		args = []string{"--version"}
	}
	version := strings.ToLower(versionWith(path, args, 2*time.Second))
	for _, token := range spec.rejectVersion {
		if strings.Contains(version, token) {
			return false
		}
	}
	for _, token := range spec.requireVersion {
		if !strings.Contains(version, token) {
			return false
		}
	}
	return true
}

// agentSearchDirs adds the per-user and package-manager directories that agent
// and installer tools use but that a service environment often lacks.
func agentSearchDirs() []string {
	var dirs []string
	add := func(dir string) {
		dir = strings.Trim(strings.TrimSpace(dir), `"`)
		if dir != "" {
			dirs = append(dirs, dir)
		}
	}
	addEnv := func(env string, elems ...string) {
		if base := strings.TrimSpace(os.Getenv(env)); base != "" {
			add(filepath.Join(append([]string{base}, elems...)...))
		}
	}
	addGlobs := func(patterns ...string) {
		for _, pattern := range patterns {
			matches, err := filepath.Glob(pattern)
			if err != nil {
				continue
			}
			for _, match := range matches {
				st, err := os.Stat(match)
				if err != nil {
					continue
				}
				// A portable WinGet package can place the executable directly
				// in Packages/<package>; search its directory in that case.
				if st.IsDir() {
					add(match)
				} else {
					add(filepath.Dir(match))
				}
			}
		}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		add(dir)
	}
	for _, dir := range userPathDirs() {
		add(dir)
	}
	for _, dir := range machinePathDirs() {
		add(dir)
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		for _, dir := range []string{
			".local/bin",
			"bin",
			".npm-global/bin",
			".opencode/bin",
			".bun/bin",
			".volta/bin",
			".local/share/pnpm",
			".yarn/bin",
			".config/yarn/global/node_modules/.bin",
			".asdf/shims",
			".local/share/mise/shims",
			".proto/bin",
			".deno/bin",
		} {
			add(filepath.Join(home, filepath.FromSlash(dir)))
		}
		addGlobs(
			filepath.Join(home, ".nvm", "versions", "node", "*", "bin"),
			filepath.Join(home, ".fnm", "node-versions", "*", "installation", "bin"),
			filepath.Join(home, ".local", "share", "fnm", "node-versions", "*", "installation", "bin"),
			filepath.Join(home, "Library", "Application Support", "fnm", "node-versions", "*", "installation", "bin"),
		)
		if runtime.GOOS == "darwin" {
			add(filepath.Join(home, "Library", "pnpm"))
		}
	}
	for _, dir := range []string{"/usr/local/bin", "/opt/homebrew/bin", "/opt/local/bin", "/snap/bin"} {
		add(dir)
	}
	if runtime.GOOS == "windows" {
		addEnv("APPDATA", "npm")
		addEnv("LOCALAPPDATA", "npm")
		addEnv("LOCALAPPDATA", "pnpm")
		addEnv("APPDATA", "pnpm")
		addEnv("LOCALAPPDATA", "Yarn", "bin")
		addEnv("LOCALAPPDATA", "Volta", "bin")
		addEnv("LOCALAPPDATA", "Microsoft", "WinGet", "Links")
		addEnv("ProgramFiles", "WinGet", "Links")
		addEnv("LOCALAPPDATA", "Microsoft", "WindowsApps")
		addEnv("ProgramFiles", "nodejs")
		addEnv("ProgramData", "chocolatey", "bin")
		// Devin's Windows installer and Devin Desktop bundle their own CLI.
		addEnv("LOCALAPPDATA", "Programs", "devin")
		addEnv("LOCALAPPDATA", "Programs", "Devin")
		addEnv("APPDATA", "devin")
		addEnv("LOCALAPPDATA", "devin")
		if home != "" {
			add(filepath.Join(home, "scoop", "shims"))
			add(filepath.Join(home, ".devin", "bin"))
		}
		// WinGet packages and per-user app installers that do not publish a
		// link. Two levels cover "<Package>\<Version>\bin" and
		// "<Vendor>\<App>\bin".
		local := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		programFiles := strings.TrimSpace(os.Getenv("ProgramFiles"))
		if local != "" {
			addGlobs(
				filepath.Join(local, "Programs", "*"),
				filepath.Join(local, "Programs", "*", "bin"),
				filepath.Join(local, "Microsoft", "WinGet", "Packages", "*", "*"),
				filepath.Join(local, "Microsoft", "WinGet", "Packages", "*", "*", "bin"),
			)
		}
		if programFiles != "" {
			addGlobs(
				filepath.Join(programFiles, "WinGet", "Packages", "*", "*"),
				filepath.Join(programFiles, "WinGet", "Packages", "*", "*", "bin"),
			)
		}
	}
	return dirs
}

func executableExtensions() []string {
	if runtime.GOOS != "windows" {
		return []string{""}
	}
	// npm installs .cmd, .ps1 and an extensionless shell script; prefer the
	// native launchers, then the PowerShell shim.
	return []string{".exe", ".cmd", ".bat", ".com", ".ps1", ""}
}

func detectInfo(name, path string) (protocol.AgentInfo, error) {
	return detectInfoVersion(name, path, []string{"--version"})
}

// detectInfoVersion lets a CLI that only exposes `version` report its real
// version instead of "unknown".
func detectInfoVersion(name, path string, args []string) (protocol.AgentInfo, error) {
	return protocol.AgentInfo{
		Name:         name,
		Version:      versionWith(path, args, 5*time.Second),
		Path:         path,
		Supported:    true,
		Capabilities: []string{"terminal", "discovery", "transcript"},
	}, nil
}
