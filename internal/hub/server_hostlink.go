package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
	"github.com/coder/websocket"
)

func (h *hostConn) close() {
	h.once.Do(func() { close(h.done) })
	h.ws.Close(websocket.StatusNormalClosure, "closing")
}

func (h *hostConn) runWriter(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.done:
			return
		case msg := <-h.send:
			// Bind every signed command to this host and this connection when
			// the host supports it (see the auth handshake).
			if h.sessionNonce != "" {
				msg.HostID = h.id
				msg.SessionNonce = h.sessionNonce
			}
			if err := h.signer.Sign(&msg); err != nil {
				continue
			}
			data, err := json.Marshal(msg)
			if err != nil {
				continue
			}
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = h.ws.Write(wctx, websocket.MessageText, data)
			cancel()
			if err != nil {
				h.close()
				return
			}
		}
	}
}

func (s *Server) handleHostWS(w http.ResponseWriter, r *http.Request) {
	hostID := r.URL.Query().Get("host_id")
	if hostID == "" {
		writeError(w, http.StatusBadRequest, "host_id required")
		return
	}
	pub, err := s.store.HostPublicKey(hostID)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unknown or revoked host")
		return
	}
	hostMeta, err := s.store.HostByID(hostID)
	if err != nil || hostMeta.DisabledAt != nil {
		writeError(w, http.StatusForbidden, "host is disabled")
		return
	}
	if _, confirmed, _, err := s.store.HostConfirmation(hostID); err == nil && !confirmed {
		writeError(w, http.StatusForbidden, "host awaiting local SAS confirmation")
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "closed")
	ws.SetReadLimit(hostReadLimit)

	nonce := base64.RawURLEncoding.EncodeToString([]byte(randomToken(24)))
	if err := writeWS(r.Context(), ws, protocol.Envelope{Type: "hello", Protocol: protocol.Version, Nonce: nonce}); err != nil {
		return
	}
	authCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	_, data, err := ws.Read(authCtx)
	if err != nil {
		return
	}
	var auth protocol.Envelope
	if err := json.Unmarshal(data, &auth); err != nil || auth.Type != "auth" {
		return
	}
	sig, err := base64.StdEncoding.DecodeString(auth.Signature)
	if err != nil || !verifyEd25519(pub, []byte(nonce), sig) {
		_ = writeWS(r.Context(), ws, protocol.Envelope{Type: "auth.error", Error: "invalid signature"})
		return
	}
	if major(auth.Protocol) != major(protocol.Version) {
		_ = writeWS(r.Context(), ws, protocol.Envelope{Type: "auth.error", Error: "protocol version mismatch", Reason: "upgrade the host daemon"})
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Binding fields are only sent to a host that announced a connection
	// nonce. An older host reconstructs the signed payload without these
	// fields and would reject every command if the hub added them.
	boundNonce := ""
	if auth.SessionNonce != "" {
		boundNonce = auth.SessionNonce
	}
	hc := &hostConn{id: hostID, ws: ws, send: make(chan protocol.Envelope, hostSendQueue), done: make(chan struct{}), signer: s.signer, sessionNonce: boundNonce}
	s.registerHost(hc)
	defer s.unregisterHost(hostID, hc)
	// The revoked/disabled check at the top ran before the up-to-15-second
	// handshake. Register first and verify again: a revocation in between
	// either finds this connection (and drops it) or is visible here, and a
	// rejection cannot close a newer connection because unregisterHost only
	// acts on the connection it owns.
	if current, err := s.store.HostByID(hostID); err != nil || current.RevokedAt != nil || current.DisabledAt != nil {
		_ = writeWS(ctx, ws, protocol.Envelope{Type: "auth.error", Error: "host is revoked or disabled"})
		return
	}
	go hc.runWriter(ctx)

	// The hub-side name stays authoritative for administrator renames. The
	// daemon reports its OS hostname on every connection; apply it only when it
	// changed from the last reported value, so a rename is not reverted.
	if _, err := s.store.SyncReportedHostName(hostID, auth.HostName); err != nil {
		s.log.Warn("cannot sync host name", "host_id", hostID, "error", err)
	}
	// The platform is reported on every connection. Persist it so a host that
	// was paired from a different machine or upgraded to another OS does not
	// keep stale inventory metadata.
	if auth.OS != "" || auth.Arch != "" || auth.Version != "" {
		_, _ = s.store.db.Exec(`UPDATE hosts SET os=COALESCE(NULLIF(?, ''), os), arch=COALESCE(NULLIF(?, ''), arch), version=COALESCE(NULLIF(?, ''), version) WHERE id=?`,
			auth.OS, auth.Arch, auth.Version, hostID)
	}
	features := []string{"session-delta-v1", "link-binding-v1"}
	if s.signer != nil {
		features = append(features, "hub-signing-v1")
	}
	authOK := protocol.Envelope{Type: "auth.ok", Protocol: protocol.Version, Features: features}
	if boundNonce != "" {
		authOK.HostID = hostID
		authOK.SessionNonce = boundNonce
	}
	if err := s.signer.Sign(&authOK); err != nil {
		s.log.Warn("cannot sign auth.ok", "host_id", hostID, "error", err)
	}
	_ = writeWS(ctx, ws, authOK)
	s.store.UpdateHostSeen(hostID)
	s.broadcastHostUpdate(hostID)
	s.log.Info("host connected", "request_id", requestIDFrom(ctx), "host_id", hostID, "version", auth.Version, "os", auth.OS, "arch", auth.Arch)
	s.audit(auth.HostName, "host.connected", map[string]string{"host_id": hostID, "version": auth.Version})

	// Ping the daemon so dead NAT mappings are noticed even when idle.
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-hc.done:
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Ping(pctx)
				pcancel()
				if err != nil {
					hc.close()
					return
				}
			}
		}
	}()

	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			s.log.Info("host disconnected", "request_id", requestIDFrom(ctx), "host_id", hostID, "error", err)
			return
		}
		var msg protocol.Envelope
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		s.handleHostMessage(ctx, hc, msg)
	}
}

