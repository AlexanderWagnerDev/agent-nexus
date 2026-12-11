package host

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

func TestValidateRunPolicyEnforcesAgentAllowlistForNewSessions(t *testing.T) {
	d := &Daemon{policy: Policy{
		AllowedAgents: []string{"codex"},
		AllowNew:      true,
		AllowFork:     true,
		ForbiddenArgs: DefaultForbiddenArgs(),
	}}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionNew,
	}); err == nil {
		t.Fatal("new session for a non-allowed agent was accepted")
	}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionNew,
	}); err != nil {
		t.Fatalf("allowed agent rejected: %v", err)
	}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionResume, NativeID: "abc-123",
	}); err == nil {
		t.Fatal("resume for a non-allowed agent was accepted")
	}
}

func TestValidateRunPolicyRejectsTraversalRunID(t *testing.T) {
	d := &Daemon{policy: Policy{AllowNew: true, ForbiddenArgs: DefaultForbiddenArgs()}}
	for _, id := range []string{"../../tmp/evil", "..\\..\\evil", "run/child", "run id", strings.Repeat("a", 65)} {
		if err := d.validateRunPolicy(protocol.RunSpec{RunID: id, Agent: "codex", Action: protocol.ActionNew}); err == nil {
			t.Fatalf("run id %q was accepted", id)
		}
	}
	if err := d.validateRunPolicy(protocol.RunSpec{RunID: "0f8fad5b-d9cb-469f-a165-70867728950e", Agent: "codex", Action: protocol.ActionNew}); err != nil {
		t.Fatalf("valid run id rejected: %v", err)
	}
}

func TestValidateRunPolicyRejectsUnknownAction(t *testing.T) {
	d := &Daemon{policy: DefaultPolicy()}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: "bogus", NativeID: "abc",
	}); err == nil {
		t.Fatal("unknown action was accepted")
	}
}

func TestValidateRunPolicyEnforcesAllowedRoots(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	d := &Daemon{policy: Policy{
		AllowedRoots:  []string{root},
		AllowedAgents: []string{"codex"},
		AllowNew:      true,
		ForbiddenArgs: DefaultForbiddenArgs(),
	}}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionNew, Cwd: root,
	}); err != nil {
		t.Fatalf("inside root rejected: %v", err)
	}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionNew, Cwd: outside,
	}); err == nil {
		t.Fatal("working directory outside allowed roots was accepted")
	}
}

func TestForbiddenArgsRejected(t *testing.T) {
	p := Policy{ForbiddenArgs: DefaultForbiddenArgs()}
	if err := p.ArgsAllowed([]string{"--dangerously-skip-permissions"}); err == nil {
		t.Fatal("permission-bypass flag was accepted")
	}
	if err := p.ArgsAllowed([]string{"--yolo=1"}); err == nil {
		t.Fatal("permission-bypass flag with a value was accepted")
	}
	if err := p.ArgsAllowed([]string{"--model", "fast"}); err != nil {
		t.Fatalf("ordinary flags rejected: %v", err)
	}
}

// A compromised hub can produce a perfectly valid signature and still ask for
// something the local policy forbids. The signature must not override policy.
func TestSignedHubCommandStillSubjectToHostPolicy(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	outside := t.TempDir()
	d := &Daemon{
		cfg:       Config{HubPublicKey: base64.StdEncoding.EncodeToString(public)},
		policy:    Policy{AllowedRoots: []string{root}, AllowedAgents: []string{"codex"}, AllowNew: true, ForbiddenArgs: DefaultForbiddenArgs()},
		hubNonces: map[string]time.Time{},
	}
	spec := protocol.RunSpec{RunID: "run-evil", Agent: "codex", Action: protocol.ActionNew, Cwd: outside}
	raw, _ := json.Marshal(spec)
	envelope := protocol.Envelope{Type: "run.start", Run: &spec, Params: raw}
	if err := protocol.SignEnvelope(private, &envelope); err != nil {
		t.Fatal(err)
	}
	if err := d.verifyHubEnvelope(&envelope, "link", false); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := d.validateRunPolicy(spec); err == nil {
		t.Fatal("signed command bypassed host policy")
	}
}

func TestSessionConflictAcrossModes(t *testing.T) {
	d := &Daemon{
		runs:         map[string]*Run{"terminal": {id: "terminal", sessionKey: "codex:abc"}},
		structured:   map[string]*StructuredRun{},
		codexRuns:    map[string]*CodexRun{},
		acpRuns:      map[string]*ACPRun{},
		starting:     map[string]bool{},
		startingRuns: map[string]bool{},
	}
	if !d.sessionActiveLocked("codex:abc") {
		t.Fatal("terminal run was not considered active")
	}
	if d.sessionActiveLocked("codex:other") {
		t.Fatal("unrelated session was considered active")
	}
	if !d.runActiveLocked("terminal") {
		t.Fatal("run id was not considered active")
	}
}

