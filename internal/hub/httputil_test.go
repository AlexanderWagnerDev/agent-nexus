package hub

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The prompt queue is the only endpoint that carries base64 attachments. Its
// real limit must exceed the default 1 MiB or the composer's 16 MiB total
// attachment allowance can never be used.
func TestBodyLimitAllowsQueuedPromptAttachments(t *testing.T) {
	body := bytes.Repeat([]byte("a"), 2<<20)
	var read int
	handler := bodyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("prompt queue body was rejected: %v", err)
			return
		}
		read = len(data)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-1/queue", bytes.NewReader(body))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if read != len(body) {
		t.Fatalf("prompt queue body was truncated: %d of %d bytes", read, len(body))
	}

	// Every other endpoint keeps the small bound.
	var otherErr error
	handler = bodyLimit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, otherErr = io.ReadAll(r.Body)
	}))
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if otherErr == nil {
		t.Fatal("oversized login body was not bounded")
	}
}

func TestClientIPHonoursOnlyExplicitTrustedProxies(t *testing.T) {
	trust, err := parseProxyTrust([]string{"10.0.0.0/8", "192.0.2.10"})
	if err != nil {
		t.Fatal(err)
	}

	direct := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	direct.RemoteAddr = "203.0.113.7:4242"
	direct.Header.Set("X-Forwarded-For", "10.0.0.1")
	if got := clientIP(direct, trust); got != "203.0.113.7" {
		t.Fatalf("public peer spoofed its address: %q", got)
	}

	// A private peer is not a proxy unless it is configured; otherwise a LAN
	// client can rotate the header and bypass the per-IP limiter.
	private := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	private.RemoteAddr = "172.16.5.5:4242"
	private.Header.Set("X-Forwarded-For", "198.51.100.9")
	if got := clientIP(private, trust); got != "172.16.5.5" {
		t.Fatalf("unconfigured private peer spoofed its address: %q", got)
	}

	// A configured CIDR is trusted, and only the rightmost entry counts.
	proxied := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	proxied.RemoteAddr = "10.1.2.3:4242"
	proxied.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.9")
	if got := clientIP(proxied, trust); got != "198.51.100.9" {
		t.Fatalf("proxied client address = %q", got)
	}

	// An exact IP entry works too.
	exact := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	exact.RemoteAddr = "192.0.2.10:4242"
	exact.Header.Set("X-Forwarded-For", "198.51.100.10")
	if got := clientIP(exact, trust); got != "198.51.100.10" {
		t.Fatalf("exact proxy address = %q", got)
	}

	// Loopback works without configuration.
	ipv6 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	ipv6.RemoteAddr = "[::1]:8080"
	ipv6.Header.Set("X-Forwarded-For", "2001:db8::5")
	if got := clientIP(ipv6, nil); got != "2001:db8::5" {
		t.Fatalf("loopback proxy address = %q", got)
	}

	if _, err := parseProxyTrust([]string{"not-an-ip"}); err == nil {
		t.Fatal("invalid trusted proxy was accepted")
	}
}
