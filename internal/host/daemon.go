package host

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
	"github.com/coder/websocket"
)

// Daemon owns the hub link, discovery loop and run manager.
type Daemon struct {
	cfg      Config
	policy   Policy
	log      *slog.Logger
	adapters atomic.Pointer[[]Adapter]
	// adapterGen increments when the adapter set changes.
	adapterGen atomic.Uint64
	// fixedAdapters disables re-detection when an embedder supplied the set.
	fixedAdapters bool

	runMu        sync.Mutex
	runs         map[string]*Run
	structured   map[string]*StructuredRun
	codexRuns    map[string]*CodexRun
	acpRuns      map[string]*ACPRun
	starting     map[string]bool
	startingRuns map[string]bool
	// stopping remembers a run.stop that arrived before the run registered
	// its process, so a stop during the startup window is not lost.
	stopping map[string]time.Time

	sendMu     sync.Mutex
	snapshotMu sync.Mutex
	sessionsMu sync.Mutex
	ws         *websocket.Conn

	lastSnapshot map[string]string
	lastByAgent  map[string][]protocol.Session
	connectedAt  atomic.Int64
	sessionDelta atomic.Bool

	hubNonceMu sync.Mutex
	hubNonces  map[string]time.Time

	statusMu    sync.Mutex
	updateMu    sync.Mutex
	updateRunMu sync.Mutex
	lastUpdate  *protocol.UpdateStatus
	updateWake  chan struct{}
	updating    atomic.Bool

	gitMu       sync.Mutex
	gitBranches map[string]gitRepoCache
	index       *SearchIndex
	indexMu     sync.Mutex

	versionMu sync.Mutex
	versions  map[string]string

	hostname       atomic.Value // string
	hostnameSaveMu sync.Mutex
}

func NewDaemon(cfg Config, logger *slog.Logger) *Daemon {
	d := &Daemon{
		cfg:          cfg,
		policy:       cfg.Policy,
		log:          logger,
		runs:         map[string]*Run{},
		structured:   map[string]*StructuredRun{},
		codexRuns:    map[string]*CodexRun{},
		acpRuns:      map[string]*ACPRun{},
		starting:     map[string]bool{},
		startingRuns: map[string]bool{},
		stopping:     map[string]time.Time{},
		lastByAgent:  map[string][]protocol.Session{},
		lastSnapshot: map[string]string{},
		hubNonces:    map[string]time.Time{},
		gitBranches:  map[string]gitRepoCache{},
		updateWake:   make(chan struct{}, 1),
		versions:     map[string]string{},
	}
	list := DetectAdapters(logger, cfg.AgentPaths)
	d.adapters.Store(&list)
	name := strings.TrimSpace(cfg.HostName)
	if name == "" {
		name = ReadHostname()
	}
	d.hostname.Store(name)
	return d
}

// NewDaemonWithAdapters builds a daemon with an explicit adapter set. It is
// used by tests and by embedding scenarios; production uses DetectAdapters.
func NewDaemonWithAdapters(cfg Config, logger *slog.Logger, adapters []Adapter) *Daemon {
	d := NewDaemon(cfg, logger)
	d.adapters.Store(&adapters)
	d.fixedAdapters = true
	return d
}

func (d *Daemon) Adapters() []Adapter { return d.adapterList() }

func (d *Daemon) adapterList() []Adapter {
	if list := d.adapters.Load(); list != nil {
		return *list
	}
	return nil
}

func (d *Daemon) Run(ctx context.Context) error {
	defer d.stopAllRuns()
	d.startSearchIndex(ctx)
	defer d.stopSearchIndex()
	d.auditVersionOverrides()
	if d.cfg.HubURL == "" {
		return errors.New("not configured")
	}
	cleanupStaleAttachments(24 * time.Hour)
	// A daemon start means any previous in-process installer is gone; a lock
	// left by a killed update must not prevent the verification rollback.
	clearStaleUpdateLock(0)
	d.writeRuntimeStatus()
	d.syncHostname()
	go d.runtimeStatusLoop(ctx)
	go d.updateLoop(ctx)
	go d.hostnameLoop(ctx)
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := d.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.connectedAt.Swap(0) != 0 {
			// A previous connection was established, so this was a normal
			// interruption rather than a failed first dial.
			backoff = time.Second
		}
		d.log.Warn("hub connection ended; reconnecting", "error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(jitter(backoff)):
		}
		backoff *= 2
		if backoff > 60*time.Second {
			backoff = 60 * time.Second
		}
	}
}

// currentHostname returns the name sent in the hub handshake.
func (d *Daemon) currentHostname() string {
	name, _ := d.hostname.Load().(string)
	return name
}

// syncHostname applies an OS hostname change to the handshake name and persists
// it. The hub only follows a changed reported name, so an administrator's
// rename in the hub is not reverted on every reconnect.
func (d *Daemon) syncHostname() bool {
	current := strings.TrimSpace(ReadHostname())
	if current == "" {
		return false
	}
	changed := current != d.currentHostname()
	if changed {
		d.log.Info("hostname changed", "old", d.currentHostname(), "new", current)
		d.hostname.Store(current)
	}
	// Persist even when the handshake name did not change: a save that failed
	// on an earlier tick (config temporarily unreadable) is retried instead of
	// waiting for the next hostname change. Reload from disk instead of
	// copying d.cfg: connect() pins the hub key into d.cfg on another
	// goroutine, and a whole-struct copy would race.
	d.hostnameSaveMu.Lock()
	if cfg, err := LoadConfig(); err == nil && cfg.HostName != current {
		cfg.HostName = current
		if err := SaveConfig(cfg); err != nil {
			d.log.Warn("cannot persist the hostname", "error", err)
		}
	}
	d.hostnameSaveMu.Unlock()
	return changed
}

// hostnameLoop notices a rename while connected. A reconnect makes the next
// auth message carry the new name.
func (d *Daemon) hostnameLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !d.syncHostname() {
				continue
			}
			d.sendMu.Lock()
			ws := d.ws
			d.sendMu.Unlock()
			if ws != nil {
				_ = ws.Close(websocket.StatusGoingAway, "hostname changed")
			}
		}
	}
}

