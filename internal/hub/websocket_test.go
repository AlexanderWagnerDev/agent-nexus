package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
	"github.com/coder/websocket"
)

func wsURL(hub *apiTestHub, path string) string {
	u, _ := url.Parse(hub.http.URL)
	u.Scheme = "ws"
	if i := strings.IndexByte(path, '?'); i >= 0 {
		u.Path = path[:i]
		u.RawQuery = path[i+1:]
	} else {
		u.Path = path
	}
	return u.String()
}

func (h *apiTestHub) readEnvelope(t *testing.T, conn *websocket.Conn, timeout time.Duration) protocol.Envelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read envelope: %v", err)
	}
	var envelope protocol.Envelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	return envelope
}

func (h *apiTestHub) writeEnvelope(t *testing.T, conn *websocket.Conn, envelope protocol.Envelope) {
	t.Helper()
	data, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write envelope: %v", err)
	}
}

func TestHostWebSocketChallengeAndReplay(t *testing.T) {
	hub := newSetupHub(t)
	owner, _ := hub.store.UserByUsername("owner")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "ws-host", public, "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateHostConfirmation(hostID, "111-222"); err != nil {
		t.Fatal(err)
	}
	if err := hub.store.ConfirmHost(owner.ID, hostID); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(hub, "/v1/host/connect?host_id="+hostID), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")
	hello := hub.readEnvelope(t, conn, 5*time.Second)
	if hello.Type != "hello" || hello.Nonce == "" {
		t.Fatalf("hello: %+v", hello)
	}
	linkNonce := "link-nonce-1"
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(hello.Nonce)))
	hub.writeEnvelope(t, conn, protocol.Envelope{
		Type: "auth", Protocol: protocol.Version, Signature: signature, SessionNonce: linkNonce,
		HostName: "ws-host", OS: "linux", Arch: "amd64", Version: "alpha",
	})
	auth := hub.readEnvelope(t, conn, 5*time.Second)
	if auth.Type != "auth.ok" {
		t.Fatalf("auth: %+v", auth)
	}
	// Signed commands are bound to this host and this connection: both fields
	// travel in the signed payload and are echoed from the auth message. The
	// feature flag makes the host require the binding instead of accepting an
	// empty field (which a relay could force by stripping the nonce).
	if auth.HostID != hostID || auth.SessionNonce != linkNonce {
		t.Fatalf("auth.ok is not bound: host %q nonce %q", auth.HostID, auth.SessionNonce)
	}
	if !strings.Contains(strings.Join(auth.Features, ","), "link-binding-v1") {
		t.Fatalf("auth.ok does not advertise the binding: %v", auth.Features)
	}
	if err := hub.server.sendHost(hostID, protocol.Envelope{Type: "request", RequestID: "req-1", Method: "rescan"}); err != nil {
		t.Fatal(err)
	}
	command := hub.readEnvelope(t, conn, 5*time.Second)
	if command.Type != "request" || command.HostID != hostID || command.SessionNonce != linkNonce {
		t.Fatalf("host command is not bound to host and connection: %+v", command)
	}

	// A host that does not announce a connection nonce (an older daemon) must
	// keep receiving envelopes without the binding fields: it reconstructs the
	// signed payload without them. Close the first link first so registering
	// the next one does not wait for its close handshake.
	_ = conn.Close(websocket.StatusNormalClosure, "done")
	legacy, _, err := websocket.Dial(ctx, wsURL(hub, "/v1/host/connect?host_id="+hostID), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close(websocket.StatusNormalClosure, "done")
	legacyHello := hub.readEnvelope(t, legacy, 5*time.Second)
	legacySignature := base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(legacyHello.Nonce)))
	hub.writeEnvelope(t, legacy, protocol.Envelope{
		Type: "auth", Protocol: protocol.Version, Signature: legacySignature,
		HostName: "ws-host", OS: "linux", Arch: "amd64", Version: "alpha",
	})
	legacyAuth := hub.readEnvelope(t, legacy, 5*time.Second)
	if legacyAuth.Type != "auth.ok" || legacyAuth.HostID != "" || legacyAuth.SessionNonce != "" {
		t.Fatalf("legacy host received binding fields: %+v", legacyAuth)
	}
	if err := hub.server.sendHost(hostID, protocol.Envelope{Type: "request", RequestID: "req-2", Method: "rescan"}); err != nil {
		t.Fatal(err)
	}
	if legacyCommand := hub.readEnvelope(t, legacy, 5*time.Second); legacyCommand.HostID != "" || legacyCommand.SessionNonce != "" {
		t.Fatalf("legacy host command carries binding fields: %+v", legacyCommand)
	}

	// A fresh connection gets a new nonce; the old signature must be rejected.
	replay, _, err := websocket.Dial(ctx, wsURL(hub, "/v1/host/connect?host_id="+hostID), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close(websocket.StatusNormalClosure, "done")
	if hello2 := hub.readEnvelope(t, replay, 5*time.Second); hello2.Nonce == "" || hello2.Nonce == hello.Nonce {
		t.Fatalf("nonce was not fresh: %+v", hello2)
	}
	hub.writeEnvelope(t, replay, protocol.Envelope{Type: "auth", Protocol: protocol.Version, Signature: signature})
	if err := hub.readEnvelope(t, replay, 5*time.Second); err.Type != "auth.error" {
		t.Fatalf("replayed signature accepted: %+v", err)
	}

	// An unknown host is rejected before the upgrade.
	unknown, _, err := websocket.Dial(ctx, wsURL(hub, "/v1/host/connect?host_id=missing"), nil)
	if err == nil {
		unknown.Close(websocket.StatusNormalClosure, "unexpected")
		t.Fatal("unknown host was accepted")
	}
}

