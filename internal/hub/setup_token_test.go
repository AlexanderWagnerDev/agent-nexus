package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSetupRequiresConfiguredToken(t *testing.T) {
	hub := newAPITestHub(t, Config{SetupToken: "setup-secret"})

	status, body := hub.do(nil, http.MethodGet, "/api/v1/setup/status", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("setup status = %d: %s", status, body)
	}
	var state struct {
		Required bool `json:"setup_required"`
		Token    bool `json:"setup_token_required"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatal(err)
	}
	if !state.Required || !state.Token {
		t.Fatalf("setup status did not advertise the token: %s", body)
	}

	request := map[string]string{"username": "owner", "password": "correct-horse-battery"}
	status, body = hub.do(nil, http.MethodPost, "/api/v1/setup", request, nil)
	if status != http.StatusForbidden {
		t.Fatalf("setup without a token = %d: %s", status, body)
	}

	request["setup_token"] = "wrong"
	status, body = hub.do(nil, http.MethodPost, "/api/v1/setup", request, nil)
	if status != http.StatusForbidden {
		t.Fatalf("setup with a wrong token = %d: %s", status, body)
	}

	request["setup_token"] = "setup-secret"
	status, body = hub.do(nil, http.MethodPost, "/api/v1/setup", request, nil)
	if status != http.StatusCreated {
		t.Fatalf("setup with the configured token = %d: %s", status, body)
	}
}

func TestSetupWithoutTokenIsLoopbackOnly(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	body, err := json.Marshal(map[string]string{"username": "owner", "password": "correct-horse-battery"})
	if err != nil {
		t.Fatal(err)
	}
	do := func(remote, forwarded string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/setup", bytes.NewReader(body))
		req.RemoteAddr = remote
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Nexus-Request", "1")
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		rec := httptest.NewRecorder()
		hub.server.Handler().ServeHTTP(rec, req)
		return rec
	}

	if rec := do("203.0.113.7:4242", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("public setup without a token = %d: %s", rec.Code, rec.Body.String())
	}
	// A loopback proxy relaying a remote client is not a local operator.
	if rec := do("127.0.0.1:4242", "203.0.113.9"); rec.Code != http.StatusForbidden {
		t.Fatalf("proxied setup without a token = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do("127.0.0.1:4242", ""); rec.Code != http.StatusCreated {
		t.Fatalf("loopback setup without a token = %d: %s", rec.Code, rec.Body.String())
	}
}
