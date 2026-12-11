package host

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

const hubSignatureSkew = 5 * time.Minute

type hubKeyResponse struct {
	PublicKey string `json:"public_key"`
	Error     string `json:"error"`
}

// FetchHubPublicKey reads the hub's command-signing key. Pairing uses this to
// pin the key; an existing host also calls it on startup when it was paired
// before command signing existed (trust on first use).
func FetchHubPublicKey(ctx context.Context, hubURL string) (string, error) {
	url := strings.TrimSuffix(hubURL, "/") + "/api/v1/hub-key"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	var parsed hubKeyResponse
	_ = json.Unmarshal(data, &parsed)
	if resp.StatusCode != http.StatusOK {
		if parsed.Error == "" {
			parsed.Error = resp.Status
		}
		return "", errors.New(parsed.Error)
	}
	// Reject a malformed key before it is pinned: a bad pin is unrecoverable
	// because the daemon only fetches the key while none is stored.
	raw, err := base64.StdEncoding.DecodeString(parsed.PublicKey)
	if err != nil {
		return "", fmt.Errorf("hub returned an invalid public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return "", fmt.Errorf("hub returned a public key that is not a 32-byte Ed25519 key")
	}
	return parsed.PublicKey, nil
}

// verifyHubEnvelope authenticates one hub command. linkNonce is the value this
// connection sent in its auth message: the hub echoes it in every signed
// envelope, so a command captured from another connection (or another host)
// is rejected even inside the timestamp window. With strict set, an envelope
// without the binding is rejected too - the hub advertised the capability in
// its signed auth.ok, so a missing field means it was stripped in transit.
func (d *Daemon) verifyHubEnvelope(envelope *protocol.Envelope, linkNonce string, strict bool) error {
	if d.cfg.HubPublicKey == "" {
		return nil
	}
	switch envelope.Type {
	case "hello", "auth.error":
		// These are sent before the authenticated link exists and cannot carry
		// a trusted signature.
		return nil
	}
	if envelope.HostID != "" && d.cfg.HostID != "" && envelope.HostID != d.cfg.HostID {
		return errors.New("command is addressed to another host")
	}
	if envelope.SessionNonce != "" && linkNonce != "" && envelope.SessionNonce != linkNonce {
		return errors.New("command belongs to another connection")
	}
	if strict && envelope.SessionNonce != linkNonce {
		return errors.New("command is missing the connection binding")
	}
	public, err := base64.StdEncoding.DecodeString(d.cfg.HubPublicKey)
	if err != nil || len(public) != ed25519.PublicKeySize {
		return errors.New("pinned hub public key is invalid")
	}
	if err := protocol.VerifyEnvelope(public, *envelope, time.Now().UTC(), hubSignatureSkew); err != nil {
		return err
	}
	d.hubNonceMu.Lock()
	defer d.hubNonceMu.Unlock()
	if d.hubNonces == nil {
		d.hubNonces = map[string]time.Time{}
	}
	now := time.Now()
	for nonce, seen := range d.hubNonces {
		if now.Sub(seen) > 2*hubSignatureSkew {
			delete(d.hubNonces, nonce)
		}
	}
	if _, seen := d.hubNonces[envelope.Nonce]; seen {
		return errors.New("replayed hub command")
	}
	d.hubNonces[envelope.Nonce] = now
	return nil
}
