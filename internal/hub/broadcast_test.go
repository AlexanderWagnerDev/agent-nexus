package hub

import (
	"testing"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

// A host update carries agent inventory, policy roots and update state. It
// must only reach clients that are allowed to view that host.
func TestHostUpdateBroadcastRespectsHostGrants(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	member, err := hub.store.CreateUserWithRole("member", "hash", "secret", "member")
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "grant-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.SetHostGrant(hostID, member.ID, "view"); err != nil {
		t.Fatal(err)
	}

	ownerConn := &clientConn{user: owner, send: make(chan protocol.ServerEnvelope, 8)}
	memberConn := &clientConn{user: member, send: make(chan protocol.ServerEnvelope, 8)}
	hub.server.mu.Lock()
	hub.server.clients[ownerConn] = struct{}{}
	hub.server.clients[memberConn] = struct{}{}
	hub.server.mu.Unlock()
	defer func() {
		hub.server.mu.Lock()
		delete(hub.server.clients, ownerConn)
		delete(hub.server.clients, memberConn)
		hub.server.mu.Unlock()
	}()

	hub.server.broadcastHostUpdate(hostID)
	select {
	case msg := <-ownerConn.send:
		if msg.Type != "host.updated" || msg.Host == nil || msg.Host.ID != hostID {
			t.Fatalf("unexpected owner message: %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("host owner did not receive the update")
	}
	select {
	case msg := <-memberConn.send:
		if msg.Type != "host.updated" || msg.Host == nil || msg.Host.ID != hostID {
			t.Fatalf("member with a view grant received %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("member with a view grant did not receive the update")
	}

	// Without a grant the same client must not see the host projection.
	if err := hub.store.DeleteHostGrant(hostID, member.ID); err != nil {
		t.Fatal(err)
	}
	hub.server.broadcastHostUpdate(hostID)
	<-ownerConn.send
	select {
	case msg := <-memberConn.send:
		if msg.Type == "host.updated" {
			t.Fatalf("host update leaked to a user without a grant: %+v", msg.Host)
		}
	case <-time.After(200 * time.Millisecond):
	}
}

func TestGrantSemanticsAndViewerCeiling(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	viewer, err := hub.store.CreateUserWithRole("viewer", "hash", "secret", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	member, err := hub.store.CreateUserWithRole("member", "hash", "secret", "member")
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "grant-rules", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	// An explicit write grant must not lift the viewer read-only ceiling.
	if err := hub.store.SetHostGrant(hostID, viewer.ID, "manage"); err != nil {
		t.Fatal(err)
	}
	if hub.server.hostPermission(viewer, hostID, "manage") {
		t.Fatal("viewer gained write access through a manage grant")
	}
	if !hub.server.hostPermission(viewer, hostID, "view") {
		t.Fatal("viewer lost read access")
	}
	// A narrow grant still grants visibility of the host.
	if err := hub.store.SetHostGrant(hostID, member.ID, "resume"); err != nil {
		t.Fatal(err)
	}
	if !hub.server.hostPermission(member, hostID, "view") {
		t.Fatal("a grant row did not grant visibility")
	}
	if !hub.server.hostPermission(member, hostID, "resume") {
		t.Fatal("explicit resume grant rejected")
	}
}

func TestRunScopedBroadcastHidesPromptTextFromOtherUsers(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	stranger, err := hub.store.CreateUserWithRole("stranger", "hash", "secret", "member")
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "broadcast-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("run-broadcast", "", hostID, protocol.ModeStructured, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	ownerConn := &clientConn{user: owner, send: make(chan protocol.ServerEnvelope, 8), subs: map[string]bool{"run-broadcast": true}}
	strangerConn := &clientConn{user: stranger, send: make(chan protocol.ServerEnvelope, 8), subs: map[string]bool{}}
	hub.server.mu.Lock()
	hub.server.clients[ownerConn] = struct{}{}
	hub.server.clients[strangerConn] = struct{}{}
	hub.server.mu.Unlock()
	defer func() {
		hub.server.mu.Lock()
		delete(hub.server.clients, ownerConn)
		delete(hub.server.clients, strangerConn)
		hub.server.mu.Unlock()
	}()

	hub.server.broadcast(protocol.ServerEnvelope{Type: "run.prompt.sent", RunID: "run-broadcast", Message: "secret prompt text"})
	select {
	case msg := <-ownerConn.send:
		if msg.Message != "secret prompt text" {
			t.Fatalf("owner received %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not receive the queued prompt event")
	}
	select {
	case msg := <-strangerConn.send:
		t.Fatalf("prompt text leaked to another user: %+v", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStopOnFinishedRunDoesNotResurrectIt(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	hostID, err := hub.store.CreateHost(owner.ID, "stop-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("finished-run", "", hostID, protocol.ModeTerminal, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	hub.server.setRunState("finished-run", protocol.StateExited)
	status, body := hub.do(nil, "POST", "/api/v1/runs/finished-run/stop", nil, nil)
	if status != 409 {
		t.Fatalf("stop of a finished run returned %d: %s", status, body)
	}
	run, _, err := hub.store.RunByID("finished-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != protocol.StateExited || run.EndedAt == nil {
		t.Fatalf("finished run was rewritten: %+v", run)
	}
}

func TestViewerGrantIsReducedToReadOnly(t *testing.T) {
	if got := permissionsForRole("viewer", "manage,resume,view"); got != "view" {
		t.Fatalf("viewer grant kept write permissions: %q", got)
	}
	if got := permissionsForRole("member", "manage,resume,view"); got != "manage,resume,view" {
		t.Fatalf("member grant was reduced: %q", got)
	}
	if got := permissionsForRole("viewer", "manage"); got != "view,read_transcript" {
		t.Fatalf("viewer grant without read permissions: %q", got)
	}
}

func TestPermissionCacheClearsOnGrantChange(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	member, err := hub.store.CreateUserWithRole("cache-member", "hash", "secret", "member")
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "cache-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.SetHostGrant(hostID, member.ID, "view"); err != nil {
		t.Fatal(err)
	}
	if !hub.server.hostPermission(member, hostID, "view") {
		t.Fatal("grant was not applied")
	}
	if err := hub.store.DeleteHostGrant(hostID, member.ID); err != nil {
		t.Fatal(err)
	}
	hub.server.clearPermissionCache()
	if hub.server.hostPermission(member, hostID, "view") {
		t.Fatal("revoked grant survived the cache clear")
	}
}

func TestLateEventDoesNotReopenAFinishedRun(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	hostID, err := hub.store.CreateHost(owner.ID, "late-event-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("late-event-run", "", hostID, protocol.ModeStructured, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	hub.server.appendRunEvent("late-event-run", protocol.RunEvent{Type: "run.state", State: protocol.StateIdle})
	hub.server.appendRunEvent("late-event-run", protocol.RunEvent{Type: "run.state", State: protocol.StateExited})
	hub.server.appendRunEvent("late-event-run", protocol.RunEvent{Type: "run.state", State: protocol.StateRunning})
	run, _, err := hub.store.RunByID("late-event-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != protocol.StateExited || run.EndedAt == nil {
		t.Fatalf("late event reopened a finished run: %+v", run)
	}
	rs := hub.server.runState("late-event-run")
	rs.mu.Lock()
	state := rs.state
	rs.mu.Unlock()
	if state != protocol.StateExited {
		t.Fatalf("in-memory run state = %q", state)
	}
}

func TestStaleStartingRunIsFailed(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	hostID, err := hub.store.CreateHost(owner.ID, "start-timeout-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("silent-run", "", hostID, protocol.ModeStructured, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	hub.server.failStaleStartingRun("silent-run")
	run, _, err := hub.store.RunByID("silent-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != protocol.StateFailed || run.ErrorCode != ErrCodeTimeout || run.EndedAt == nil {
		t.Fatalf("silent run was not failed: %+v", run)
	}
	if id, active := hub.store.ActiveRunForSession(run.SessionID); active {
		t.Fatalf("session stayed blocked by %s", id)
	}
}

func TestStartingRunWithEarlyOutputIsNotFailed(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	hostID, err := hub.store.CreateHost(owner.ID, "active-start-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("active-run", "", hostID, protocol.ModeTerminal, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	hub.server.appendRunOutput("active-run", 1, []byte("booting"))
	hub.server.failStaleStartingRun("active-run")
	run, _, err := hub.store.RunByID("active-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != protocol.StateStarting || run.EndedAt != nil {
		t.Fatalf("a run that already produced output was failed: %+v", run)
	}
}

func TestAdoptedTerminalRunDropsSyntheticError(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	hostID, err := hub.store.CreateHost(owner.ID, "adopt-terminal", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("adopt-terminal-run", "", hostID, protocol.ModeTerminal, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	hub.store.SetRunError("adopt-terminal-run", ErrCodeNetwork, "hub restarted before the host re-adopted the run")
	hub.store.UpdateRunState("adopt-terminal-run", protocol.StateFailed)
	hub.store.AdoptRunState("adopt-terminal-run", protocol.StateExited)
	run, _, err := hub.store.RunByID("adopt-terminal-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != protocol.StateExited || run.ErrorCode != "" || run.ErrorMessage != "" || run.EndedAt == nil {
		t.Fatalf("adopted terminal run kept stale metadata: %+v", run)
	}
	// A late non-terminal update must not reopen it.
	hub.store.UpdateRunState("adopt-terminal-run", protocol.StateRunning)
	run, _, err = hub.store.RunByID("adopt-terminal-run")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != protocol.StateExited {
		t.Fatalf("late update reopened a finished run: %+v", run)
	}
}

func TestHostViewerGetsRunStateButNotRunErrors(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	hub.setupOK()
	owner := hub.testOwner()
	viewer, err := hub.store.CreateUserWithRole("run-viewer", "hash", "secret", "viewer")
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "control-host", make([]byte, 32), "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.SetHostGrant(hostID, viewer.ID, "view"); err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateRun("control-run", "", hostID, protocol.ModeStructured, owner.ID, "device"); err != nil {
		t.Fatal(err)
	}
	viewerConn := &clientConn{user: viewer, send: make(chan protocol.ServerEnvelope, 8), subs: map[string]bool{}}
	hub.server.mu.Lock()
	hub.server.clients[viewerConn] = struct{}{}
	hub.server.mu.Unlock()
	defer func() {
		hub.server.mu.Lock()
		delete(hub.server.clients, viewerConn)
		hub.server.mu.Unlock()
	}()

	hub.server.broadcast(protocol.ServerEnvelope{Type: "run.state", RunID: "control-run", State: protocol.StateRunning})
	select {
	case msg := <-viewerConn.send:
		if msg.Type != "run.state" || msg.State != protocol.StateRunning {
			t.Fatalf("viewer received %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("host viewer did not receive the run state")
	}
	hub.server.broadcast(protocol.ServerEnvelope{Type: "run.error", RunID: "control-run", Error: "secret path"})
	select {
	case msg := <-viewerConn.send:
		t.Fatalf("run error leaked to a host viewer: %+v", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPasskeyChallengesAreBoundedPerUser(t *testing.T) {
	var store passkeySessionStore
	store.data = map[string]passkeySession{}
	ids := make([]string, 0, maxPasskeySessionsPerUser+1)
	for i := 0; i < maxPasskeySessionsPerUser; i++ {
		id, err := store.put(passkeySession{userID: "user-a", kind: "login"})
		if err != nil {
			t.Fatalf("challenge %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	// A caller of a login challenge is unauthenticated and picks the username,
	// so a full per-user budget must evict this user's oldest challenge instead
	// of refusing the new one; otherwise an attacker could lock the real user
	// out of passkey login and step-up for five minutes.
	if _, err := store.put(passkeySession{userID: "user-a", kind: "login"}); err != nil {
		t.Fatalf("per-user cap refused a new challenge instead of evicting: %v", err)
	}
	if _, ok := store.take(ids[0], "login"); ok {
		t.Fatal("the oldest challenge was not evicted")
	}
	// A step-up or registration challenge belongs to a ceremony the user is
	// already performing. Eight unauthenticated login-begins fit inside the login
	// limiter, so counting it as evictable would let an attacker invalidate the
	// assertion the user is about to answer.
	if _, err := store.put(passkeySession{userID: "user-a", kind: "stepup"}); err != nil {
		t.Fatalf("step-up challenge: %v", err)
	}
	for i := 0; i < maxPasskeySessionsPerUser; i++ {
		if _, err := store.put(passkeySession{userID: "user-a", kind: "login"}); err != nil {
			t.Fatalf("login challenge %d: %v", i, err)
		}
	}
	stepupKept := false
	store.mu.Lock()
	for _, sess := range store.data {
		if sess.userID == "user-a" && sess.kind == "stepup" {
			stepupKept = true
		}
	}
	store.mu.Unlock()
	if !stepupKept {
		t.Fatal("a login challenge evicted the user's pending step-up challenge")
	}
}
