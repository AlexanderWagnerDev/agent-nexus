package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
	"github.com/coder/websocket"
)

const (
	ed25519PublicKeySize = 32
	hostReadLimit        = 32 << 20
	clientReadLimit      = 24 << 20 // a prompt with 6 attachments of 8 MiB, base64-encoded
	runBufferBytes       = 4 << 20
	hostSendQueue        = 256
	clientSendQueue      = 512
	maxPromptBytes       = 256 << 10
	maxTerminalInputSize = 2 << 20 // base64 payload for a terminal paste
)

// Version is overridden at build time for release images and binaries.
var Version = "alpha"

// Server is the AgentNexus hub: REST API, browser WebSocket gateway, host
// link gateway, relay and metadata index.
type Server struct {
	cfg    Config
	store  *Store
	log    *slog.Logger
	assets http.Handler

	loginLimiter   *rateLimiter
	pairLimiter    *rateLimiter
	trustedProxies *proxyTrust

	mu       sync.RWMutex
	hosts    map[string]*hostConn
	clients  map[*clientConn]struct{}
	runs     map[string]*runState
	runHosts map[string]string
	pending  map[string]*pendingRequest

	startedAt time.Time

	vapidPublic  string
	vapidPrivate string
	epoch        string
	signer       *HubSigner

	updateMu           sync.Mutex
	hostUpdates        map[string]protocol.UpdateStatus
	lastUpdateNotified map[string]string
	lastUpdatePhase    map[string]string
	updateChecks       map[string]updateCheckCache

	indexMu   sync.Mutex
	hostIndex map[string]protocol.IndexStatus

	passkeySessions passkeySessionStore
	metrics         *metrics

	queueOnce       sync.Once
	queueKick       chan struct{}
	queueMu         sync.Mutex
	queueArmed      map[string]bool
	queueGraceMu    sync.Mutex
	queueGraceUntil time.Time

	notificationAllowPrivate bool
	mcpLimiter               *rateLimiter
	replay                   *replayGuard

	permMu sync.Mutex
	perms  map[string]permissionEntry

	// Serializes the concurrency-limit counts with the run insert so two
	// concurrent starts cannot both observe an open slot.
	runStartMu sync.Mutex
}

type permissionEntry struct {
	allowed bool
	expires time.Time
}

// updateCheckCache debounces a host-side release check, which performs an
// outbound HTTP request and rewrites the host's persisted update state.
type updateCheckCache struct {
	at  time.Time
	raw []byte
}

type pendingRequest struct {
	hostID    string
	requestID string
	method    string
	ch        chan protocol.Envelope
}

func NewServer(cfg Config, store *Store, logger *slog.Logger) *Server {
	if cfg.HubName == "" {
		cfg.HubName = "AgentNexus"
	}
	trust, err := parseProxyTrust(cfg.TrustedProxies)
	if err != nil {
		// Fail closed: an invalid entry must not silently widen proxy trust.
		logger.Warn("ignoring trusted proxy configuration", "error", err)
		trust = nil
	}
	s := &Server{
		cfg:                cfg,
		store:              store,
		log:                logger,
		loginLimiter:       newRateLimiter(10, 5*time.Minute),
		pairLimiter:        newRateLimiter(10, 10*time.Minute),
		trustedProxies:     trust,
		hosts:              map[string]*hostConn{},
		clients:            map[*clientConn]struct{}{},
		runs:               map[string]*runState{},
		runHosts:           map[string]string{},
		pending:            map[string]*pendingRequest{},
		passkeySessions:    passkeySessionStore{data: map[string]passkeySession{}},
		hostUpdates:        map[string]protocol.UpdateStatus{},
		lastUpdateNotified: map[string]string{},
		lastUpdatePhase:    map[string]string{},
		hostIndex:          map[string]protocol.IndexStatus{},
		epoch:              newID(),
		metrics:            newMetrics(),
		queueKick:          make(chan struct{}, 1),
		queueArmed:         map[string]bool{},
		mcpLimiter:         newRateLimiter(120, time.Minute),
		startedAt:          time.Now().UTC(),
		replay:             newReplayGuard(),
		perms:              map[string]permissionEntry{},
	}
	s.ensureVAPID()
	store.RecoverPromptQueue()
	// Close runs left active by a previous process before tasks are
	// reconciled, so a crashed delegation is not left "running" forever.
	if n := store.RecoverStaleRuns(); n > 0 {
		logger.Info("closed runs left active by the previous hub process", "runs", n)
		// Give reconnecting hosts time to re-adopt their runs before the queue
		// worker judges due prompts against the synthetic restart failure.
		s.queueGraceMu.Lock()
		s.queueGraceUntil = time.Now().Add(queueStartupGrace)
		s.queueGraceMu.Unlock()
	}
	store.ReconcileTasks()
	store.PurgeExpiredSessions()
	store.ResetTransientSessionStates()
	if queued, _ := store.HasQueuedPrompts(); queued {
		s.kickQueue()
	}
	return s
}

