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
// ignored instead of failing the daemon.
func DetectAdapters(logger *slog.Logger) []Adapter {
	var out []Adapter
	detected := map[string]bool{}
	dirs := agentSearchDirs()
	for _, spec := range agentSpecs {
		path, ok := findAgentBinary(spec, dirs)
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
				if st, err := os.Stat(match); err == nil && st.IsDir() {
					add(match)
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
		addEnv("LOCALAPPDATA", "Microsoft", "WindowsApps")
		addEnv("ProgramFiles", "nodejs")
		addEnv("ProgramData", "chocolatey", "bin")
		if home != "" {
			add(filepath.Join(home, "scoop", "shims"))
		}
	}
	return dirs
}

func executableExtensions() []string {
	if runtime.GOOS != "windows" {
		return []string{""}
	}
	return []string{".exe", ".cmd", ".bat", ".com", ""}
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