// stopAllRuns terminates every live run and its process tree. It runs when
// the daemon stops (SIGTERM, service stop or Windows shutdown).
func (d *Daemon) stopAllRuns() {
	d.runMu.Lock()
	runs := make([]*Run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	structured := make([]*StructuredRun, 0, len(d.structured))
	for _, r := range d.structured {
		structured = append(structured, r)
	}
	codex := make([]*CodexRun, 0, len(d.codexRuns))
	for _, r := range d.codexRuns {
		codex = append(codex, r)
	}
	acp := make([]*ACPRun, 0, len(d.acpRuns))
	for _, r := range d.acpRuns {
		acp = append(acp, r)
	}
	d.runMu.Unlock()

	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Add(1)
		go func(r *Run) { defer wg.Done(); r.Stop() }(r)
	}
	for _, r := range structured {
		wg.Add(1)
		go func(r *StructuredRun) { defer wg.Done(); r.Stop() }(r)
	}
	for _, r := range codex {
		wg.Add(1)
		go func(r *CodexRun) { defer wg.Done(); r.Stop() }(r)
	}
	for _, r := range acp {
		wg.Add(1)
		go func(r *ACPRun) { defer wg.Done(); r.Stop() }(r)
	}
	wg.Wait()
}

func jitter(d time.Duration) time.Duration {
	// Full jitter without a random package dependency.
	n := time.Now().UnixNano() % int64(d+1)
	if n < 0 {
		n = -n
	}
	return time.Duration(n)
}

func (d *Daemon) connect(ctx context.Context) error {
	if d.cfg.HubPublicKey == "" {
		key, err := FetchHubPublicKey(ctx, d.cfg.HubURL)
		if err != nil || key == "" {
			if d.cfg.HubSigningRequired {
				return fmt.Errorf("hub signing is required but no key could be pinned: %w", err)
			}
			d.log.Warn("hub command signing is not pinned; continuing unsigned", "error", err)
		} else {
			d.cfg.HubPublicKey = key
			d.cfg.HubSigningRequired = true
			// Serialize with syncHostname, which reloads and rewrites the same
			// file: an unserialized save could erase the pin (or the hostname).
			d.hostnameSaveMu.Lock()
			saved, loadErr := LoadConfig()
			if loadErr == nil {
				saved.HubPublicKey = key
				saved.HubSigningRequired = true
				loadErr = SaveConfig(saved)
			}
			d.hostnameSaveMu.Unlock()
			if loadErr != nil {
				d.log.Warn("cannot save pinned hub key", "error", loadErr)
			} else {
				d.log.Info("pinned hub command-signing key")
			}
		}
	}
	u := strings.TrimSuffix(d.cfg.HubURL, "/")
	u = strings.Replace(u, "https://", "wss://", 1)
	u = strings.Replace(u, "http://", "ws://", 1)
	u += "/v1/host/connect?host_id=" + d.cfg.HostID

	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dialCtx, u, &websocket.DialOptions{
		HTTPHeader: map[string][]string{"X-Nexus-Request": {"1"}},
	})
	if err != nil {
		return fmt.Errorf("dial hub: %w", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "closing")
	ws.SetReadLimit(32 << 20)
	d.sendMu.Lock()
	d.ws = ws
	d.sendMu.Unlock()
	defer func() {
		d.sendMu.Lock()
		if d.ws == ws {
			d.ws = nil
		}
		d.sendMu.Unlock()
	}()

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	ctx = connCtx
	helloCtx, hcancel := context.WithTimeout(ctx, 15*time.Second)
	defer hcancel()
	_, data, err := ws.Read(helloCtx)
	if err != nil {
		return err
	}
	var hello protocol.Envelope
	if err := json.Unmarshal(data, &hello); err != nil || hello.Type != "hello" {
		return errors.New("hub did not send a protocol hello")
	}
	key, err := d.cfg.SigningKey()
	if err != nil {
		return err
	}
	// Fresh per connection: the hub echoes it in every signed command, so a
	// captured envelope cannot be replayed after this link is gone.
	linkNonce := randomRunKey()
	sig := base64.StdEncoding.EncodeToString(sign(key, []byte(hello.Nonce)))
	if err := d.send(protocol.Envelope{
		Type: "auth", Protocol: protocol.Version, Signature: sig, SessionNonce: linkNonce,
		HostName: d.currentHostname(), OS: platformOS(), Arch: platformArch(), Version: Version,
	}); err != nil {
		return err
	}
	_, data, err = ws.Read(helloCtx)
	if err != nil {
		return err
	}
	var auth protocol.Envelope
	if err := json.Unmarshal(data, &auth); err != nil || auth.Type != "auth.ok" {
		if auth.Error != "" {
			return errors.New(auth.Error)
		}
		return errors.New("host authentication rejected")
	}
	if err := d.verifyHubEnvelope(&auth, linkNonce, false); err != nil {
		return fmt.Errorf("hub auth signature: %w", err)
	}

	d.sessionDelta.Store(false)
	bindingRequired := false
	for _, feature := range auth.Features {
		switch feature {
		case "session-delta-v1":
			d.sessionDelta.Store(true)
		case "link-binding-v1":
			bindingRequired = true
		}
	}
	if bindingRequired && auth.SessionNonce != linkNonce {
		// The hub advertised the binding inside its signed auth.ok, so a
		// missing echo means a relay stripped the nonce from our auth message.
		return errors.New("hub did not confirm the connection binding")
	}
	d.connectedAt.Store(time.Now().UnixNano())
	select {
	case d.updateWake <- struct{}{}:
	default:
	}
	d.log.Info("connected to hub", "hub", d.cfg.HubURL, "host_id", d.cfg.HostID, "session_delta", d.sessionDelta.Load())
	if err := d.sendInventory(); err != nil {
		d.log.Warn("inventory send failed", "error", err)
	}
	if err := d.sendSessions(true); err != nil {
		d.log.Warn("session snapshot failed", "error", err)
	}
	if err := d.sendActiveRuns(); err != nil {
		d.log.Warn("run snapshot failed", "error", err)
	}
	d.replayRunOutput()
	d.sendStoredUpdateStatus()

	// Discovery refresh: rescan on start and every 30 seconds. Change
	// detection is a hash of the normalized snapshot; the hub only receives
	// a full snapshot when something actually changed.
	go d.discoveryLoop(ctx)
	go d.inventoryLoop(ctx)

	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return err
		}
		var msg protocol.Envelope
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if err := d.verifyHubEnvelope(&msg, linkNonce, bindingRequired); err != nil {
			d.log.Warn("rejected hub command", "type", msg.Type, "error", err)
			return fmt.Errorf("hub command rejected: %w", err)
		}
		go d.handleMessage(ctx, msg)
	}
}

