package host

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type pairResponse struct {
	HostID string `json:"host_id"`
	SAS    string `json:"sas"`
	Error  string `json:"error"`
}

// Pair redeems a one-time pairing code and stores the host identity. It
// returns the short authentication string the user must compare with the hub.
func Pair(ctx context.Context, hubURL, code, name string) (Config, string, error) {
	hubURL = strings.TrimSuffix(strings.TrimSpace(hubURL), "/")
	if !strings.HasPrefix(hubURL, "http://") && !strings.HasPrefix(hubURL, "https://") {
		hubURL = "http://" + hubURL
	}
	if name == "" {
		name = ReadHostname()
	}
	pub, priv, err := NewIdentity()
	if err != nil {
		return Config{}, "", err
	}
	body, _ := json.Marshal(map[string]string{
		"code":       strings.ToUpper(strings.TrimSpace(code)),
		"name":       name,
		"public_key": base64.StdEncoding.EncodeToString(pub),
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
		"version":    Version,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/api/v1/hosts/pair", bytes.NewReader(body))
	if err != nil {
		return Config{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Nexus-Request", "1")
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return Config{}, "", fmt.Errorf("cannot reach hub: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var pr pairResponse
	_ = json.Unmarshal(data, &pr)
	if resp.StatusCode != http.StatusCreated {
		if pr.Error == "" {
			pr.Error = resp.Status
		}
		return Config{}, "", errors.New(pr.Error)
	}
	hubKey, _ := FetchHubPublicKey(ctx, hubURL)
	cfg := Config{
		HubURL:             hubURL,
		HostID:             pr.HostID,
		HostName:           name,
		PrivateKey:         base64.StdEncoding.EncodeToString(priv),
		HubPublicKey:       hubKey,
		HubSigningRequired: hubKey != "",
		Policy:             DefaultPolicy(),
	}
	if err := SaveConfig(cfg); err != nil {
		return Config{}, "", err
	}
	return cfg, pr.SAS, nil
}

// Doctor prints configuration problems and returns the number of issues.
func Doctor(cfg Config, cfgErr error, out io.Writer) int {
	issues := 0
	path, _ := ConfigPath()
	fmt.Fprintf(out, "version:    %s\n", Version)
	fmt.Fprintf(out, "config:     %s\n", path)
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
			fmt.Fprintf(out, "permissions: WARNING config is readable by other users (%o)\n", info.Mode().Perm())
			issues++
		}
	}
	if cfgErr != nil {
		fmt.Fprintf(out, "status:     NOT PAIRED (%v)\n", cfgErr)
		issues++
	} else {
		fmt.Fprintf(out, "host id:    %s\n", cfg.HostID)
		fmt.Fprintf(out, "hub:        %s\n", cfg.HubURL)
		fmt.Fprintf(out, "host name:  %s\n", cfg.HostName)
		if _, err := cfg.SigningKey(); err != nil {
			fmt.Fprintf(out, "identity:   BROKEN (%v)\n", err)
			issues++
		} else {
			fmt.Fprintln(out, "identity:   ok")
		}
		if cfg.HubPublicKey == "" {
			if cfg.HubSigningRequired {
				fmt.Fprintln(out, "hub signing: REQUIRED but no key pinned")
				issues++
			} else {
				fmt.Fprintln(out, "hub signing: not pinned yet (pinned on the next connection to a signing hub)")
			}
		} else if raw, err := base64.StdEncoding.DecodeString(cfg.HubPublicKey); err != nil || len(raw) != ed25519.PublicKeySize {
			fmt.Fprintln(out, "hub signing: INVALID pinned key")
			issues++
		} else {
			fmt.Fprintln(out, "hub signing: pinned and required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(cfg.HubURL, "/")+"/healthz", nil)
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err != nil {
			fmt.Fprintf(out, "hub health: UNREACHABLE (%v)\n", err)
			issues++
		} else {
			resp.Body.Close()
			fmt.Fprintf(out, "hub health: HTTP %d\n", resp.StatusCode)
			if resp.StatusCode != 200 {
				issues++
			}
		}
		if cfg.Policy.AllowAllRootsEnabled() {
			fmt.Fprintln(out, "policy:     all paths allowed (set allow_all_roots=false to restrict)")
		} else {
			for _, root := range cfg.Policy.AllowedRoots {
				if st, err := os.Stat(root); err != nil || !st.IsDir() {
					fmt.Fprintf(out, "policy:     allowed root %q does not exist\n", root)
					issues++
				}
			}
		}
		if len(cfg.Policy.AllowedAgents) == 1 && cfg.Policy.AllowedAgents[0] == "" {
			fmt.Fprintln(out, "policy:     invalid empty agent entry")
			issues++
		}
	}
	adapters := DetectAdapters(discardLogger(), cfg.AgentPaths)
	if len(adapters) == 0 {
		fmt.Fprintln(out, "agents:     none detected (claude, codex, opencode, commandcode, gemini, cursor, devin, grok, qwen, kimi, dsh, copilot, pi)")
		issues++
	}
	for _, a := range adapters {
		info, err := a.Detect(context.Background())
		if err != nil {
			fmt.Fprintf(out, "agent %-11s error: %v\n", a.Name(), err)
			issues++
			continue
		}
		fmt.Fprintf(out, "agent %-11s %s (%s)\n", a.Name(), info.Version, info.Path)
		if !info.Supported {
			if sliceContains(info.Capabilities, "discovery") {
				fmt.Fprintln(out, "             CLI not installed; session discovery only")
			} else {
				fmt.Fprintln(out, "             store not found; discovery disabled")
			}
		}
		if tested, recognized := CheckAgentVersion(a.Name(), info.Version); recognized && !tested {
			fmt.Fprintln(out, "             WARNING version is outside the tested range; structured mode is disabled unless allow_untested_agent_versions is set")
		} else if band, matched := agentVersionBand(a.Name(), info.Version); matched && !band.Structured {
			fmt.Fprintf(out, "             %s\n", band.Note)
		}
	}
	fmt.Fprintln(out, "version matrix:")
	for _, band := range AgentMatrix() {
		fmt.Fprintf(out, "  %-11s %-22s structured=%v\n", band.Agent, band.TestedRange(), band.Structured)
	}
	prefs := cfg.UpdatePrefs()
	fmt.Fprintf(out, "updates:    channel=%s auto=%v idle=%v signature=%s\n",
		prefs.Channel, !prefs.Disabled, prefs.InstallIdle(),
		map[bool]string{true: "cosign-required", false: "checksum-only"}[prefs.SignatureRequired()])
	if state, ok := ReadUpdateState(); ok {
		fmt.Fprintf(out, "update state: %s", state.Phase)
		if state.Info.Latest != "" {
			fmt.Fprintf(out, " latest=%s", state.Info.Latest)
		}
		if state.LastError != "" {
			fmt.Fprintf(out, " error=%s", state.LastError)
		}
		fmt.Fprintln(out)
	}
	if !cfg.SearchIndexEnabled() {
		fmt.Fprintln(out, "search index: disabled (search_index=false)")
	} else if dir, err := ConfigDir(); err == nil {
		if info, err := os.Stat(filepath.Join(dir, "search-index.db")); err == nil {
			fmt.Fprintf(out, "search index: %d KiB in %s\n", info.Size()/1024, filepath.Join(dir, "search-index.db"))
		} else {
			fmt.Fprintln(out, "search index: not built yet (built on the next daemon start)")
		}
	}
	if issues == 0 {
		fmt.Fprintln(out, "result:     ok")
	} else {
		fmt.Fprintf(out, "result:     %d issue(s)\n", issues)
	}
	return issues
}

// ServiceAction installs, uninstalls or queries the background service. The
// default is a per-user service; system installs a system-wide Linux unit that
// runs as root, for hosts without systemd-logind or a user bus (for example an
// LXC container entered without a login session).
func ServiceAction(action string, system bool) error {
	if system && runtime.GOOS != "linux" {
		return fmt.Errorf("a system-wide service is not supported on %s", runtime.GOOS)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		return systemdService(action, exe, system)
	case "darwin":
		return launchdService(action, exe)
	case "windows":
		return windowsService(action, exe)
	default:
		return fmt.Errorf("service installation is not supported on %s", runtime.GOOS)
	}
}

const serviceUnitName = "agentnexus.service"

const systemUnitPath = "/etc/systemd/system/" + serviceUnitName

func userUnitPath() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(home, ".config", "systemd", "user", serviceUnitName), true
}

// linuxServiceIsSystem reports whether the Linux unit lives in /etc. It also
// selects the systemctl scope for restarts and the update watchdog, so a
// system-wide install keeps updating instead of reporting "not installed".
func linuxServiceIsSystem() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	_, err := os.Stat(systemUnitPath)
	return err == nil
}

func systemctlCmd(system bool, args ...string) error {
	if system {
		return runCmd("systemctl", args...)
	}
	return runCmd("systemctl", append([]string{"--user"}, args...)...)
}

// existingUserUnits lists user-scope units that would start a second daemon
// next to a system unit. systemd has no cross-user query, so this reads the
// accounts from /etc/passwd. shortcut: a user with a custom XDG_CONFIG_HOME
// stores the unit elsewhere and is not found.
func existingUserUnits() []string {
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return nil
	}
	var units []string
	seen := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 6 {
			continue
		}
		home := fields[5]
		if !filepath.IsAbs(home) {
			continue
		}
		unit := filepath.Join(home, ".config", "systemd", "user", serviceUnitName)
		if seen[unit] {
			continue
		}
		seen[unit] = true
		if _, err := os.Stat(unit); err == nil {
			units = append(units, unit)
		}
	}
	return units
}

func systemdEnvLine(name, value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return fmt.Sprintf("Environment=\"%s=%s\"\n", name, value)
}

// systemdUnitContent renders the unit. A system unit has no login session, so
// config overrides set at install time must be carried by the unit; otherwise
// the daemon resolves a different config directory than the installer.
func systemdUnitContent(home, exe, wantedBy string, system bool) string {
	env := systemdEnvLine("HOME", home) + systemdEnvLine("PATH", servicePath(home))
	if system {
		for _, name := range []string{"XDG_CONFIG_HOME", "NEXUSD_CONFIG"} {
			if value := os.Getenv(name); value != "" {
				env += systemdEnvLine(name, value)
			}
		}
	}
	return fmt.Sprintf(`[Unit]
Description=AgentNexus host daemon
After=network-online.target

[Service]
Type=simple
WorkingDirectory=%s
%sExecStart=%q run
Restart=on-failure
RestartSec=5

[Install]
WantedBy=%s
`, home, env, exe, wantedBy)
}

func systemdService(action, exe string, system bool) error {
	// Uninstall and status act on whichever scope is actually installed.
	if action != "install" && !system && linuxServiceIsSystem() {
		system = true
	}
	home, _ := os.UserHomeDir()
	unit, wantedBy := systemUnitPath, "multi-user.target"
	if !system {
		var ok bool
		if unit, ok = userUnitPath(); !ok {
			return errors.New("cannot determine the home directory for the per-user unit")
		}
		wantedBy = "default.target"
	}
	switch action {
	case "install":
		if system {
			if units := existingUserUnits(); len(units) > 0 {
				return fmt.Errorf("%s already exists; uninstall that per-user unit first", units[0])
			}
		} else if _, err := os.Stat(systemUnitPath); err == nil {
			return fmt.Errorf("%s already exists; run `nexusd service uninstall --system` first", systemUnitPath)
		}
		if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(unit, []byte(systemdUnitContent(home, exe, wantedBy, system)), 0o644); err != nil {
			return err
		}
		if err := systemctlCmd(system, "daemon-reload"); err != nil {
			return err
		}
		return systemctlCmd(system, "enable", "--now", serviceUnitName)
	case "uninstall":
		_ = systemctlCmd(system, "disable", "--now", serviceUnitName)
		err := os.Remove(unit)
		_ = systemctlCmd(system, "daemon-reload")
		return err
	case "status":
		return systemctlCmd(system, "status", serviceUnitName, "--no-pager")
	}
	return fmt.Errorf("unknown service action %q", action)
}

func launchdService(action, exe string) error {
	home, _ := os.UserHomeDir()
	plist := filepath.Join(home, "Library", "LaunchAgents", "dev.agentnexus.nexusd.plist")
	switch action {
	case "install":
		if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
			return err
		}
		logDir := filepath.Join(home, "Library", "Logs", "AgentNexus")
		if err := os.MkdirAll(logDir, 0o700); err != nil {
			return err
		}
		content := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>dev.agentnexus.nexusd</string>
  <key>ProgramArguments</key><array><string>%s</string><string>run</string></array>
  <key>WorkingDirectory</key><string>%s</string>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>%s</string></dict>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict></plist>
`, xmlEscapeText(exe), xmlEscapeText(home), xmlEscapeText(servicePath(home)),
			xmlEscapeText(filepath.Join(logDir, "nexusd.log")),
			xmlEscapeText(filepath.Join(logDir, "nexusd.error.log")))
		if err := os.WriteFile(plist, []byte(content), 0o644); err != nil {
			return err
		}
		return runCmd("launchctl", "load", plist)
	case "uninstall":
		_ = runCmd("launchctl", "unload", plist)
		return os.Remove(plist)
	case "status":
		return runCmd("launchctl", "list", "dev.agentnexus.nexusd")
	}
	return fmt.Errorf("unknown service action %q", action)
}

func windowsService(action, exe string) error {
	return windowsTaskService(action, exe)
}

func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