func TestHostWebSocketRequiresConfirmation(t *testing.T) {
	hub := newSetupHub(t)
	owner, _ := hub.store.UserByUsername("owner")
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "pending-host", public, "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateHostConfirmation(hostID, "333-444"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(hub, "/v1/host/connect?host_id="+hostID), nil)
	if err == nil {
		conn.Close(websocket.StatusNormalClosure, "unexpected")
		t.Fatal("unconfirmed host was accepted")
	}
}

func TestHostRevokedDuringHandshakeIsRejected(t *testing.T) {
	hub := newSetupHub(t)
	owner, _ := hub.store.UserByUsername("owner")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostID, err := hub.store.CreateHost(owner.ID, "revoked-mid-handshake", public, "linux", "amd64", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.store.CreateHostConfirmation(hostID, "555-666"); err != nil {
		t.Fatal(err)
	}
	if err := hub.store.ConfirmHost(owner.ID, hostID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(hub, "/v1/host/connect?host_id="+hostID), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")
	hello := hub.readEnvelope(t, conn, 5*time.Second)
	// Revoke after the pre-handshake check but before the signed auth reply:
	// the handshake window must not be a way around the revocation.
	if err := hub.store.RevokeHostByID(hostID); err != nil {
		t.Fatal(err)
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(hello.Nonce)))
	hub.writeEnvelope(t, conn, protocol.Envelope{
		Type: "auth", Protocol: protocol.Version, Signature: signature,
		HostName: "revoked-mid-handshake", OS: "linux", Arch: "amd64", Version: "alpha",
	})
	reply := hub.readEnvelope(t, conn, 5*time.Second)
	if reply.Type != "auth.error" || !strings.Contains(reply.Error, "revoked") {
		t.Fatalf("revoked host completed the handshake: %+v", reply)
	}
	// The handler unregisters the connection on its way out; the reply can be
	// read before that defer ran, so wait for it instead of asserting once.
	deadline := time.Now().Add(5 * time.Second)
	for hub.server.hostOnline(hostID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.server.hostOnline(hostID) {
		t.Fatal("revoked host was registered")
	}
}

func TestClientWebSocketRequiresAuthAndRejectsForeignRun(t *testing.T) {
	hub := newSetupHub(t)
	base, _ := url.Parse(hub.http.URL)
	cookies := hub.client.Jar.Cookies(base)
	var cookie string
	for _, c := range cookies {
		if c.Name == cookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	if cookie == "" {
		t.Fatal("session cookie missing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(hub, "/api/v1/ws"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {cookie}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")
	ready := hub.readEnvelope(t, conn, 5*time.Second)
	if ready.Type != "ready" {
		t.Fatalf("ready: %+v", ready)
	}
	hub.writeEnvelope(t, conn, protocol.Envelope{Type: "subscribe", RunID: "does-not-exist"})
	reply := hub.readEnvelope(t, conn, 5*time.Second)
	if reply.Type != "error" || !strings.Contains(reply.Error, "run not found") {
		t.Fatalf("foreign run subscribe: %+v", reply)
	}

	unauth, _, err := websocket.Dial(ctx, wsURL(hub, "/api/v1/ws"), nil)
	if err == nil {
		unauth.Close(websocket.StatusNormalClosure, "unexpected")
		t.Fatal("unauthenticated WebSocket was accepted")
	}
}
func TestClientWebSocketRejectsOversizedMessages(t *testing.T) {
	hub := newSetupHub(t)
	base, _ := url.Parse(hub.http.URL)
	var cookie string
	for _, c := range hub.client.Jar.Cookies(base) {
		if c.Name == cookieName {
			cookie = c.Name + "=" + c.Value
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL(hub, "/api/v1/ws"), &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {cookie}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")
	if ready := hub.readEnvelope(t, conn, 5*time.Second); ready.Type != "ready" {
		t.Fatalf("ready: %+v", ready)
	}
	huge := strings.Repeat("x", clientReadLimit+1024)
	if err := conn.Write(ctx, websocket.MessageText, []byte(huge)); err != nil {
		return // the peer already closed the connection, which is the expected outcome
	}
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("oversized client message did not close the connection")
	}
}