func (d *Daemon) send(msg protocol.Envelope) error {
	d.sendMu.Lock()
	defer d.sendMu.Unlock()
	if d.ws == nil {
		return errors.New("not connected")
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return d.ws.Write(ctx, websocket.MessageText, data)
}

func (d *Daemon) sendActiveRuns() error {
	d.runMu.Lock()
	runs := make([]protocol.RunInfo, 0, len(d.runs)+len(d.structured))
	for _, r := range d.runs {
		runs = append(runs, protocol.RunInfo{
			RunID: r.id, Agent: r.agent, Mode: protocol.ModeTerminal, State: protocol.StateRunning,
		})
	}
	for _, r := range d.structured {
		runs = append(runs, protocol.RunInfo{
			RunID: r.id, Agent: r.agent, Mode: protocol.ModeStructured, State: r.currentState(),
		})
	}
	for _, r := range d.codexRuns {
		runs = append(runs, protocol.RunInfo{
			RunID: r.id, Agent: r.agent, Mode: protocol.ModeStructured, State: r.currentState(),
		})
	}
	for _, r := range d.acpRuns {
		runs = append(runs, protocol.RunInfo{
			RunID: r.id, Agent: r.agent, Mode: protocol.ModeStructured, State: r.currentState(),
		})
	}
	d.runMu.Unlock()
	return d.send(protocol.Envelope{Type: "active_runs", Runs: runs})
}

// replayRunOutput resends the bounded terminal buffer after a reconnect. The
// hub discards chunks it already has by sequence number, so this is safe even
// when the disconnect was brief. Output here is best effort and never includes
// structured-event history.
func (d *Daemon) replayRunOutput() {
	d.runMu.Lock()
	runs := make([]*Run, 0, len(d.runs))
	for _, r := range d.runs {
		runs = append(runs, r)
	}
	d.runMu.Unlock()
	for _, r := range runs {
		if r.buffer == nil {
			continue
		}
		for _, chunk := range r.buffer.snapshot() {
			if err := d.send(protocol.Envelope{Type: "run.output", RunID: r.id, Seq: chunk.seq, Data: chunk.data}); err != nil {
				return
			}
		}
	}
}

// startSearchIndex builds the host-local FTS5 cache in the background. Until
// it is ready, search falls back to the adapters.
func (d *Daemon) startSearchIndex(ctx context.Context) {
	if !d.cfg.SearchIndexEnabled() {
		return
	}
	dir, err := ConfigDir()
	if err != nil {
		d.log.Warn("search index disabled: no config directory", "error", err)
		return
	}
	index, err := OpenSearchIndex(filepath.Join(dir, "search-index.db"))
	if err != nil {
		d.log.Warn("search index disabled: cannot open the database", "error", err)
		return
	}
	d.index = index
	go d.refreshSearchIndex(ctx)
}

// refreshSearchIndex serializes index rebuilds. Discovery refreshes the cache
// after session changes; without the lock a startup build and a discovery
// build could interleave fingerprints.
func (d *Daemon) refreshSearchIndex(ctx context.Context) {
	if d.index == nil {
		return
	}
	// A malformed transcript must not take down the daemon. Indexing is a
	// background cache; report the panic and retry on the next refresh.
	defer func() {
		if r := recover(); r != nil {
			d.log.Error("search index refresh panicked", "panic", r)
		}
	}()
	d.indexMu.Lock()
	defer d.indexMu.Unlock()
	if err := d.index.Refresh(ctx, d.adapterList(), d.policy, d.log); err != nil && ctx.Err() == nil {
		d.index.setStatus(0, 0, "error", err.Error())
		d.log.Warn("search index refresh failed", "error", err)
	}
	_ = d.sendInventory()
}

func (d *Daemon) stopSearchIndex() {
	if d.index != nil {
		d.indexMu.Lock()
		defer d.indexMu.Unlock()
		_ = d.index.Close()
	}
}

func (d *Daemon) searchIndexStatus() *protocol.IndexStatus {
	if d.index == nil {
		return &protocol.IndexStatus{State: "disabled"}
	}
	status := d.index.Status()
	if status.State == "" {
		status.State = "building"
	}
	return &status
}

func (d *Daemon) sendInventory() error {
	agents := d.inventoryAgents()
	summary := &protocol.PolicySummary{
		AllowedRoots:             d.policy.AllowedRoots,
		AllowAllRoots:            d.policy.AllowAllRootsEnabled(),
		AllowedAgents:            d.policy.AllowedAgents,
		AllowNew:                 d.policy.AllowNew,
		AllowFork:                d.policy.AllowFork,
		AllowPersistentApprovals: d.policy.AllowPersistentApprovals,
	}
	return d.send(protocol.Envelope{
		Type: "inventory", Version: Version, Agents: agents, Policy: summary, Index: d.searchIndexStatus(),
	})
}

// inventoryAgents reports detected agents plus capabilities that come from a
// configured adapter rather than the agent's own binary. Keeping this separate
// from the hub link makes the capability rules testable.
func (d *Daemon) inventoryAgents() []protocol.AgentInfo {
	agents := make([]protocol.AgentInfo, 0, len(d.adapterList()))
	for _, a := range d.adapterList() {
		info, err := a.Detect(context.Background())
		if err != nil {
			continue
		}
		d.applyVersionPolicy(&info)
		d.rememberAgentVersion(info.Name, info.Version)
		if d.acpCommand(info.Name) != "" && !sliceContains(info.Capabilities, "structured") &&
			(!info.Untested || d.cfg.AllowUntestedAgentVersions) {
			info.Capabilities = append(info.Capabilities, "structured")
		}
		agents = append(agents, info)
	}
	return agents
}

func (d *Daemon) sendSessions(force bool) error {
	d.snapshotMu.Lock()
	defer d.snapshotMu.Unlock()
	sessions, err := d.listSessions(context.Background())
	if err != nil {
		return err
	}
	// Send a full snapshot on first connect and deltas afterwards. One active
	// session changes its updated_at on every discovery tick; resending all
	// thousands of rows for that would rewrite the whole hub table every 15s.
	full := force || !d.sessionDelta.Load()
	changed, removed, next := diffSessionSnapshot(d.lastSnapshot, sessions, full)
	if !full && len(changed) == 0 && len(removed) == 0 {
		return nil
	}
	envelope := protocol.Envelope{Type: "sessions", Sessions: changed, Removed: removed, Full: full}
	if full {
		envelope.Sessions = sessions
		envelope.Removed = nil
	}
	if err := d.send(envelope); err != nil {
		return err
	}
	d.lastSnapshot = next
	d.writeRuntimeStatus()
	return nil
}

func (d *Daemon) discoveryLoop(ctx context.Context) {
	// The fast poll only stats directory mtimes, the hottest session files and
	// SQLite database files. A full scan every 30 seconds catches cold changes,
	// adapters without a StoreWatcher and filesystems with coarse timestamps.
	fallback := time.NewTicker(discoveryFullScanInterval)
	defer fallback.Stop()
	poll := time.NewTicker(discoveryPollInterval)
	defer poll.Stop()
	watcher := newStoreWatcher(d.watchPaths())
	watcher.FullScan()
	adapterGen := d.adapterGen.Load()
	var debounce *time.Timer
	var debounceC <-chan time.Time
	trigger := func() {
		if debounce != nil {
			debounce.Stop()
		}
		debounce = time.NewTimer(discoveryDebounce)
		debounceC = debounce.C
	}
	// The FTS cache is refreshed after discovery changes, but at most every
	// 15 seconds so an active turn (one changing session) cannot rebuild the
	// whole index on every poll.
	lastIndexRefresh := time.Time{}
	refreshIndex := func() {
		if d.index == nil || time.Since(lastIndexRefresh) < 15*time.Second {
			return
		}
		lastIndexRefresh = time.Now()
		go d.refreshSearchIndex(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			if debounce != nil {
				debounce.Stop()
			}
			return
		case <-poll.C:
			// A newly detected adapter brings new store roots; rebuild the
			// watcher so its sessions get the fast poll instead of waiting
			// for the 30-second fallback.
			if d.adapterGen.Load() != adapterGen {
				adapterGen = d.adapterGen.Load()
				watcher = newStoreWatcher(d.watchPaths())
				watcher.FullScan()
				trigger()
				continue
			}
			if watcher.FastChanged(time.Now()) {
				trigger()
			}
		case <-debounceC:
			debounceC = nil
			if err := d.sendSessions(false); err != nil {
				d.log.Debug("session refresh failed", "error", err)
			} else {
				refreshIndex()
			}
			d.writeRuntimeStatus()
		case <-fallback.C:
			if watcher.FullScan() {
				trigger()
			}
			// The periodic delta remains a safety net for adapters without a
			// watch path and for filesystems whose directory timestamps are
			// unreliable.
			if err := d.sendSessions(false); err != nil {
				d.log.Debug("session refresh failed", "error", err)
			} else {
				refreshIndex()
			}
			d.writeRuntimeStatus()
		}
	}
}

func (d *Daemon) inventoryLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.refreshAdapters()
			if err := d.sendInventory(); err != nil {
				return
			}
		}
	}
}