// adoptHostRuns reconciles runs after a hub restart or host reconnect. The
// host is authoritative: runs it reports stay active, runs it no longer knows
// about are marked failed instead of hanging forever in the UI.
func (s *Server) adoptHostRuns(hostID string, reported []protocol.RunInfo) {
	seen := map[string]bool{}
	for _, info := range reported {
		seen[info.RunID] = true
		run, _, err := s.store.RunByID(info.RunID)
		if err != nil || run.HostID != hostID {
			continue
		}
		state := info.State
		if state == "" {
			state = protocol.StateRunning
		}
		// The host owns the process, so an adopted run becomes active again
		// even if the hub closed it after a restart or an earlier disconnect.
		s.store.AdoptRunState(info.RunID, state)
		s.setRunState(info.RunID, state)
		s.broadcast(protocol.ServerEnvelope{Type: "run.state", RunID: info.RunID, State: state, Epoch: s.epoch})
	}
	active, _ := s.store.ActiveRuns(hostID)
	for _, run := range active {
		if !seen[run.ID] {
			s.setRunState(run.ID, protocol.StateFailed)
			s.broadcast(protocol.ServerEnvelope{Type: "run.error", RunID: run.ID, Error: "host no longer reports the run"})
		}
	}
}

// hostOwnsRun prevents a paired host from injecting output, events or state
// for a run that belongs to a different machine.
func (s *Server) hostOwnsRun(hostID, runID string) bool {
	if runID == "" {
		return false
	}
	s.mu.RLock()
	cached, ok := s.runHosts[runID]
	s.mu.RUnlock()
	if ok {
		return cached == hostID
	}
	run, _, err := s.store.RunByID(runID)
	if err != nil || run.HostID != hostID {
		return false
	}
	s.mu.Lock()
	s.runHosts[runID] = hostID
	s.mu.Unlock()
	return true
}

