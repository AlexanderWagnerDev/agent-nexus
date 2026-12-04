package host

import (
	"strings"
	"testing"
)

func TestServicePathContainsUserAndSystemBinDirectories(t *testing.T) {
	home := "/home/demo"
	path := servicePath(home)
	for _, want := range []string{
		home + "/.local/bin",
		home + "/.npm-global/bin",
		"/usr/local/bin",
		"/usr/bin",
	} {
		if !strings.Contains(path, want) {
			t.Fatalf("service PATH is missing %s: %s", want, path)
		}
	}
}

func TestXMLEscapeText(t *testing.T) {
	if got := xmlEscapeText(`C:\demo\AgentNexus & "x"`); strings.ContainsAny(got, `<>`) {
		t.Fatalf("XML escaping left markup characters: %s", got)
	}
}

// A system unit has no PAM session, so HOME and PATH must come from the unit
// itself; without HOME the daemon would resolve a different config directory.
func TestSystemdUnitContent(t *testing.T) {
	system := systemdUnitContent("/root", "/usr/local/bin/nexusd", "multi-user.target")
	for _, want := range []string{
		`Environment="HOME=/root"`,
		`Environment="PATH=` + servicePath("/root") + `"`,
		`ExecStart="/usr/local/bin/nexusd" run`,
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("system unit is missing %q:\n%s", want, system)
		}
	}
	user := systemdUnitContent("/home/me", "/home/me/.local/bin/nexusd", "default.target")
	if !strings.Contains(user, "WantedBy=default.target") {
		t.Fatalf("per-user unit must start at default.target:\n%s", user)
	}
}