// refreshAdapters adds agents that were installed or became visible after the
// daemon started. It only adds, so running adapters and their caches stay
// stable. A store-only adapter is replaced once its CLI appears on disk.
func (d *Daemon) refreshAdapters() {
	if d.fixedAdapters {
		return
	}
	current := d.adapterList()
	storeOnly := func(a Adapter) bool {
		info, err := a.Detect(context.Background())
		return err == nil && info.Path == ""
	}
	merged := mergeAdapters(current, DetectAdapters(discardLogger(), d.cfg.AgentPaths), storeOnly)
	if sameAdapters(current, merged) {
		return
	}
	before := make(map[string]Adapter, len(current))
	for _, a := range current {
		before[a.Name()] = a
	}
	for _, a := range merged {
		if old, ok := before[a.Name()]; !ok {
			d.log.Info("agent detected after start", "agent", a.Name())
		} else if old != a {
			d.log.Info("agent CLI appeared after start", "agent", a.Name())
		}
	}
	d.adapters.Store(&merged)
	d.adapterGen.Add(1)
}

// mergeAdapters keeps existing adapters and appends new ones. A store-only
// adapter is replaced once its CLI is installed, so the agent becomes runnable
// without a daemon restart.
func mergeAdapters(current, found []Adapter, storeOnly func(Adapter) bool) []Adapter {
	merged := append([]Adapter(nil), current...)
	index := make(map[string]int, len(merged))
	for i, a := range merged {
		index[a.Name()] = i
	}
	for _, a := range found {
		i, ok := index[a.Name()]
		if !ok {
			index[a.Name()] = len(merged)
			merged = append(merged, a)
			continue
		}
		if storeOnly(merged[i]) && !storeOnly(a) {
			merged[i] = a
		}
	}
	return merged
}

func sameAdapters(a, b []Adapter) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sessionCwd returns the last discovered working directory for a native
// session. It is used to apply allowed_roots to transcript and search reads.
func (d *Daemon) sessionCwd(agent, nativeID string) (string, bool) {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	for _, s := range d.lastByAgent[agent] {
		if s.NativeID == nativeID {
			return s.Cwd, true
		}
	}
	return "", false
}

// sessionWithinRoots enforces the host policy for a session outside a run.
// Unknown sessions fail closed: the hub only asks about sessions it received
// in a snapshot, which always includes the working directory. An empty root
// list allows nothing, consistent with WithinRoots, git and the search index.
func (d *Daemon) sessionWithinRoots(agent, nativeID string) bool {
	cwd, ok := d.sessionCwd(agent, nativeID)
	return ok && d.policy.WithinRoots(cwd)
}

// toolOutputChunkSize keeps a tool-output response well below the 32 MiB host
// link limit. The browser asks for the next slice until next is 0.
const toolOutputChunkSize = 4 << 20

// toolOutputChunk returns a UTF-8-safe slice starting at offset and the byte
// offset of the next slice, or 0 when the end was reached.
func toolOutputChunk(s string, offset int) (string, int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(s) {
		offset = len(s)
	}
	end := offset + toolOutputChunkSize
	if end > len(s) {
		end = len(s)
	}
	for end > offset && end < len(s) && !utf8.RuneStart(s[end]) {
		end--
	}
	if end >= len(s) {
		return s[offset:], 0
	}
	return s[offset:end], end
}