func (s *Server) handleHostMessage(ctx context.Context, hc *hostConn, msg protocol.Envelope) {
	if msg.Type == "run.started" || msg.Type == "run.output" || msg.Type == "run.event" ||
		msg.Type == "run.exit" || msg.Type == "run.error" || msg.Type == "run.usage" {
		if !s.hostOwnsRun(hc.id, msg.RunID) {
			s.log.Warn("host attempted to update a run it does not own",
				"host_id", hc.id, "run_id", msg.RunID, "type", msg.Type)
			return
		}
	}
	switch msg.Type {
	case "inventory":
		if err := s.store.SetHostInventory(hc.id, msg.Version, msg.Agents, msg.Policy); err != nil {
			s.log.Error("inventory update failed", "host_id", hc.id, "error", err)
		}
		if msg.Index != nil {
			s.setHostIndex(hc.id, msg.Index)
		}
		s.store.UpdateHostSeen(hc.id)
		s.broadcastHostUpdate(hc.id)
	case "sessions":
		var upserted, deleted int
		var err error
		if msg.Full {
			upserted, deleted, err = s.store.ReplaceHostSessions(hc.id, msg.Sessions)
		} else {
			upserted, deleted, err = s.store.ApplyHostSessionDelta(hc.id, msg.Sessions, msg.Removed)
		}
		if err != nil {
			s.log.Error("session snapshot failed", "host_id", hc.id, "error", err)
			return
		}
		if upserted+deleted > 0 {
			s.log.Info("session changes applied", "host_id", hc.id, "upserted", upserted, "deleted", deleted, "full", msg.Full)
			s.broadcast(protocol.ServerEnvelope{Type: "sessions.changed", Message: hc.id})
		}
	case "update.status":
		if msg.Update != nil {
			status := *msg.Update
			if status.CheckedAt.IsZero() {
				status.CheckedAt = time.Now().UTC()
			}
			s.updateMu.Lock()
			s.hostUpdates[hc.id] = status
			notify := status.Available && s.lastUpdateNotified[hc.id] != status.Latest
			if notify {
				s.lastUpdateNotified[hc.id] = status.Latest
			}
			alertKey := status.State + "|" + status.Latest + "|" + status.Message
			phaseChanged := false
			switch status.State {
			case protocol.UpdateStateSuccess, protocol.UpdateStateFailed,
				protocol.UpdateStateRolledBack, protocol.UpdateStateBlocked:
				if s.lastUpdatePhase[hc.id] != alertKey {
					s.lastUpdatePhase[hc.id] = alertKey
					phaseChanged = true
				}
			}
			s.updateMu.Unlock()
			s.broadcastHostUpdate(hc.id)
			host, _ := s.store.HostByID(hc.id)
			if notify && host.OwnerID != "" {
				_ = s.store.AddNotification(host.OwnerID, "update",
					"Update available on "+host.Name,
					"nexusd "+status.Latest+" is available (installed "+status.Current+")",
					"", "#/hosts/"+hc.id)
			}
			if phaseChanged && host.OwnerID != "" {
				switch status.State {
				case protocol.UpdateStateSuccess:
					_ = s.store.AddNotification(host.OwnerID, "update",
						"Update installed on "+host.Name,
						"nexusd "+status.Current+" is running.",
						"", "#/hosts/"+hc.id)
				case protocol.UpdateStateFailed, protocol.UpdateStateRolledBack, protocol.UpdateStateBlocked:
					detail := status.Message
					if detail == "" {
						detail = status.Error
					}
					_ = s.store.AddNotification(host.OwnerID, "update",
						"Update problem on "+host.Name,
						detail, "", "#/hosts/"+hc.id)
				}
			}
		}
	case "active_runs":
		s.adoptHostRuns(hc.id, msg.Runs)
	case "result":
		s.mu.RLock()
		p := s.pending[msg.RequestID]
		s.mu.RUnlock()
		if p != nil && p.hostID == hc.id {
			if p.requestID != "" {
				s.log.Debug("host result", "request_id", p.requestID, "host_request_id", msg.RequestID, "host_id", hc.id, "method", p.method, "ok", msg.OK)
			}
			select {
			case p.ch <- msg:
			default:
			}
		}
	case "run.started":
		if msg.NativeID != "" {
			s.adoptNativeSession(msg.RunID, msg.NativeID, msg.Agent, msg.Cwd, msg.Action, msg.ForkedFrom)
		}
		// A stop that arrived before the host registered the process is
		// applied immediately after run.started. Keep "stopping" sticky so the
		// exit of the process it kills is not classified as a crash. A run
		// that already ended (start timeout, stop, host loss) must not be
		// resurrected in memory while its row stays closed; a reconnect
		// re-adopts live runs through active_runs instead.
		if run, _, err := s.store.RunByID(msg.RunID); err == nil && (run.State == protocol.StateStopping || terminalRunState(run.State)) {
			break
		}
		s.setRunState(msg.RunID, protocol.StateRunning)
		s.broadcast(protocol.ServerEnvelope{Type: "run.state", RunID: msg.RunID, State: protocol.StateRunning, Epoch: s.epoch})
	case "run.output":
		s.appendRunOutput(msg.RunID, msg.Seq, msg.Data)
	case "run.event":
		if msg.Event != nil {
			s.appendRunEvent(msg.RunID, *msg.Event)
			if msg.Event.Type == "approval.requested" {
				go s.notifyRun(msg.RunID, "approval", "Approval needed", "An agent is waiting for your approval.")
			}
		}
	case "run.usage":
		if msg.Usage != nil {
			if err := s.store.UpsertRunUsage(msg.RunID, *msg.Usage); err != nil {
				s.log.Debug("cannot store run usage", "run_id", msg.RunID, "error", err)
				break
			}
			usage := *msg.Usage
			s.broadcast(protocol.ServerEnvelope{Type: "run.usage", RunID: msg.RunID, Usage: &usage})
		}
	case "run.exit":
		// A run the user asked to stop ends in StateExited, as documented in
		// the run state machine (stopping -> exited). The host reports the
		// exit code of the process it just killed, which is normally non-zero;
		// classifying that as a crash painted a deliberate stop as a failure
		// and sent a failure notification.
		stopping := false
		if run, _, err := s.store.RunByID(msg.RunID); err == nil && run.State == protocol.StateStopping {
			stopping = true
		}
		state := protocol.StateExited
		if msg.Code != 0 && !stopping {
			state = protocol.StateFailed
			s.store.SetRunError(msg.RunID, ClassifyRunError(msg.Reason), msg.Reason)
		}
		if stopping {
			// A task delegated to this run did not finish. Cancel it before the
			// terminal state is recorded: setRunState maps an exit to
			// "completed", which would otherwise unblock its dependents.
			s.store.CancelTaskForRun(msg.RunID, "run was stopped before it finished")
		}
		s.setRunState(msg.RunID, state)
		s.broadcast(protocol.ServerEnvelope{Type: "run.exit", RunID: msg.RunID, State: state, Message: msg.Reason})
		// A state-only message keeps the control room of every host viewer in
		// sync without forwarding the agent's exit reason to them.
		s.broadcast(protocol.ServerEnvelope{Type: "run.state", RunID: msg.RunID, State: state})
		s.log.Info("run exited", "run_id", msg.RunID, "code", msg.Code, "reason", msg.Reason)
		if state == protocol.StateFailed {
			go s.notifyRun(msg.RunID, "failed", "Agent run failed", "A run exited with an error. Open AgentNexus for details.")
		} else {
			go s.notifyRun(msg.RunID, "completed", "Agent run finished", "A run finished. Open AgentNexus for details.")
		}
	case "run.error":
		s.metrics.protocolError()
		s.store.SetRunError(msg.RunID, ClassifyRunError(msg.Error), msg.Error)
		s.setRunState(msg.RunID, protocol.StateFailed)
		s.broadcast(protocol.ServerEnvelope{Type: "run.error", RunID: msg.RunID, Error: msg.Error})
		s.broadcast(protocol.ServerEnvelope{Type: "run.state", RunID: msg.RunID, State: protocol.StateFailed})
		s.audit("host:"+hc.id, "run.failed", map[string]string{"run_id": msg.RunID, "error": msg.Error})
		go s.notifyRun(msg.RunID, "failed", "Agent error", "A run failed. Open AgentNexus for details.")
	case "pong", "pong ":
	default:
		s.log.Debug("unknown host message", "type", msg.Type, "host_id", hc.id)
	}
}