func TestReserveRunPreventsStartupRace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	d := &Daemon{
		runs:         map[string]*Run{},
		structured:   map[string]*StructuredRun{},
		codexRuns:    map[string]*CodexRun{},
		acpRuns:      map[string]*ACPRun{},
		starting:     map[string]bool{},
		startingRuns: map[string]bool{},
	}
	if err := d.reserveRunLocked("codex:abc", "run1"); err != nil {
		t.Fatal("first reservation was rejected")
	}
	if err := d.reserveRunLocked("codex:abc", "run2"); err == nil {
		t.Fatal("second reservation for the same session was accepted")
	}
	d.releaseRunLocked("codex:abc", "run1")
	if err := d.reserveRunLocked("codex:abc", "run2"); err != nil {
		t.Fatal("session was not released")
	}
}

func TestForceResumePolicy(t *testing.T) {
	off := false
	d := &Daemon{policy: Policy{
		AllowedAgents: []string{"codex"}, AllowNew: true,
		AllowForceResume: &off, ForbiddenArgs: DefaultForbiddenArgs(),
	}}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionResume, NativeID: "abc-123", Force: true,
	}); err == nil {
		t.Fatal("force resume was accepted although allow_force_resume is false")
	} else if !strings.Contains(err.Error(), "force resume is disabled") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionResume, NativeID: "abc-123",
	}); err != nil {
		t.Fatalf("ordinary resume was rejected: %v", err)
	}

	on := true
	d.policy.AllowForceResume = &on
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionResume, NativeID: "abc-123", Force: true,
	}); err != nil {
		t.Fatalf("force resume with the override enabled was rejected: %v", err)
	}
	d.policy.AllowForceResume = nil
	if err := d.validateRunPolicy(protocol.RunSpec{
		Agent: "codex", Action: protocol.ActionResume, NativeID: "abc-123", Force: true,
	}); err != nil {
		t.Fatalf("default policy must allow force resume: %v", err)
	}
}

// A compromised hub can sign a force-resume command; the host policy must
// still reject it when the local switch is off.
func TestSignedForceResumeRejectedWhenDisabled(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	root := t.TempDir()
	d := &Daemon{
		cfg: Config{HubPublicKey: base64.StdEncoding.EncodeToString(public)},
		policy: Policy{
			AllowedRoots: []string{root}, AllowedAgents: []string{"codex"}, AllowNew: true,
			AllowForceResume: &off, ForbiddenArgs: DefaultForbiddenArgs(),
		},
		hubNonces: map[string]time.Time{},
	}
	spec := protocol.RunSpec{RunID: "run-force", Agent: "codex", Action: protocol.ActionResume, NativeID: "abc-123", Cwd: root, Force: true}
	raw, _ := json.Marshal(spec)
	envelope := protocol.Envelope{Type: "run.start", Run: &spec, Params: raw}
	if err := protocol.SignEnvelope(private, &envelope); err != nil {
		t.Fatal(err)
	}
	if err := d.verifyHubEnvelope(&envelope, "link", false); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := d.validateRunPolicy(spec); err == nil {
		t.Fatal("signed force-resume command bypassed allow_force_resume=false")
	}
}

func TestResolveRunCwdUsesTheDiscoveredSessionDirectory(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(root, "repo")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		policy: Policy{AllowedRoots: []string{root}},
		lastByAgent: map[string][]protocol.Session{
			"claude": {{NativeID: "native-outside", Agent: "claude", Cwd: outside}},
		},
	}
	// A hub may not invent an allowed directory for a session that lives
	// outside the roots.
	_, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionResume, NativeID: "native-outside", Cwd: root,
	})
	if err == nil || !strings.Contains(err.Error(), "outside the allowed roots") {
		t.Fatalf("hub-supplied directory bypassed the session directory: %v", err)
	}

	// The discovered directory wins even when the hub names another one.
	d.lastByAgent["claude"] = []protocol.Session{{NativeID: "native-inside", Agent: "claude", Cwd: inside}}
	cwd, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionFork, NativeID: "native-inside", Cwd: outside,
	})
	if err != nil {
		t.Fatalf("discovered session inside the root rejected: %v", err)
	}
	if cwd != inside {
		t.Fatalf("run cwd = %q, want the discovered session directory %q", cwd, inside)
	}

	// A session the store cannot enumerate falls back to the hub directory,
	// which policy still checks.
	if cwd, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionResume, NativeID: "unknown", Cwd: root,
	}); err != nil || cwd != root {
		t.Fatalf("fallback to an allowed directory: cwd=%q err=%v", cwd, err)
	}
	if _, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionResume, NativeID: "unknown", Cwd: outside,
	}); err == nil {
		t.Fatal("fallback accepted a directory outside the allowed roots")
	}

	// New sessions still require an allowed directory from the hub.
	if _, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionNew,
	}); err == nil {
		t.Fatal("new session without a working directory was accepted")
	}
	if _, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionNew, Cwd: outside,
	}); err == nil {
		t.Fatal("new session outside the allowed roots was accepted")
	}
	if cwd, err := d.resolveRunCwd(context.Background(), protocol.RunSpec{
		Agent: "claude", Action: protocol.ActionNew, Cwd: root,
	}); err != nil || cwd != root {
		t.Fatalf("new session inside the root: cwd=%q err=%v", cwd, err)
	}
}