// checkSessionReadable returns the reason a direct read is refused so the
// transcript and tool-output paths cannot drift apart.
func (d *Daemon) checkSessionReadable(agent, nativeID string) error {
	cwd, known := d.sessionCwd(agent, nativeID)
	if !known || cwd == "" {
		return errors.New("session metadata is not available yet; retry after discovery")
	}
	if !d.policy.WithinRoots(cwd) {
		return errors.New("session is outside the allowed roots")
	}
	return nil
}

// resolveRunCwd returns the working directory a run must use and enforces the
// host policy on it. When the agent store can report the session's own
// directory, that directory wins over the one supplied by the hub: otherwise a
// hub could name an allowed directory and still resume a session that lives
// outside the policy roots. Agents without a readable session store (a
// configured ACP command) fall back to the hub value, which policy still
// checks.
func (d *Daemon) resolveRunCwd(ctx context.Context, spec protocol.RunSpec) (string, error) {
	if spec.Action != protocol.ActionNew {
		cwd := ""
		if cached, ok := d.sessionCwd(spec.Agent, spec.NativeID); ok {
			cwd = cached
		} else if a := d.adapter(spec.Agent); a != nil {
			if sessions, err := a.ListSessions(ctx); err == nil {
				for _, s := range sessions {
					if s.NativeID == spec.NativeID {
						cwd = s.Cwd
						break
					}
				}
			}
		}
		if cwd == "" {
			cwd = spec.Cwd
		}
		if cwd == "" {
			return "", errors.New("session working directory is unknown")
		}
		if !d.policy.WithinRoots(cwd) {
			return "", errors.New("session working directory is outside the allowed roots")
		}
		return cwd, nil
	}
	if spec.Cwd == "" {
		return "", errors.New("working directory is required for a new session")
	}
	if !d.policy.WithinRoots(spec.Cwd) {
		return "", errors.New("working directory is outside the allowed roots")
	}
	return spec.Cwd, nil
}

func (d *Daemon) listSessions(ctx context.Context) ([]protocol.Session, error) {
	var out []protocol.Session
	for _, a := range d.adapterList() {
		sessions, err := a.ListSessions(ctx)
		if err != nil {
			// A broken parser must not look like "all sessions disappeared".
			// Reuse the last successful snapshot for that agent.
			d.log.Warn("discovery failed", "agent", a.Name(), "error", err)
			d.sessionsMu.Lock()
			previous := append([]protocol.Session(nil), d.lastByAgent[a.Name()]...)
			d.sessionsMu.Unlock()
			out = append(out, previous...)
			continue
		}
		d.sessionsMu.Lock()
		d.lastByAgent[a.Name()] = sessions
		d.sessionsMu.Unlock()
		out = append(out, sessions...)
	}
	// Normalize path separators so the hub groups Windows sessions from
	// different adapters under one project. Forward slashes work in all Go
	// filesystem and exec paths on Windows.
	for i := range out {
		out[i].Cwd = filepath.ToSlash(out[i].Cwd)
	}
	// Only advertise sessions the policy can actually serve. The hub cannot
	// read a transcript, start a run or show git status for a session outside
	// allowed_roots, and its title and working directory must not leak either.
	// lastByAgent above keeps the raw snapshot so a stale hub request still
	// gets the explicit "outside the allowed roots" error instead of "unknown".
	allowed := out[:0]
	for _, s := range out {
		if s.Cwd != "" && d.policy.WithinRoots(s.Cwd) {
			allowed = append(allowed, s)
		}
	}
	out = allowed
	// Fill in branch names for adapters whose store does not record them.
	// Branches are cached by directory so discovery stays cheap.
	for i := range out {
		if out[i].Cwd == "" {
			continue
		}
		if out[i].RepoRoot == "" && out[i].RepoURL == "" {
			repo := d.gitRepo(ctx, out[i].Cwd)
			if out[i].GitBranch == "" {
				out[i].GitBranch = repo.branch
			}
			out[i].RepoRoot = repo.root
			out[i].RepoURL = repo.url
		} else if out[i].GitBranch == "" {
			out[i].GitBranch = d.gitBranch(ctx, out[i].Cwd)
		}
	}
	// Overlay live run state so the hub does not mark a resumed session idle.
	d.runMu.Lock()
	active := map[string]string{}
	ours := map[string]bool{}
	for _, r := range d.runs {
		active[r.sessionKey] = protocol.StateRunning
		ours[r.sessionKey] = true
	}
	for _, r := range d.structured {
		active[r.sessionKey] = r.currentState()
		ours[r.sessionKey] = true
	}
	for _, r := range d.codexRuns {
		active[r.sessionKey] = r.currentState()
		ours[r.sessionKey] = true
	}
	for _, r := range d.acpRuns {
		active[r.sessionKey] = r.currentState()
		ours[r.sessionKey] = true
	}
	d.runMu.Unlock()
	// Best-effort detection of sessions open in a native terminal. This never
	// affects our own runs and is reported as a hint, not a guarantee.
	outside := detectActiveElsewhere(ctx, out)
	for i := range out {
		key := out[i].Agent + ":" + out[i].NativeID
		if state, ok := active[key]; ok {
			out[i].State = state
			continue
		}
		if outside[key] && !ours[key] {
			out[i].ActiveElsewhere = true
			out[i].State = protocol.StateRunning
			continue
		}
		// A session that was just appended to is being worked on, whether the
		// run belongs to us (a terminal "new" run cannot know the native id)
		// or to a native terminal the process scan cannot match.
		if isRecentlyActive(out[i], time.Now()) {
			out[i].State = protocol.StateRunning
		}
	}
	return out, nil
}

// isRecentlyActive treats a transcript written within the active window as a
// running turn. Agents expose no portable turn signal, so recency is the only
// signal shared by every adapter.
func isRecentlyActive(s protocol.Session, now time.Time) bool {
	return !s.UpdatedAt.IsZero() && now.Sub(s.UpdatedAt) < sessionActiveWindow
}

