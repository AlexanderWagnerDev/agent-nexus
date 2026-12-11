package hub

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
)

func (s *Server) handleHubKey(w http.ResponseWriter, r *http.Request) {
	public := s.signer.PublicKey()
	if public == "" {
		writeError(w, http.StatusServiceUnavailable, "hub signing is not configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"public_key": public})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": Version})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if err := s.store.db.Ping(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.UserCount()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"setup_required":       n == 0,
		"setup_token_required": s.cfg.SetupToken != "",
		"hub_name":             s.cfg.HubName,
		"version":              Version,
	})
}

type setupRequest struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	SetupToken string `json:"setup_token"`
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.UserCount()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n > 0 {
		writeError(w, http.StatusConflict, "hub is already set up")
		return
	}
	var req setupRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if s.cfg.SetupToken != "" {
		supplied := r.Header.Get("X-Nexus-Setup-Token")
		if supplied == "" {
			supplied = req.SetupToken
		}
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(s.cfg.SetupToken)) != 1 {
			writeError(w, http.StatusForbidden, "invalid setup token")
			return
		}
	} else if !loopbackPeer(peerHost(r.RemoteAddr)) || r.Header.Get("X-Forwarded-For") != "" {
		// Without a token, only a direct loopback connection may claim the
		// first account. A forwarded header means a proxy is relaying the
		// request, so it is not a local operator.
		writeError(w, http.StatusForbidden, "first-run setup requires NEXUS_SETUP_TOKEN when the request is not a direct loopback connection")
		return
	}
	req.Username = strings.TrimSpace(strings.ToLower(req.Username))
	if len(req.Username) < 3 || len(req.Username) > 64 {
		writeError(w, http.StatusBadRequest, "username must be 3-64 characters")
		return
	}
	hash, err := HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	secret := NewTOTPSecret()
	user, err := s.store.CreateFirstUser(req.Username, hash, secret)
	if errors.Is(err, ErrSetupComplete) {
		writeError(w, http.StatusConflict, "hub is already set up")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token, _, err := s.store.CreateSession(user.ID, deviceName(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setSessionCookie(w, token)
	s.audit(user.Username, "user.setup", map[string]string{"user_id": user.ID})
	writeJSON(w, http.StatusCreated, map[string]any{
		"username":     user.Username,
		"totp_secret":  secret,
		"totp_url":     TOTPURL("AgentNexus", user.Username, secret),
		"totp_enabled": false,
	})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTP     string `json:"totp"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	req.Username = strings.TrimSpace(strings.ToLower(req.Username))
	// The username is attacker-controlled before authentication and is kept
	// in the rate limiter and the append-only audit log. Stored hub accounts
	// are at most 64 characters, so anything longer can never match one.
	if len(req.Username) > 64 {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	key := s.clientIP(r) + "|" + req.Username
	if !s.loginLimiter.allow(key) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	user, err := s.store.UserByUsername(req.Username)
	if err != nil {
		// Equalize timing with a real password check so the response does not
		// reveal whether the username exists.
		_ = VerifyPasswordBounded(dummyPasswordHash(), req.Password)
		s.audit(req.Username, "auth.login_failed", map[string]string{"ip": s.clientIP(r)})
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if !VerifyPasswordBounded(user.PasswordHash, req.Password) {
		s.audit(req.Username, "auth.login_failed", map[string]string{"ip": s.clientIP(r)})
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if user.TOTPEnabled && !s.consumeTOTP(user, req.TOTP) {
		writeError(w, http.StatusUnauthorized, "invalid one-time code")
		return
	}
	token, device, err := s.store.CreateSession(user.ID, deviceName(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setSessionCookie(w, token)
	s.audit(user.Username, "auth.login", map[string]string{"device_id": device.ID, "ip": s.clientIP(r)})
	writeJSON(w, http.StatusOK, map[string]any{"username": user.Username, "role": user.Role})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	theme, err := s.store.UserTheme(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	prefs, err := s.store.NotificationPrefs(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byHost, err := s.store.ListNotificationHostPrefs(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	detail, err := s.store.UserTranscriptDetail(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"theme": theme, "notifications": notificationDefaults(prefs), "notifications_by_host": byHost,
		"transcript_detail": detail,
	})
}

func notificationDefaults(prefs map[string]bool) map[string]bool {
	out := map[string]bool{
		"approval": true, "completed": true, "failed": true, "disconnected": true,
	}
	for kind, enabled := range prefs {
		if _, known := out[kind]; known {
			out[kind] = enabled
		}
	}
	return out
}

func (s *Server) notificationHostAllowed(u User, hostID string) bool {
	if hostID == "" {
		return false
	}
	if _, err := s.store.HostByID(hostID); err != nil {
		return false
	}
	return s.hostPermission(u, hostID, "view")
}

type hostNotificationRequest struct {
	Notifications map[string]bool `json:"notifications"`
}

func (s *Server) handlePutHostNotificationPrefs(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	hostID := r.PathValue("hostID")
	if !s.notificationHostAllowed(u, hostID) {
		writeError(w, http.StatusNotFound, "host not found")
		return
	}
	var req hostNotificationRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := s.store.SetNotificationHostPrefs(u.ID, hostID, req.Notifications); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(u.Username, "user.notification_host_updated", map[string]string{"host_id": hostID})
	effective, _ := s.store.EffectiveNotificationPrefs(u.ID, hostID)
	writeJSON(w, http.StatusOK, map[string]any{"host_id": hostID, "notifications": effective})
}

func (s *Server) handleDeleteHostNotificationPrefs(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	hostID := r.PathValue("hostID")
	if !s.notificationHostAllowed(u, hostID) {
		writeError(w, http.StatusNotFound, "host not found")
		return
	}
	if err := s.store.DeleteNotificationHostPrefs(u.ID, hostID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(u.Username, "user.notification_host_reset", map[string]string{"host_id": hostID})
	writeJSON(w, http.StatusOK, map[string]string{"status": "reset"})
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	var req struct {
		Theme            *string          `json:"theme"`
		Notifications    *map[string]bool `json:"notifications"`
		TranscriptDetail *string          `json:"transcript_detail"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	// Validate every supplied field before the first write so a combined update
	// cannot persist one value and then fail on another.
	if req.Theme != nil {
		switch *req.Theme {
		case "system", "dark", "light":
		default:
			writeError(w, http.StatusBadRequest, "theme must be system, dark or light")
			return
		}
	}
	if req.TranscriptDetail != nil {
		switch *req.TranscriptDetail {
		case "chat", "normal", "full":
		default:
			writeError(w, http.StatusBadRequest, "transcript_detail must be chat, normal or full")
			return
		}
	}
	if req.Theme != nil {
		if err := s.store.SetUserTheme(u.ID, *req.Theme); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if req.Notifications != nil {
		prefs := map[string]bool{}
		for kind, enabled := range *req.Notifications {
			switch kind {
			case "approval", "completed", "failed", "disconnected":
				prefs[kind] = enabled
			}
		}
		if err := s.store.SetNotificationPrefs(u.ID, prefs); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if req.TranscriptDetail != nil {
		if err := s.store.SetUserTranscriptDetail(u.ID, *req.TranscriptDetail); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	theme, err := s.store.UserTheme(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	prefs, err := s.store.NotificationPrefs(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	byHost, err := s.store.ListNotificationHostPrefs(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	detail, err := s.store.UserTranscriptDetail(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(u.Username, "user.settings_updated", map[string]any{"theme": theme, "notifications": notificationDefaults(prefs), "transcript_detail": detail})
	writeJSON(w, http.StatusOK, map[string]any{
		"theme": theme, "notifications": notificationDefaults(prefs), "notifications_by_host": byHost,
		"transcript_detail": detail,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if token := tokenFrom(r); token != "" {
		_ = s.store.RevokeSession(token)
	}
	// The browser socket is authenticated by that cookie. Close it so the
	// signed-out tab cannot keep using the connection.
	s.closeDevice(deviceFrom(r).ID)
	s.clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	d := deviceFrom(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           u.ID,
		"username":     u.Username,
		"role":         u.Role,
		"totp_enabled": u.TOTPEnabled,
		"device":       d,
		"hub_name":     s.cfg.HubName,
	})
}

type totpBeginResponse struct {
	Secret string `json:"secret"`
	URL    string `json:"url"`
}

func (s *Server) handleTOTPBegin(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	secret := NewTOTPSecret()
	writeJSON(w, http.StatusOK, totpBeginResponse{Secret: secret, URL: TOTPURL("AgentNexus", u.Username, secret)})
}

type totpEnableRequest struct {
	Secret string `json:"secret"`
	Code   string `json:"code"`
}

func (s *Server) handleTOTPEnable(w http.ResponseWriter, r *http.Request) {
	var req totpEnableRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	req.Secret = strings.ToUpper(strings.TrimSpace(req.Secret))
	// A degenerate secret (empty or one decoded byte) still produces a valid
	// six-digit code, so validating only the code would let a caller enrol a
	// second factor they fully control. Require the 160-bit shape this hub
	// issues; the same caller is enrolled either way, so the shape check is
	// about refusing a trivially guessable secret, not about provenance.
	if len(req.Secret) != newTOTPSecretLen || len(req.Secret)%8 != 0 {
		writeError(w, http.StatusBadRequest, "secret must be 32 base32 characters")
		return
	}
	if _, err := b32.DecodeString(req.Secret); err != nil {
		writeError(w, http.StatusBadRequest, "secret must be 32 base32 characters")
		return
	}
	if !ValidateTOTP(req.Secret, req.Code) {
		writeError(w, http.StatusBadRequest, "invalid one-time code")
		return
	}
	// Burn the enrollment code as well: it is a valid login code until its
	// window ends.
	step := matchTOTPStep(req.Secret, req.Code)
	u := userFrom(r)
	if err := s.store.SetTOTP(u.ID, req.Secret, true, step); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(u.Username, "auth.totp_enabled", nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "enabled"})
}

func (s *Server) handleSetDeviceKey(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	var req struct {
		Algorithm string `json:"algorithm"`
		PublicKey string `json:"public_key"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	req.Algorithm = strings.ToLower(strings.TrimSpace(req.Algorithm))
	key, err := base64.StdEncoding.DecodeString(req.PublicKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "public_key must be base64")
		return
	}
	switch req.Algorithm {
	case "ed25519":
		if len(key) != ed25519.PublicKeySize {
			writeError(w, http.StatusBadRequest, "ed25519 public key must be 32 bytes")
			return
		}
	case "p256":
		if _, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), key); err != nil {
			writeError(w, http.StatusBadRequest, "p256 public key must be an uncompressed point")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "algorithm must be ed25519 or p256")
		return
	}
	if err := s.store.SetDevicePublicKey(u.ID, r.PathValue("id"), req.Algorithm, req.PublicKey); err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(u.Username, "device.key_registered", map[string]string{"device_id": r.PathValue("id"), "algorithm": req.Algorithm})
	writeJSON(w, http.StatusOK, map[string]string{"status": "registered", "algorithm": req.Algorithm})
}

func (s *Server) handleDeleteDeviceKey(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	if err := s.store.DeleteDevicePublicKey(u.ID, r.PathValue("id")); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(u.Username, "device.key_removed", map[string]string{"device_id": r.PathValue("id")})
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	devices, err := s.store.ListDevices(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	current := deviceFrom(r).ID
	writeJSON(w, http.StatusOK, map[string]any{"devices": devices, "current_device_id": current})
}

func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == deviceFrom(r).ID {
		writeError(w, http.StatusBadRequest, "cannot revoke the current device here")
		return
	}
	u := userFrom(r)
	if err := s.store.RevokeDevice(u.ID, id); err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "device not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.closeDevice(id)
	s.audit(u.Username, "device.revoked", map[string]string{"device_id": id})
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

// handleRevokeOtherDevices signs out every other device for the current user.
// It requires step-up because it can interrupt active work elsewhere.
func (s *Server) handleRevokeOtherDevices(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	current := deviceFrom(r).ID
	ids, err := s.store.RevokeOtherDevices(u.ID, current)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, id := range ids {
		s.closeDevice(id)
	}
	s.audit(u.Username, "device.revoked_others", map[string]any{"count": len(ids)})
	writeJSON(w, http.StatusOK, map[string]any{"revoked": len(ids)})
}

// ---- hosts ----
