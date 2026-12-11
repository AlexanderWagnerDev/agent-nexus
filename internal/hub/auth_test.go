package hub

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRateLimiterMapIsBounded(t *testing.T) {
	limiter := newRateLimiter(5, time.Minute)
	limiter.maxEntries = 4
	for i := 0; i < 100; i++ {
		limiter.allow(fmt.Sprintf("attacker-%d", i))
	}
	limiter.mu.Lock()
	size := len(limiter.entries)
	limiter.mu.Unlock()
	if size > limiter.maxEntries {
		t.Fatalf("rate limiter map grew to %d entries, max %d", size, limiter.maxEntries)
	}

	// The window is still enforced for a key that is present.
	for i := 0; i < 5; i++ {
		if !limiter.allow("stable") {
			t.Fatalf("attempt %d was rejected before the limit", i)
		}
	}
	if limiter.allow("stable") {
		t.Fatal("the limiter did not enforce its limit")
	}
}

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword("test-password-123")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "test-password-123") {
		t.Fatal("valid password was rejected")
	}
	if VerifyPassword(hash, "wrong-password") {
		t.Fatal("invalid password was accepted")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short password was accepted")
	}
}

func TestPairingCodeFormat(t *testing.T) {
	for i := 0; i < 50; i++ {
		code := newPairingCode()
		if !ValidatePairingCode(code) {
			t.Fatalf("generated code %q is invalid", code)
		}
		if strings.ContainsRune(code, 0) {
			t.Fatalf("generated code %q contains a NUL byte", code)
		}
	}
}

func TestTOTPEnrollmentRejectsSelfChosenSecret(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	if status, body := hub.setup(); status != http.StatusCreated {
		t.Fatalf("setup: %d %s", status, body)
	}
	if status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/step-up/password",
		map[string]string{"password": "correct-horse-battery"}, nil); status != http.StatusOK {
		t.Fatalf("step-up: %d %s", status, body)
	}
	// An empty secret still yields a valid six-digit code, so a code-only check
	// let a caller enrol a degenerate secret, which is the same as no usable
	// second factor. The shape check requires 32 base32 characters; provenance
	// is not enforced, so a caller may still choose a 160-bit secret of their
	// own. That is acceptable for an authenticated, step-up-confirmed action:
	// the caller proves control of the code they will later present.
	now := time.Now().UTC().Unix() / 30
	for _, secret := range []string{"", "A", "ABCDEFGH"} {
		status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/totp/enable",
			map[string]string{"secret": secret, "code": totpAt(secret, now)}, nil)
		expectStatus(t, status, http.StatusBadRequest, body, "self-chosen TOTP secret")
	}
	// A hub-issued 160-bit secret still enrols.
	secret := NewTOTPSecret()
	status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/totp/enable",
		map[string]string{"secret": secret, "code": totpAt(secret, now)}, nil)
	expectStatus(t, status, http.StatusOK, body, "hub-issued TOTP secret")
}

func TestLoginBoundsAttackerControlledUsername(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	if status, body := hub.setup(); status != http.StatusCreated {
		t.Fatalf("setup: %d %s", status, body)
	}
	// Unauthenticated input must not be retained: the old handler used the raw
	// username as the rate-limit key and as the audit actor, so one 1 MiB value
	// per attempt could exhaust memory and grow hub.db without bound.
	long := strings.Repeat("a", 900_000)
	status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/login",
		map[string]string{"username": long, "password": "irrelevant"}, nil)
	expectStatus(t, status, http.StatusUnauthorized, body, "oversized login username")
	hub.server.loginLimiter.mu.Lock()
	for key := range hub.server.loginLimiter.entries {
		if len(key) > 128 {
			hub.server.loginLimiter.mu.Unlock()
			t.Fatalf("rate limiter kept a %d byte key", len(key))
		}
	}
	hub.server.loginLimiter.mu.Unlock()
	events, err := hub.store.ListAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if len(event.Actor) > 128 {
			t.Fatalf("audit log kept a %d byte actor", len(event.Actor))
		}
	}
}

func TestTOTP(t *testing.T) {
	secret := NewTOTPSecret()
	now := time.Now().UTC().Unix() / 30
	code := totpAt(secret, now)
	if !ValidateTOTP(secret, code) {
		t.Fatal("current TOTP code was rejected")
	}
	if ValidateTOTP(secret, "000000") {
		t.Fatal("obviously wrong TOTP code was accepted")
	}
}

func TestTOTPStepCannotBeReused(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	if status, body := hub.setup(); status != http.StatusCreated {
		t.Fatalf("setup: %d %s", status, body)
	}
	user, err := hub.store.UserByUsername("owner")
	if err != nil {
		t.Fatal(err)
	}
	step := time.Now().UTC().Unix() / 30
	secret := NewTOTPSecret()
	if err := hub.store.SetTOTP(user.ID, secret, true, step); err != nil {
		t.Fatal(err)
	}
	if hub.store.ConsumeTOTPStep(user.ID, step) {
		t.Fatal("the enrollment step was accepted twice")
	}
	if !hub.store.ConsumeTOTPStep(user.ID, step+1) {
		t.Fatal("a newer step was rejected")
	}
	if hub.store.ConsumeTOTPStep(user.ID, step+1) || hub.store.ConsumeTOTPStep(user.ID, step) {
		t.Fatal("a burned step was accepted again")
	}
	// Re-enrolling the same secret with an older code must not lower the
	// burned step.
	if err := hub.store.SetTOTP(user.ID, secret, true, step); err != nil {
		t.Fatal(err)
	}
	if hub.store.ConsumeTOTPStep(user.ID, step+1) {
		t.Fatal("re-enrollment made a burned code valid again")
	}
	// A different secret starts a new counter.
	if err := hub.store.SetTOTP(user.ID, NewTOTPSecret(), true, step); err != nil {
		t.Fatal(err)
	}
	if !hub.store.ConsumeTOTPStep(user.ID, step+1) {
		t.Fatal("a new secret did not reset the counter")
	}
}

func TestTOTPCodeCannotBeReplayedOnLogin(t *testing.T) {
	hub := newAPITestHub(t, Config{})
	if status, body := hub.setup(); status != http.StatusCreated {
		t.Fatalf("setup: %d %s", status, body)
	}
	if status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/step-up/password", map[string]string{"password": "correct-horse-battery"}, nil); status != http.StatusOK {
		t.Fatalf("step-up: %d %s", status, body)
	}
	secret := NewTOTPSecret()
	enrollStep := time.Now().UTC().Unix() / 30
	if status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/totp/enable", map[string]string{"secret": secret, "code": totpAt(secret, enrollStep)}, nil); status != http.StatusOK {
		t.Fatalf("enable TOTP: %d %s", status, body)
	}
	// The enrollment code is burned; the next step's code is still usable once.
	loginStep := time.Now().UTC().Unix() / 30
	if loginStep <= enrollStep {
		loginStep = enrollStep + 1
	}
	login := map[string]string{"username": "owner", "password": "correct-horse-battery", "totp": totpAt(secret, loginStep)}
	if status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/login", login, nil); status != http.StatusOK {
		t.Fatalf("login with TOTP: %d %s", status, body)
	}
	if status, body := hub.do(nil, http.MethodPost, "/api/v1/auth/login", login, nil); status != http.StatusUnauthorized {
		t.Fatalf("replayed TOTP login: %d %s", status, body)
	}
}