func (d *Daemon) handleMessage(ctx context.Context, msg protocol.Envelope) {
	switch msg.Type {
	case "request":
		go d.handleRequest(msg)
	case "run.start":
		if msg.Run == nil {
			return
		}
		go d.startRun(ctx, *msg.Run)
	case "run.input":
		if len(msg.Data) > 2<<20 {
			_ = d.send(protocol.Envelope{Type: "run.error", RunID: msg.RunID, Error: "terminal input is too large"})
			return
		}
		d.runMu.Lock()
		r := d.runs[msg.RunID]
		d.runMu.Unlock()
		if r != nil {
			if _, err := r.Write(msg.Data); err != nil {
				if errors.Is(err, errInputQueueFull) {
					// The process is still alive; a top-level run.error would
					// mark the run failed. Surface backpressure as an event.
					_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID,
						Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
				} else {
					_ = d.send(protocol.Envelope{Type: "run.error", RunID: msg.RunID, Error: err.Error()})
				}
			}
		}
	case "run.prompt":
		if len(msg.Message) > 256<<10 {
			_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: "prompt is too large"}})
			return
		}
		d.runMu.Lock()
		sr := d.structured[msg.RunID]
		cr := d.codexRuns[msg.RunID]
		ar := d.acpRuns[msg.RunID]
		d.runMu.Unlock()
		if ar != nil {
			if err := ar.Prompt(msg.Message, msg.Options); err != nil {
				_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
			}
			return
		}
		if cr != nil {
			if err := cr.Prompt(msg.Message, msg.Options); err != nil {
				_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
			}
			return
		}
		if sr != nil {
			if err := sr.Prompt(msg.Message, msg.Options); err != nil {
				_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
			}
		}
	case "run.approval":
		decision := d.approvalDecisionForHost(msg.Decision)
		if decision != msg.Decision {
			hostAudit("approval.persistent_downgraded", map[string]any{
				"run_id": msg.RunID, "approval_id": msg.ApprovalID,
			})
		}
		d.runMu.Lock()
		sr := d.structured[msg.RunID]
		cr := d.codexRuns[msg.RunID]
		ar := d.acpRuns[msg.RunID]
		d.runMu.Unlock()
		if ar != nil {
			if err := ar.ReplyApproval(msg.ApprovalID, decision); err != nil {
				_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
			}
			return
		}
		if cr != nil {
			if err := cr.ReplyApproval(msg.ApprovalID, decision); err != nil {
				_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
			}
			return
		}
		if sr != nil {
			if err := sr.ReplyApproval(msg.ApprovalID, decision); err != nil {
				_ = d.send(protocol.Envelope{Type: "run.event", RunID: msg.RunID, Event: &protocol.RunEvent{Type: "run.error", Error: err.Error()}})
			}
		}
	case "run.resize":
		d.runMu.Lock()
		r := d.runs[msg.RunID]
		d.runMu.Unlock()
		if r != nil {
			_ = r.Resize(msg.Cols, msg.Rows)
		}
	case "run.interrupt":
		d.runMu.Lock()
		r := d.runs[msg.RunID]
		sr := d.structured[msg.RunID]
		cr := d.codexRuns[msg.RunID]
		ar := d.acpRuns[msg.RunID]
		d.runMu.Unlock()
		if r != nil {
			_, _ = r.Write([]byte{3})
		}
		if ar != nil {
			_ = ar.Interrupt()
		}
		if cr != nil {
			_ = cr.Interrupt()
		}
		if sr != nil {
			if err := sr.Interrupt(); err != nil {
				d.log.Warn("structured interrupt failed", "run_id", msg.RunID, "error", err)
			}
		}
	case "run.stop":
		d.runMu.Lock()
		r := d.runs[msg.RunID]
		sr := d.structured[msg.RunID]
		cr := d.codexRuns[msg.RunID]
		ar := d.acpRuns[msg.RunID]
		if r == nil && sr == nil && cr == nil && ar == nil {
			// run.start and run.stop are handled concurrently, so a stop can
			// arrive before the starter has registered its process. Record it
			// and let the starter abort right after registration.
			d.notePendingStopLocked(msg.RunID)
		}
		d.runMu.Unlock()
		if r != nil {
			go r.Stop()
		}
		if ar != nil {
			ar.Stop()
		}
		if cr != nil {
			cr.Stop()
		}
		if sr != nil {
			sr.Stop()
		}
	}
}

func (d *Daemon) handleRequest(msg protocol.Envelope) {
	result, err := d.dispatchRequest(msg.Method, msg.Params)
	if msg.TraceID != "" {
		d.log.Debug("host request handled", "request_id", msg.TraceID, "host_request_id", msg.RequestID, "method", msg.Method, "ok", err == nil)
	}
	if err != nil {
		_ = d.send(protocol.Envelope{Type: "result", RequestID: msg.RequestID, OK: false, Error: err.Error()})
		return
	}
	raw, _ := json.Marshal(result)
	_ = d.send(protocol.Envelope{Type: "result", RequestID: msg.RequestID, OK: true, Result: raw})
}

