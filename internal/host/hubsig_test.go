package host

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

func signedEnvelope(t *testing.T, key ed25519.PrivateKey, envelope protocol.Envelope) protocol.Envelope {
	t.Helper()
	if err := protocol.SignEnvelope(key, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope
}

func TestVerifyHubEnvelope(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		cfg:       Config{HubPublicKey: base64.StdEncoding.EncodeToString(public), HostID: "host-a"},
		hubNonces: map[string]time.Time{},
	}
	envelope := signedEnvelope(t, private, protocol.Envelope{Type: "run.prompt", RunID: "run-1", Message: "hello", HostID: "host-a", SessionNonce: "link-1"})
	if err := d.verifyHubEnvelope(&envelope, "link-1", false); err != nil {
		t.Fatalf("bound command rejected: %v", err)
	}
	if err := d.verifyHubEnvelope(&envelope, "link-1", false); err == nil {
		t.Fatal("replayed command accepted")
	}
	next := protocol.Envelope{Type: "run.prompt", RunID: "run-2", Message: "hello"}
	next = signedEnvelope(t, private, next)
	tampered := next
	tampered.Message = "tampered"
	if err := d.verifyHubEnvelope(&tampered, "link-1", false); err == nil {
		t.Fatal("tampered command accepted")
	}
	legacy := &Daemon{cfg: Config{}}
	if err := legacy.verifyHubEnvelope(&tampered, "link-1", false); err != nil {
		t.Fatalf("legacy unsigned host rejected: %v", err)
	}
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	wrong := &Daemon{cfg: Config{HubPublicKey: base64.StdEncoding.EncodeToString(other)}, hubNonces: map[string]time.Time{}}
	if err := wrong.verifyHubEnvelope(&envelope, "link-1", false); err == nil {
		t.Fatal("command signed by another key accepted")
	}
}

// A signed command captured from another host or another connection must be
// rejected even when its signature and timestamp are still valid.
func TestVerifyHubEnvelopeBindsHostAndConnection(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{HubPublicKey: base64.StdEncoding.EncodeToString(public), HostID: "host-a"}, hubNonces: map[string]time.Time{}}

	foreignHost := signedEnvelope(t, private, protocol.Envelope{Type: "run.start", RunID: "run-1", HostID: "host-b", SessionNonce: "link-1"})
	if err := d.verifyHubEnvelope(&foreignHost, "link-1", false); err == nil {
		t.Fatal("command addressed to another host was accepted")
	}
	foreignLink := signedEnvelope(t, private, protocol.Envelope{Type: "run.start", RunID: "run-1", HostID: "host-a", SessionNonce: "link-2"})
	if err := d.verifyHubEnvelope(&foreignLink, "link-1", false); err == nil {
		t.Fatal("command from another connection was accepted")
	}
	// An older hub sends no binding fields; the host keeps working with it.
	legacy := signedEnvelope(t, private, protocol.Envelope{Type: "run.start", RunID: "run-1"})
	if err := d.verifyHubEnvelope(&legacy, "link-1", false); err != nil {
		t.Fatalf("command from a hub without binding fields rejected: %v", err)
	}
	// Once the hub advertised the binding in its signed auth.ok, a missing
	// field means it was stripped in transit.
	stripped := signedEnvelope(t, private, protocol.Envelope{Type: "run.start", RunID: "run-1", HostID: "host-a"})
	if err := d.verifyHubEnvelope(&stripped, "link-1", true); err == nil {
		t.Fatal("strict mode accepted a command without the connection binding")
	}
	bound := signedEnvelope(t, private, protocol.Envelope{Type: "run.start", RunID: "run-1", HostID: "host-a", SessionNonce: "link-1"})
	if err := d.verifyHubEnvelope(&bound, "link-1", true); err != nil {
		t.Fatalf("strict mode rejected a bound command: %v", err)
	}
}