func (s *Server) SetAssets(h http.Handler) { s.assets = h }

func (s *Server) SetSigner(signer *HubSigner) { s.signer = signer }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	if s.cfg.MetricsEnabled {
		mux.HandleFunc("GET /metrics", s.handleMetrics)
	}
	mux.HandleFunc("GET /api/v1/setup/status", s.handleSetupStatus)
	mux.HandleFunc("POST /api/v1/setup", s.handleSetup)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/passkey/begin", s.handlePasskeyLoginBegin)
	mux.HandleFunc("POST /api/v1/auth/passkey/finish", s.handlePasskeyLoginFinish)
	mux.HandleFunc("POST /api/v1/auth/device-pair", s.handleDevicePair)
	mux.HandleFunc("GET /api/v1/hub-key", s.handleHubKey)
	mux.HandleFunc("POST /api/v1/hosts/pair", s.handlePairHost)

	mux.HandleFunc("POST /api/v1/auth/logout", s.requireAuth(s.handleLogout))
	mux.HandleFunc("GET /api/v1/me", s.requireAuth(s.handleMe))
	mux.HandleFunc("GET /api/v1/me/settings", s.requireAuth(s.handleGetSettings))
	mux.HandleFunc("PUT /api/v1/me/settings", s.requireAuth(s.handlePutSettings))
	mux.HandleFunc("PUT /api/v1/me/settings/notifications/hosts/{hostID}", s.requireAuth(s.handlePutHostNotificationPrefs))
	mux.HandleFunc("DELETE /api/v1/me/settings/notifications/hosts/{hostID}", s.requireAuth(s.handleDeleteHostNotificationPrefs))
	mux.HandleFunc("GET /api/v1/auth/step-up", s.requireAuth(s.handleStepUpStatus))
	mux.HandleFunc("POST /api/v1/auth/step-up/begin", s.requireAuth(s.handleStepUpBegin))
	mux.HandleFunc("POST /api/v1/auth/step-up/passkey", s.requireAuth(s.handleStepUpPasskeyFinish))
	mux.HandleFunc("POST /api/v1/auth/step-up/password", s.requireAuth(s.handleStepUpPassword))
	mux.HandleFunc("GET /api/v1/passkeys", s.requireAuth(s.handlePasskeys))
	mux.HandleFunc("POST /api/v1/auth/passkey/register/begin", s.requireAuth(s.requireStepUp(s.handlePasskeyRegisterBegin)))
	mux.HandleFunc("POST /api/v1/auth/passkey/register/finish", s.requireAuth(s.requireStepUp(s.handlePasskeyRegisterFinish)))
	mux.HandleFunc("POST /api/v1/auth/totp/begin", s.requireAuth(s.requireStepUp(s.handleTOTPBegin)))
	mux.HandleFunc("POST /api/v1/auth/totp/enable", s.requireAuth(s.requireStepUp(s.handleTOTPEnable)))
	mux.HandleFunc("GET /api/v1/devices", s.requireAuth(s.handleDevices))
	mux.HandleFunc("PUT /api/v1/devices/{id}/key", s.requireAuth(s.requireStepUp(s.handleSetDeviceKey)))
	mux.HandleFunc("DELETE /api/v1/devices/{id}/key", s.requireAuth(s.requireStepUp(s.handleDeleteDeviceKey)))
	mux.HandleFunc("DELETE /api/v1/devices/{id}", s.requireAuth(s.requireStepUp(s.handleRevokeDevice)))
	mux.HandleFunc("POST /api/v1/devices/revoke-others", s.requireAuth(s.requireStepUp(s.handleRevokeOtherDevices)))
	mux.HandleFunc("POST /api/v1/devices/pairing", s.requireAuth(s.requireStepUp(s.handleCreateDevicePairing)))
	mux.HandleFunc("GET /api/v1/push/key", s.requireAuth(s.handlePushKey))
	mux.HandleFunc("POST /api/v1/push/subscribe", s.requireAuth(s.handlePushSubscribe))
	mux.HandleFunc("POST /api/v1/push/unsubscribe", s.requireAuth(s.handlePushUnsubscribe))
	mux.HandleFunc("GET /api/v1/users", s.requireAuth(s.handleUsers))
	mux.HandleFunc("POST /api/v1/users", s.requireAuth(s.requireStepUp(s.handleCreateUser)))
	mux.HandleFunc("PATCH /api/v1/users/{id}", s.requireAuth(s.requireStepUp(s.handleUpdateUser)))
	mux.HandleFunc("GET /api/v1/hosts/{id}/grants", s.requireAuth(s.handleHostGrants))
	mux.HandleFunc("PUT /api/v1/hosts/{id}/grants/{userID}", s.requireAuth(s.requireStepUp(s.handleSetHostGrant)))
	mux.HandleFunc("DELETE /api/v1/hosts/{id}/grants/{userID}", s.requireAuth(s.requireStepUp(s.handleDeleteHostGrant)))

	mux.HandleFunc("GET /api/v1/hosts", s.requireAuth(s.handleHosts))
	mux.HandleFunc("GET /api/v1/hosts/{id}", s.requireAuth(s.handleHostDetail))
	mux.HandleFunc("PUT /api/v1/hosts/{id}/favorite", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.handleSetHostFavorite(w, r, true) }))
	mux.HandleFunc("DELETE /api/v1/hosts/{id}/favorite", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.handleSetHostFavorite(w, r, false) }))
	mux.HandleFunc("PATCH /api/v1/hosts/{id}", s.requireAuth(s.requireStepUp(s.handleHostUpdateSettings)))
	mux.HandleFunc("POST /api/v1/hosts/pairing-codes", s.requireAuth(s.requireStepUp(s.handlePairingCode)))
	mux.HandleFunc("DELETE /api/v1/hosts/{id}", s.requireAuth(s.requireStepUp(s.handleRevokeHost)))
	mux.HandleFunc("POST /api/v1/hosts/{id}/confirm", s.requireAuth(s.handleConfirmHost))
	mux.HandleFunc("GET /api/v1/hosts/{id}/update", s.requireAuth(s.handleHostUpdate))
	mux.HandleFunc("POST /api/v1/hosts/{id}/update/config", s.requireAuth(s.requireStepUp(s.handleHostUpdateConfig)))
	mux.HandleFunc("POST /api/v1/hosts/{id}/update/install", s.requireAuth(s.requireStepUp(s.handleHostUpdateInstall)))
	mux.HandleFunc("GET /api/v1/hosts/{id}/diagnostics", s.requireAuth(s.handleHostDiagnostics))
	mux.HandleFunc("POST /api/v1/hosts/{id}/runs", s.requireAuth(s.handleNewRun))

	mux.HandleFunc("GET /api/v1/projects", s.requireAuth(s.handleProjects))
	mux.HandleFunc("GET /api/v1/projects/activity", s.requireAuth(s.handleProjectActivity))
	mux.HandleFunc("GET /api/v1/favorites", s.requireAuth(s.handleFavorites))
	mux.HandleFunc("GET /api/v1/notifications", s.requireAuth(s.handleNotifications))
	mux.HandleFunc("POST /api/v1/notifications/read", s.requireAuth(s.handleNotificationsRead))
	mux.HandleFunc("GET /api/v1/sessions", s.requireAuth(s.handleSessions))
	mux.HandleFunc("GET /api/v1/sessions/tags", s.requireAuth(s.handleSessionTags))
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.requireAuth(s.handleSession))
	mux.HandleFunc("GET /api/v1/sessions/{id}/related", s.requireAuth(s.handleSessionRelated))
	mux.HandleFunc("GET /api/v1/sessions/{id}/usage", s.requireAuth(s.handleSessionUsage))
	mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.requireAuth(s.handleSessionMetadata))
	mux.HandleFunc("POST /api/v1/sessions/{id}/tags", s.requireAuth(s.handleAddSessionTag))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/tags/{tag}", s.requireAuth(s.handleDeleteSessionTag))
	mux.HandleFunc("GET /api/v1/sessions/{id}/transcript", s.requireAuth(s.handleTranscript))
	mux.HandleFunc("GET /api/v1/sessions/{id}/tool", s.requireAuth(s.handleSessionToolOutput))
	mux.HandleFunc("GET /api/v1/sessions/{id}/export", s.requireAuth(s.handleExport))
	mux.HandleFunc("GET /api/v1/sessions/{id}/git", s.requireAuth(s.handleSessionGit))
	mux.HandleFunc("POST /api/v1/sessions/{id}/runs", s.requireAuth(s.handleCreateRun))
	mux.HandleFunc("PUT /api/v1/sessions/{id}/favorite", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.handleSetFavorite(w, r, true) }))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/favorite", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.handleSetFavorite(w, r, false) }))
	mux.HandleFunc("GET /api/v1/search", s.requireAuth(s.handleSearch))
	mux.HandleFunc("GET /api/v1/audit", s.requireAuth(s.handleAudit))
	mux.HandleFunc("GET /api/v1/admin/diagnostics", s.requireAuth(s.handleAdminDiagnostics))
	mux.HandleFunc("GET /api/v1/admin/diagnostics/export", s.requireAuth(s.handleDiagnosticsExport))

	mux.HandleFunc("GET /api/v1/runs", s.requireAuth(s.handleActiveRuns))
	mux.HandleFunc("GET /api/v1/runs/{id}", s.requireAuth(s.handleRun))
	mux.HandleFunc("GET /api/v1/runs/{id}/options", s.requireAuth(s.handleRunOptions))
	mux.HandleFunc("POST /api/v1/runs/{id}/stop", s.requireAuth(s.handleStopRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/lease", s.requireAuth(s.handleLease))
	mux.HandleFunc("GET /api/v1/runs/{id}/queue", s.requireAuth(s.handleGetPromptQueue))
	mux.HandleFunc("POST /api/v1/runs/{id}/queue", s.requireAuth(s.handleAddPromptQueue))
	mux.HandleFunc("PATCH /api/v1/runs/{id}/queue/{itemID}", s.requireAuth(s.handleEditPromptQueue))
	mux.HandleFunc("DELETE /api/v1/runs/{id}/queue/{itemID}", s.requireAuth(s.handleDeletePromptQueue))
	mux.HandleFunc("PUT /api/v1/runs/{id}/queue/order", s.requireAuth(s.handleReorderPromptQueue))
	mux.HandleFunc("POST /api/v1/runs/{id}/queue/pause", s.requireAuth(s.handlePausePromptQueue))
	mux.HandleFunc("GET /api/v1/usage", s.requireAuth(s.handleUsage))
	mux.HandleFunc("GET /api/v1/me/api-tokens", s.requireAuth(s.handleListAPITokens))
	mux.HandleFunc("POST /api/v1/me/api-tokens", s.requireAuth(s.requireStepUp(s.handleCreateAPIToken)))
	mux.HandleFunc("DELETE /api/v1/me/api-tokens/{id}", s.requireAuth(s.requireStepUp(s.handleRevokeAPIToken)))
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("POST /api/v1/fanouts", s.requireAuth(s.handleCreateFanout))
	mux.HandleFunc("GET /api/v1/fanouts", s.requireAuth(s.handleListFanouts))
	mux.HandleFunc("GET /api/v1/fanouts/{id}", s.requireAuth(s.handleGetFanout))
	mux.HandleFunc("GET /api/v1/tasks", s.requireAuth(s.handleTasks))
	mux.HandleFunc("POST /api/v1/tasks", s.requireAuth(s.handleCreateTask))
	mux.HandleFunc("GET /api/v1/tasks/{id}", s.requireAuth(s.handleTask))
	mux.HandleFunc("PATCH /api/v1/tasks/{id}", s.requireAuth(s.handleUpdateTask))
	mux.HandleFunc("DELETE /api/v1/tasks/{id}", s.requireAuth(s.handleDeleteTask))
	mux.HandleFunc("POST /api/v1/tasks/{id}/dependencies", s.requireAuth(s.handleTaskDependency))
	mux.HandleFunc("DELETE /api/v1/tasks/{id}/dependencies/{dep}", s.requireAuth(s.handleDeleteTaskDependency))
	mux.HandleFunc("POST /api/v1/tasks/{id}/delegate", s.requireAuth(s.handleDelegateTask))
	mux.HandleFunc("GET /api/v1/templates", s.requireAuth(s.handleListTemplates))
	mux.HandleFunc("POST /api/v1/templates", s.requireAuth(s.handleCreateTemplate))
	mux.HandleFunc("PUT /api/v1/templates/{id}", s.requireAuth(s.handleUpdateTemplate))
	mux.HandleFunc("DELETE /api/v1/templates/{id}", s.requireAuth(s.handleDeleteTemplate))
	mux.HandleFunc("GET /api/v1/me/notification-channels", s.requireAuth(s.handleListNotificationChannels))
	mux.HandleFunc("POST /api/v1/me/notification-channels", s.requireAuth(s.handleCreateNotificationChannel))
	mux.HandleFunc("PUT /api/v1/me/notification-channels/{id}", s.requireAuth(s.handleUpdateNotificationChannel))
	mux.HandleFunc("DELETE /api/v1/me/notification-channels/{id}", s.requireAuth(s.handleDeleteNotificationChannel))
	mux.HandleFunc("POST /api/v1/me/notification-channels/{id}/test", s.requireAuth(s.handleTestNotificationChannel))

	mux.HandleFunc("GET /api/v1/ws", s.requireAuth(s.handleClientWS))
	mux.HandleFunc("GET /v1/host/connect", s.handleHostWS)

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	if s.assets != nil {
		mux.Handle("/", s.assets)
	}
	return s.observeHTTP(s.securityHeaders(bodyLimit(s.csrfGuard(mux))))
}

// ---- host connections ----

type hostConn struct {
	id     string
	ws     *websocket.Conn
	send   chan protocol.Envelope
	done   chan struct{}
	once   sync.Once
	signer *HubSigner
	// sessionNonce is the per-connection value the host sent in its auth
	// message. Every signed command echoes it so a captured envelope cannot be
	// replayed to another host or after a daemon restart.
	sessionNonce string
}

func writeWS(ctx context.Context, ws *websocket.Conn, v protocol.Envelope) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, data)
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func major(v string) string {
	for i, c := range v {
		if c == '.' {
			return v[:i]
		}
	}
	return v
}

func base64Decode(v string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(v)
}

func verifyEd25519(pub, message, sig []byte) bool {
	return ed25519Verify(pub, message, sig)
}