func (d *Daemon) dispatchRequest(method string, params []byte) (any, error) {
	switch method {
	case "transcript":
		var p struct {
			NativeID string `json:"native_id"`
			Agent    string `json:"agent"`
			Offset   int    `json:"offset"`
			Limit    int    `json:"limit"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		a := d.adapter(p.Agent)
		if a == nil {
			return nil, errors.New("agent not available")
		}
		// The local search index already excludes sessions outside the
		// allowed roots; direct transcript reads must apply the same rule so a
		// restricted host does not expose unrelated personal notes. An
		// explicitly empty root list is a deny-all policy (docs/SECURITY.md),
		// so the check must run even then.
		if err := d.checkSessionReadable(p.Agent, p.NativeID); err != nil {
			return nil, err
		}
		return a.Transcript(context.Background(), p.NativeID, p.Offset, p.Limit)
	case "tool_output":
		var p struct {
			NativeID string `json:"native_id"`
			Agent    string `json:"agent"`
			CallID   string `json:"call_id"`
			Offset   int    `json:"offset"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		if p.CallID == "" {
			return nil, errors.New("call_id is required")
		}
		a := d.adapter(p.Agent)
		if a == nil {
			return nil, errors.New("agent not available")
		}
		provider, ok := a.(ToolOutputProvider)
		if !ok {
			return nil, errors.New("agent does not expose tool output")
		}
		if err := d.checkSessionReadable(p.Agent, p.NativeID); err != nil {
			return nil, err
		}
		output, err := provider.ToolOutput(context.Background(), p.NativeID, p.CallID)
		if err != nil {
			return nil, err
		}
		chunk, next := toolOutputChunk(output, p.Offset)
		return map[string]any{"output": chunk, "next": next}, nil
	case "search":
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		// The index clamps the limit itself; the adapter fallback must apply
		// the same bound, otherwise a hub-supplied limit controls how many
		// rows and bytes one reply may carry.
		if p.Limit <= 0 {
			p.Limit = 50
		}
		if p.Limit > 100 {
			p.Limit = 100
		}
		if d.index != nil && d.index.Status().State == "ready" {
			// The index can contain documents from before a policy change or
			// from an adapter whose store was temporarily unreadable. Apply the
			// live policy at query time, exactly like the adapter fallback. Fetch
			// progressively larger candidate pages so denied hits cannot crowd
			// allowed matches out of the requested limit.
			wanted := p.Limit
			for fetch := wanted; ; {
				hits, err := d.index.Search(context.Background(), p.Query, fetch)
				if err != nil {
					d.log.Warn("search index query failed; falling back to adapters", "error", err)
					break
				}
				filtered := hits[:0]
				for _, hit := range hits {
					if !d.policy.AgentAllowed(hit.Agent) || !d.sessionWithinRoots(hit.Agent, hit.NativeID) {
						continue
					}
					filtered = append(filtered, hit)
				}
				if len(filtered) >= wanted || len(hits) < fetch || fetch >= 1000 {
					if len(filtered) > wanted {
						filtered = filtered[:wanted]
					}
					return filtered, nil
				}
				fetch *= 4
				if fetch > 1000 {
					fetch = 1000
				}
			}
		}
		var hits []protocol.SearchHit
		for _, a := range d.adapterList() {
			h, err := a.Search(context.Background(), p.Query, p.Limit)
			if err != nil {
				d.log.Debug("search failed", "agent", a.Name(), "error", err)
				continue
			}
			for _, hit := range h {
				if d.sessionWithinRoots(hit.Agent, hit.NativeID) {
					hits = append(hits, hit)
				}
			}
		}
		return hits, nil
	case "rescan":
		return map[string]string{"status": "ok"}, d.sendSessions(true)
	case "git":
		var p struct {
			Cwd      string `json:"cwd"`
			StatOnly bool   `json:"stat_only"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		return d.gitViewOptions(context.Background(), p.Cwd, p.StatOnly)
	case "doctor":
		return d.safeDoctor(), nil
	case "update.check":
		var p struct {
			Channel string `json:"channel"`
		}
		_ = json.Unmarshal(params, &p)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return d.CheckUpdateNow(ctx, p.Channel)
	case "update.status":
		return d.buildUpdateStatus(), nil
	case "update.install":
		if err := d.InstallUpdateNow(context.Background()); err != nil {
			return nil, err
		}
		return map[string]string{"status": "scheduled"}, nil
	case "update.configure":
		var p struct {
			AllowRemoteInstall *bool `json:"allow_remote_install"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		if p.AllowRemoteInstall == nil {
			return nil, errors.New("allow_remote_install is required")
		}
		status, err := d.SetRemoteInstall(*p.AllowRemoteInstall)
		if err != nil {
			return nil, err
		}
		hostAudit("update.remote_install_changed", map[string]any{"enabled": *p.AllowRemoteInstall})
		return status, nil
	case "run.options":
		var p struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		d.runMu.Lock()
		sr := d.structured[p.RunID]
		cr := d.codexRuns[p.RunID]
		ar := d.acpRuns[p.RunID]
		d.runMu.Unlock()
		if sr != nil {
			return sr.Options(context.Background())
		}
		if cr != nil {
			return cr.Options(context.Background())
		}
		if ar != nil {
			return ar.Options(context.Background())
		}
		return protocol.RunOptions{Models: []protocol.ModelOption{}, Modes: []protocol.AgentModeOption{}}, nil
	default:
		return nil, fmt.Errorf("unknown method %q", method)
	}
}

func (d *Daemon) adapter(name string) Adapter {
	for _, a := range d.adapterList() {
		if a.Name() == name {
			return a
		}
	}
	return nil
}

// sessionActiveLocked reports whether any execution mode currently owns the
// session key. Callers must hold runMu.
func (d *Daemon) sessionActiveLocked(key string) bool {
	for _, r := range d.runs {
		if r.sessionKey == key {
			return true
		}
	}
	for _, r := range d.structured {
		if r.sessionKey == key {
			return true
		}
	}
	for _, r := range d.codexRuns {
		if r.sessionKey == key {
			return true
		}
	}
	for _, r := range d.acpRuns {
		if r.sessionKey == key {
			return true
		}
	}
	return false
}

var (
	errRunBusy        = errors.New("session is already active in another run on this host")
	errRunMaintenance = errors.New("host maintenance is in progress; start the run again afterwards")
)

// reserveRunLocked claims a session and run id for the short window between
// validation and process registration. Callers must hold runMu.
func (d *Daemon) reserveRunLocked(sessionKey, runID string) error {
	if d.updating.Load() || maintenanceHeld() {
		return errRunMaintenance
	}
	if d.sessionActiveLocked(sessionKey) || d.starting[sessionKey] ||
		d.runActiveLocked(runID) || d.startingRuns[runID] {
		return errRunBusy
	}
	d.starting[sessionKey] = true
	d.startingRuns[runID] = true
	return nil
}

// afterReserve publishes the reserved run and closes the window where an
// installer creates the maintenance gate after reserveRunLocked passed but
// before the run was visible in runtime.json.
func (d *Daemon) afterReserve() error {
	if err := d.writeRuntimeStatus(); err != nil {
		d.log.Warn("cannot publish runtime status", "error", err)
		return fmt.Errorf("cannot publish runtime status: %w", err)
	}
	if maintenanceHeld() {
		return errRunMaintenance
	}
	return nil
}

func (d *Daemon) releaseRunLocked(sessionKey, runID string) {
	delete(d.starting, sessionKey)
	delete(d.startingRuns, runID)
}

// notePendingStopLocked records a stop for a run that has not registered yet.
// Entries expire so a stop for a run that never starts cannot accumulate.
// Callers must hold runMu.
func (d *Daemon) notePendingStopLocked(runID string) {
	if d.stopping == nil {
		d.stopping = map[string]time.Time{}
	}
	now := time.Now()
	for id, at := range d.stopping {
		if now.Sub(at) > time.Minute {
			delete(d.stopping, id)
		}
	}
	d.stopping[runID] = now
}

// consumePendingStop reports whether a stop arrived while the run was still
// starting. A true result obliges the caller to stop the registered run.
func (d *Daemon) consumePendingStop(runID string) bool {
	d.runMu.Lock()
	defer d.runMu.Unlock()
	if _, ok := d.stopping[runID]; !ok {
		return false
	}
	delete(d.stopping, runID)
	return true
}

// runActiveLocked reports whether a run id already exists. Callers must hold
// runMu.
func (d *Daemon) runActiveLocked(id string) bool {
	if _, ok := d.runs[id]; ok {
		return true
	}
	if _, ok := d.structured[id]; ok {
		return true
	}
	if _, ok := d.codexRuns[id]; ok {
		return true
	}
	_, ok := d.acpRuns[id]
	return ok
}

// approvalDecisionForHost applies the local approval policy. A persistent
// "always" decision removes every future prompt for that action, so it is
// downgraded to a one-time approval unless the operator explicitly enabled
// allow_persistent_approvals. The decision is made on the host because the hub
// (or a stale client) must not be able to widen the policy.
func (d *Daemon) approvalDecisionForHost(decision string) string {
	if decision == "always" && !d.policy.AllowPersistentApprovals {
		return "once"
	}
	return decision
}

// validateRunPolicy applies the local policy to every terminal action before
// any process is started. It is deliberately independent of the hub: a
// compromised hub must not be able to bypass host policy.
func (d *Daemon) validateRunPolicy(spec protocol.RunSpec) error {
	if spec.RunID != "" && !validRunID(spec.RunID) {
		return errors.New("invalid run id")
	}
	if spec.Force && !d.policy.ForceResumeAllowed() {
		hostAudit("run.force_resume_rejected", map[string]any{
			"run_id": spec.RunID, "agent": spec.Agent, "action": spec.Action,
		})
		return fmt.Errorf("force resume is disabled by host policy")
	}
	switch spec.Action {
	case protocol.ActionNew, protocol.ActionResume, protocol.ActionFork, "":
	default:
		return fmt.Errorf("unknown run action %q", spec.Action)
	}
	if !d.policy.AgentAllowed(spec.Agent) {
		return fmt.Errorf("agent %q is not allowed by host policy", spec.Agent)
	}
	if spec.Action == protocol.ActionNew && !d.policy.AllowNew {
		return errors.New("host policy does not allow new sessions")
	}
	if spec.Action == protocol.ActionFork && !d.policy.AllowFork {
		return errors.New("host policy does not allow forking")
	}
	if spec.Action != protocol.ActionNew && !validNativeID(spec.NativeID) {
		return errors.New("invalid native session id")
	}
	if spec.Cwd != "" && !d.policy.WithinRoots(spec.Cwd) {
		return errors.New("working directory is outside the allowed roots")
	}
	return nil
}

func platformOS() string   { return runtime.GOOS }
func platformArch() string { return runtime.GOARCH }

func sign(key ed25519.PrivateKey, message []byte) []byte {
	return ed25519.Sign(key, message)
}

func sha256Sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}
func ReadHostname() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "agentnexus-host"
}