// validForkNativeID bounds a host-reported native session id. It accepts the
// printable subset that Codex and ACP session ids use.
func validForkNativeID(id string) bool {
	if id == "" || len(id) > 200 {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// adoptNativeSession links a new or forked structured run to the native
// session the host created. The source session row is never modified.
func (s *Server) adoptNativeSession(runID, nativeID, reportedAgent, reportedCwd, action, forkedFrom string) {
	if !validForkNativeID(nativeID) {
		s.log.Warn("host reported an invalid forked session id", "run_id", runID)
		return
	}
	run, _, err := s.store.RunByID(runID)
	if err != nil || run.HostID == "" {
		return
	}
	agent, cwd := run.Agent, run.Cwd
	if agent == "" {
		agent = strings.TrimSpace(reportedAgent)
	}
	if cwd == "" {
		cwd = strings.TrimSpace(reportedCwd)
	}
	if agent == "" {
		return
	}
	title := "New session"
	if action == protocol.ActionFork {
		title = "Fork"
		if run.SessionTitle != "" {
			title = "Fork of " + run.SessionTitle
		}
	} else if run.SessionTitle != "" && action == "" {
		// Older daemons did not report the action; preserve the historical
		// label instead of guessing.
		title = "Fork of " + run.SessionTitle
	}
	sessionID, err := s.store.EnsureForkedSession(run.HostID, agent, nativeID, title, cwd, forkedFrom)
	if err != nil {
		s.log.Warn("cannot record forked session", "run_id", runID, "error", err)
		return
	}
	if err := s.store.RebindRunSession(runID, sessionID); err != nil {
		s.log.Warn("cannot bind run to forked session", "run_id", runID, "error", err)
		return
	}
	s.store.AttachTaskSession(runID, sessionID)
	s.broadcast(protocol.ServerEnvelope{Type: "sessions.changed", Message: run.HostID})
	s.log.Info("run adopted its forked session", "run_id", runID, "session_id", sessionID, "host_id", run.HostID)
}

func (s *Server) registerHost(hc *hostConn) {
	s.mu.Lock()
	old := s.hosts[hc.id]
	s.hosts[hc.id] = hc
	s.mu.Unlock()
	if old != nil {
		s.metrics.hostReconnected()
		old.close()
	}
}

func (s *Server) unregisterHost(id string, hc *hostConn) {
	s.mu.Lock()
	wasCurrent := s.hosts[id] == hc
	if wasCurrent {
		delete(s.hosts, id)
	}
	s.mu.Unlock()
	hc.close()
	if !wasCurrent {
		// A newer connection for the same host already owns the link and its
		// active runs; do not fail them from the stale connection's defer.
		return
	}
	if runs, err := s.store.ActiveRuns(id); err == nil {
		for _, r := range runs {
			s.setRunState(r.ID, protocol.StateFailed)
			s.store.SetRunError(r.ID, ErrCodeNetwork, "host disconnected")
			s.broadcast(protocol.ServerEnvelope{Type: "run.error", RunID: r.ID, Error: "host disconnected"})
			go s.notifyRun(r.ID, "disconnected", "Agent disconnected", "The host disconnected while the run was active.")
		}
	}
	s.broadcastHostUpdate(id)
}

func (s *Server) hostOnline(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.hosts[id]
	return ok
}

// Sentinel errors for host-link failures the browser can act on. They are
// mapped onto 503 instead of a generic 502 so the client can tell "host is
// gone" from "host answered something wrong".
var (
	errHostOffline = errors.New("host is offline")
	errHostBusy    = errors.New("host send queue is full")
)

// writeHostError answers a failed host round-trip with a status the client can
// act on: a timeout is a 504 with reason=host_timeout, a link that cannot take
// the request is a 503, and everything else stays a 502. Each case is logged
// with the host and method, so a slow host no longer looks like a broken hub
// and leaves no trace to search for.
func (s *Server) writeHostError(w http.ResponseWriter, hostID, method string, timeout time.Duration, err error) {
	status, reason := http.StatusBadGateway, "host_error"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		status, reason = http.StatusGatewayTimeout, "host_timeout"
	case errors.Is(err, errHostOffline):
		status, reason = http.StatusServiceUnavailable, "host_offline"
	case errors.Is(err, errHostBusy):
		status, reason = http.StatusServiceUnavailable, "host_busy"
	}
	s.log.Warn("host request failed", "host_id", hostID, "method", method,
		"reason", reason, "timeout_ms", timeout.Milliseconds(), "error", err)
	msg := err.Error()
	if reason == "host_timeout" {
		// The browser shows this string; a Go context error means nothing there.
		msg = "the host did not answer in time"
	}
	writeJSON(w, status, map[string]string{"error": msg, "reason": reason})
}

func (s *Server) sendHost(hostID string, msg protocol.Envelope) error {
	s.mu.RLock()
	hc := s.hosts[hostID]
	s.mu.RUnlock()
	if hc == nil {
		return errHostOffline
	}
	select {
	case hc.send <- msg:
		return nil
	case <-time.After(5 * time.Second):
		return errHostBusy
	}
}

func (s *Server) dropHost(id, reason string) {
	s.mu.RLock()
	hc := s.hosts[id]
	s.mu.RUnlock()
	if hc != nil {
		hc.close()
	}
}

func (s *Server) broadcastHostUpdate(id string) {
	host, err := s.store.HostByID(id)
	if err != nil {
		return
	}
	hv := host.HostView
	if host.DisabledAt != nil {
		hv.Status = "disabled"
	} else if s.hostOnline(id) {
		hv.Status = "online"
	}
	s.updateMu.Lock()
	if status, ok := s.hostUpdates[id]; ok {
		copyStatus := status
		hv.Update = &copyStatus
	}
	s.updateMu.Unlock()
	hv.Index = s.hostIndexStatus(id)
	s.broadcastHostView(id, protocol.ServerEnvelope{Type: "host.updated", Host: &hv})
}

// broadcastHostView delivers host metadata only to clients that may see the
// host. The projection contains agent inventory, policy roots and update
// state, so a plain broadcast would leak it to users without a grant. The
// visibility set is resolved once per broadcast instead of once per client.
func (s *Server) broadcastHostView(hostID string, msg protocol.ServerEnvelope) {
	host, err := s.store.HostByID(hostID)
	if err != nil {
		return
	}
	grants, _ := s.store.ListHostGrants(hostID)
	granted := make(map[string]bool, len(grants))
	for _, grant := range grants {
		granted[grant.UserID] = true
	}
	s.mu.RLock()
	clients := make([]*clientConn, 0, len(s.clients))
	for c := range s.clients {
		clients = append(clients, c)
	}
	s.mu.RUnlock()
	for _, c := range clients {
		if isAdminRole(c.user.Role) || host.OwnerID == c.user.ID || granted[c.user.ID] {
			c.push(msg)
		}
	}
}

// hostRequest sends one request to a host and waits for the matching result.
func (s *Server) hostRequest(ctx context.Context, hostID, method string, params []byte) ([]byte, error) {
	if !s.hostOnline(hostID) {
		return nil, errHostOffline
	}
	id := newID()
	requestID := requestIDFrom(ctx)
	p := &pendingRequest{hostID: hostID, requestID: requestID, method: method, ch: make(chan protocol.Envelope, 1)}
	s.mu.Lock()
	s.pending[id] = p
	s.mu.Unlock()
	if requestID != "" {
		s.log.Debug("host request", "request_id", requestID, "host_request_id", id, "host_id", hostID, "method", method)
	}
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	if err := s.sendHost(hostID, protocol.Envelope{Type: "request", RequestID: id, TraceID: requestID, Method: method, Params: params}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		s.log.Debug("host request ended without a result", "request_id", requestID, "host_request_id", id, "host_id", hostID, "method", method, "error", ctx.Err())
		return nil, ctx.Err()
	case res := <-p.ch:
		if !res.OK {
			return nil, errors.New(res.Error)
		}
		return res.Result, nil
	}
}

// ---- browser clients ----

type clientConn struct {
	server *Server
	ws     *websocket.Conn
	user   User
	device Device
	token  string
	send   chan protocol.ServerEnvelope
	done   chan struct{}
	once   sync.Once

	mu   sync.Mutex
	subs map[string]bool

	limiter *rateLimiter
}

func (s *Server) setHostIndex(hostID string, status *protocol.IndexStatus) {
	if status == nil {
		return
	}
	s.indexMu.Lock()
	s.hostIndex[hostID] = *status
	s.indexMu.Unlock()
}

func (s *Server) hostIndexStatus(hostID string) *protocol.IndexStatus {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	status, ok := s.hostIndex[hostID]
	if !ok {
		return nil
	}
	return &status
}