// diffSessionSnapshot compares the current session metadata with the last
// successfully sent snapshot. The hash is over the full normalized session,
// so title, state, message count, branch and repository changes are detected.
func diffSessionSnapshot(previous map[string]string, sessions []protocol.Session, force bool) (changed []protocol.Session, removed []protocol.SessionKey, next map[string]string) {
	next = make(map[string]string, len(sessions))
	changed = make([]protocol.Session, 0, len(sessions))
	for _, session := range sessions {
		raw, _ := json.Marshal(session)
		key := session.Agent + "\x00" + session.NativeID
		hash := fmt.Sprintf("%x", sha256Sum(raw))
		next[key] = hash
		if force || previous[key] != hash {
			changed = append(changed, session)
		}
	}
	if force {
		return changed, nil, next
	}
	for key := range previous {
		if _, ok := next[key]; ok {
			continue
		}
		parts := strings.SplitN(key, "\x00", 2)
		if len(parts) == 2 {
			removed = append(removed, protocol.SessionKey{Agent: parts[0], NativeID: parts[1]})
		}
	}
	return changed, removed, next
}

type runtimeStatus struct {
	PID        int       `json:"pid"`
	Version    string    `json:"version"`
	ActiveRuns int       `json:"active_runs"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// activeRunCount counts runs that would lose work if the daemon restarted
// now. An idle structured chat between turns does not count: chat runs stay
// open while a browser tab is open, so counting them blocked auto-updates for
// days. Terminal runs are always interactive and always count.
func (d *Daemon) activeRunCount() int {
	d.runMu.Lock()
	defer d.runMu.Unlock()
	n := len(d.runs) + len(d.startingRuns)
	for _, r := range d.structured {
		if runBusy(r.currentState()) {
			n++
		}
	}
	for _, r := range d.codexRuns {
		if runBusy(r.currentState()) {
			n++
		}
	}
	for _, r := range d.acpRuns {
		if runBusy(r.currentState()) {
			n++
		}
	}
	return n
}

// runBusy treats unknown driver states as busy so a state bug cannot lose a
// turn during an update.
func runBusy(state string) bool {
	switch state {
	case protocol.StateIdle, protocol.StateCompleted, protocol.StateFailed, protocol.StateExited:
		return false
	}
	return true
}

// writeRuntimeStatus publishes the active-run count for the updater. A stale
// file is ignored, so a crashed daemon cannot block a recovery update.
func (d *Daemon) writeRuntimeStatus() error {
	dir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	data, _ := json.Marshal(runtimeStatus{
		PID: os.Getpid(), Version: Version,
		ActiveRuns: d.activeRunCount(), UpdatedAt: time.Now().UTC(),
	})
	path := filepath.Join(dir, "runtime.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (d *Daemon) sendStoredUpdateStatus() {
	d.reportUpdateStatus()
}

// runtimeStatusLoop keeps runtime.json fresh for external installer and CLI
// checks. Without the heartbeat a long-running agent run would make the
// snapshot look stale after two minutes.
func (d *Daemon) runtimeStatusLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.writeRuntimeStatus()
		}
	}
}

func (d *Daemon) sendUpdateStatus(status *protocol.UpdateStatus) {
	if status == nil {
		return
	}
	copyStatus := *status
	_ = d.send(protocol.Envelope{Type: "update.status", Update: &copyStatus})
}
