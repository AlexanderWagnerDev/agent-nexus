package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
	"github.com/aymanbagabas/go-pty"
)

// Terminal input is queued so a child that stops reading stdin cannot block
// the daemon's read loop or Stop. The byte budget bounds memory per run; a
// hub message is at most 2 MiB, so one full message fits but a second waits
// for the writer to drain.
const (
	inputQueueBytes    = 2 << 20
	inputQueueMessages = 64
)

var errInputQueueFull = errors.New("terminal input queue is full")

// Run is one live process attached to an agent session.
type Run struct {
	id         string
	sessionKey string
	agent      string
	pty        pty.Pty
	cmd        *pty.Cmd
	guard      *processGuard
	grace      time.Duration
	seq        atomic.Uint64
	stopped    atomic.Bool
	closeOnce  sync.Once
	ptyOnce    sync.Once
	writeMu    sync.Mutex
	buffer     *outputBuffer

	writerOnce  sync.Once
	writerStop  sync.Once
	writeCh     chan []byte
	stopWrite   chan struct{}
	queued      atomic.Int64
	writerDead  atomic.Bool
	inputClosed atomic.Bool

	// Reader progress lets the exit supervisor close the pty only after the
	// available output was consumed. The quiet clock starts when the reader
	// begins waiting for more input, so time spent forwarding a chunk over a
	// slow link never counts as drained output.
	readerStarted atomic.Bool
	readerBusy    atomic.Bool
	readerIdleAt  atomic.Int64
}

// closePTYSlave closes the daemon's own copy of the Unix pty slave. go-pty
// keeps that descriptor open in the parent, so without this the master never
// reports EOF/EIO after the child exits and a terminal run would stay
// "running" forever on Linux and macOS.
func closePTYSlave(p pty.Pty) {
	if unixPty, ok := p.(pty.UnixPty); ok {
		if slave := unixPty.Slave(); slave != nil {
			_ = slave.Close()
		}
	}
}

// outputBuffer keeps the most recent terminal bytes for one run. It is bounded
// per run, copies every chunk and drops the oldest chunks first. Sequence
// numbers are never rewritten, so the hub can discard duplicates after a
// reconnect.
type outputBuffer struct {
	mu      sync.Mutex
	chunks  []bufferedChunk
	bytes   int
	limit   int
	dropped int
}

type bufferedChunk struct {
	seq  uint64
	data []byte
}

func newOutputBuffer(limit int) *outputBuffer {
	if limit <= 0 {
		limit = 1 << 20
	}
	return &outputBuffer{limit: limit}
}

func (b *outputBuffer) append(seq uint64, data []byte) {
	if len(data) == 0 {
		return
	}
	cp := append([]byte(nil), data...)
	if len(cp) > b.limit {
		b.dropped += len(cp) - b.limit
		cp = cp[len(cp)-b.limit:]
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.chunks = append(b.chunks, bufferedChunk{seq: seq, data: cp})
	b.bytes += len(cp)
	for b.bytes > b.limit && len(b.chunks) > 1 {
		b.bytes -= len(b.chunks[0].data)
		b.chunks = b.chunks[1:]
	}
}

func (b *outputBuffer) snapshot() []bufferedChunk {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]bufferedChunk, len(b.chunks))
	copy(out, b.chunks)
	return out
}

func (r *Run) Write(data []byte) (int, error) {
	if r.stopped.Load() || r.inputClosed.Load() || r.writerDead.Load() {
		return 0, errors.New("run is stopped")
	}
	r.writerOnce.Do(r.startWriter)
	cp := append([]byte(nil), data...)
	if !r.reserveInput(len(cp)) {
		return 0, errInputQueueFull
	}
	select {
	case <-r.stopWrite:
		r.queued.Add(-int64(len(cp)))
		return 0, errors.New("run is stopped")
	default:
	}
	select {
	case r.writeCh <- cp:
		return len(data), nil
	default:
		r.queued.Add(-int64(len(cp)))
		return 0, errInputQueueFull
	}
}

func (r *Run) reserveInput(n int) bool {
	if n > inputQueueBytes {
		return false
	}
	for {
		used := r.queued.Load()
		if used+int64(n) > inputQueueBytes {
			return false
		}
		if r.queued.CompareAndSwap(used, used+int64(n)) {
			return true
		}
	}
}

func (r *Run) startWriter() {
	r.writeCh = make(chan []byte, inputQueueMessages)
	r.stopWrite = make(chan struct{})
	go r.writeLoop()
}

// stopWriter releases the writer goroutine. It is safe before the writer was
// ever started; terminate and Stop may both reach it.
func (r *Run) stopWriter() {
	r.writerOnce.Do(r.startWriter)
	r.writerStop.Do(func() { close(r.stopWrite) })
}

func (r *Run) writeLoop() {
	for {
		select {
		case <-r.stopWrite:
			return
		case data := <-r.writeCh:
			r.writeMu.Lock()
			_, err := r.pty.Write(data)
			r.writeMu.Unlock()
			r.queued.Add(-int64(len(data)))
			if err != nil {
				r.writerDead.Store(true)
				return
			}
		}
	}
}

// writeDirect bypasses the queue. Stop uses it for the courtesy Ctrl-C so a
// full queue cannot swallow the interrupt.
func (r *Run) writeDirect(data []byte) (int, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return r.pty.Write(data)
}

func (r *Run) Resize(cols, rows int) error {
	if cols < 20 {
		cols = 20
	}
	if rows < 5 {
		rows = 5
	}
	return r.pty.Resize(cols, rows)
}

func (r *Run) Stop() {
	r.stopped.Store(true)
	// Ctrl-C first: it lets the agent persist the session cleanly. A PTY whose
	// reader stopped consuming input can block Write forever, so never let that
	// block the stop path; terminate() closes the PTY and releases the write.
	courtesy := make(chan struct{})
	go func() {
		_, _ = r.writeDirect([]byte{3})
		close(courtesy)
	}()
	select {
	case <-courtesy:
		time.Sleep(1500 * time.Millisecond)
	case <-time.After(500 * time.Millisecond):
	}
	r.terminate()
}

func (r *Run) terminate() {
	r.closeOnce.Do(func() {
		// Cleanup is not a user stop; keep stopped for the exit reason.
		r.inputClosed.Store(true)
		r.stopWriter()
		if r.guard != nil {
			r.guard.Terminate()
		}
		if r.cmd != nil && r.cmd.Process != nil {
			deadline := time.Now().Add(r.grace)
			for time.Now().Before(deadline) && processAlive(r.cmd.Process.Pid) {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if r.guard != nil {
			r.guard.Kill()
		}
		r.closePTY()
		if r.cmd != nil && r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		if r.guard != nil {
			r.guard.Close()
		}
	})
}

// closePTY closes the pty exactly once. The exit supervisor and the stop path
// can both reach this point; the Windows pty does not guard Close itself.
func (r *Run) closePTY() {
	r.ptyOnce.Do(func() { _ = r.pty.Close() })
}

// terminalExitQuiet is how long the pty must stay unread after the child
// exited before a lingering descendant is assumed to hold it open.
const terminalExitQuiet = 250 * time.Millisecond

// terminalExitMaxDrain bounds how long a busy or unstarted reader can delay the
// forced close. A slow hub write can legitimately take up to its 10 s timeout.
const terminalExitMaxDrain = 30 * time.Second

// superviseTerminalExit reaps the direct child, then closes the pty once the
// reader has no more output to consume. A descendant that inherited the pty (an
// MCP server, a background helper) keeps the master read open after the agent
// exits; without the close the run would stay "running" forever and block
// resuming its session. The close waits for reader progress so final output is
// not dropped while it is still being forwarded.
func (r *Run) superviseTerminalExit(c *pty.Cmd, exited chan<- struct{}) {
	_ = c.Wait()
	close(exited)
	deadline := time.Now().Add(terminalExitMaxDrain)
	for {
		if r.readerStarted.Load() && !r.readerBusy.Load() {
			idle := r.readerIdleAt.Load()
			if idle == 0 || time.Since(time.Unix(0, idle)) >= terminalExitQuiet {
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Terminate the contained process tree and close the pty. Killing the
	// group also releases a Unix pty whose blocking read cannot be interrupted
	// by closing the master; Windows needs the close because ConPTY keeps the
	// pipe open until then. The normal path already ran terminate from the
	// read loop, so closeOnce makes this a no-op.
	r.terminate()
}

func randomRunKey() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// validNativeID prevents a session identifier from being interpreted as a
// command-line flag. Agent adapters only ever pass IDs as argv values, but a
// leading dash would still be dangerous for CLIs that reorder flags.
func validNativeID(id string) bool {
	if len(id) == 0 || len(id) > 200 || id[0] == '-' {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return false
		}
	}
	return true
}

func (d *Daemon) startRun(ctx context.Context, spec protocol.RunSpec) {
	fail := func(msg string) {
		d.log.Warn("run rejected", "run_id", spec.RunID, "error", msg)
		_ = d.send(protocol.Envelope{Type: "run.error", RunID: spec.RunID, Error: msg})
	}
	if d.updating.Load() {
		fail("host is installing an update; start the run again after it reconnects")
		return
	}
	if spec.Action == protocol.ActionResume && !spec.Force {
		if d.activeElsewhere(ctx, spec.Agent, spec.NativeID) {
			fail("session is active in another terminal; close it or fork the session")
			return
		}
	}
	if spec.Mode == protocol.ModeStructured {
		d.startStructuredRun(ctx, spec)
		return
	}
	if spec.Mode != "" && spec.Mode != protocol.ModeTerminal {
		fail("unknown run mode")
		return
	}
	if err := d.validateRunPolicy(spec); err != nil {
		fail(err.Error())
		return
	}
	cwd, err := d.resolveRunCwd(ctx, spec)
	if err != nil {
		fail(err.Error())
		return
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		fail("working directory does not exist")
		return
	}
	adapter := d.adapter(spec.Agent)
	if adapter == nil {
		fail("agent is not installed on this host")
		return
	}
	cmd, err := adapter.BuildCommand(Action{Kind: spec.Action, NativeID: spec.NativeID, Cwd: cwd, Agent: spec.Agent})
	if err != nil {
		fail(err.Error())
		return
	}
	if err := d.policy.ArgsAllowed(cmd.Args); err != nil {
		fail(err.Error())
		return
	}
	if cmd.Cwd == "" {
		cmd.Cwd = cwd
	}
	sessionKey := spec.Agent + ":" + spec.NativeID
	if spec.Action == protocol.ActionNew {
		sessionKey = spec.Agent + ":new:" + randomRunKey()
	}
	d.runMu.Lock()
	reserveErr := d.reserveRunLocked(sessionKey, spec.RunID)
	d.runMu.Unlock()
	if reserveErr != nil {
		fail(reserveErr.Error())
		return
	}
	defer func() {
		d.runMu.Lock()
		d.releaseRunLocked(sessionKey, spec.RunID)
		d.runMu.Unlock()
	}()
	if err := d.afterReserve(); err != nil {
		fail(err.Error())
		return
	}

	cols, rows := spec.Cols, spec.Rows
	if cols <= 0 {
		cols, rows = 120, 32
	}
	p, err := pty.New()
	if err != nil {
		fail("cannot create pty: " + err.Error())
		return
	}
	c := p.Command(cmd.Path, cmd.Args...)
	c.Dir = cmd.Cwd
	suspendForJob(c)
	env := cmd.Env
	if env == nil {
		env = childEnv()
	}
	env = append(env, "TERM=xterm-256color", "COLORTERM=truecolor", "AGENTNEXUS_RUN="+spec.RunID)
	c.Env = env
	if err := c.Start(); err != nil {
		_ = p.Close()
		fail("cannot start agent: " + err.Error())
		return
	}
	closePTYSlave(p)
	_ = p.Resize(cols, rows)
	guard := newProcessGuard()
	if c.Process != nil {
		if err := guard.Attach(c.Process.Pid); err != nil {
			d.log.Warn("cannot attach a process guard", "run_id", spec.RunID, "error", err)
		}
	}
	r := &Run{id: spec.RunID, sessionKey: sessionKey, agent: spec.Agent, pty: p, cmd: c,
		guard: guard, grace: d.policy.ProcessGrace(),
		buffer: newOutputBuffer(d.cfg.RunBufferBytesOrDefault())}
	d.runMu.Lock()
	d.runs[spec.RunID] = r
	d.runMu.Unlock()

	exited := make(chan struct{})
	go r.superviseTerminalExit(c, exited)

	_ = d.send(protocol.Envelope{Type: "run.started", RunID: spec.RunID, Reason: spec.Action})
	if d.consumePendingStop(spec.RunID) {
		d.log.Info("run was stopped while starting", "run_id", spec.RunID)
		go r.Stop()
	}
	d.log.Info("run started", "run_id", spec.RunID, "agent", spec.Agent, "cwd", cwd, "action", spec.Action)
	hostAudit("run.started", map[string]any{"run_id": spec.RunID, "agent": spec.Agent, "cwd": cwd, "action": spec.Action, "forced_active_elsewhere": spec.Force})
	_ = d.sendSessions(true)

	go func() {
		buf := make([]byte, 32*1024)
		r.readerStarted.Store(true)
		for {
			r.readerBusy.Store(false)
			r.readerIdleAt.Store(time.Now().UnixNano())
			n, err := p.Read(buf)
			if n > 0 {
				// Mark the chunk as in flight before the (possibly slow) hub
				// write so the exit supervisor does not close the pty under
				// the reader.
				r.readerBusy.Store(true)
				seq := r.seq.Add(1)
				data := append([]byte(nil), buf[:n]...)
				// Keep a bounded replay buffer so a short hub outage or
				// browser reconnect does not lose terminal output. The
				// native session remains the source of truth.
				if r.buffer != nil {
					r.buffer.append(seq, data)
				}
				if sendErr := d.send(protocol.Envelope{Type: "run.output", RunID: spec.RunID, Seq: seq, Data: data}); sendErr != nil {
					d.log.Debug("run output buffered while hub is offline", "run_id", spec.RunID)
				}
				r.readerBusy.Store(false)
			}
			if err != nil {
				if !errors.Is(err, io.EOF) && !r.stopped.Load() {
					d.log.Debug("pty read ended", "run_id", spec.RunID, "error", err)
				}
				break
			}
		}
		// The supervisor reaps the process and closes the pty once the reader
		// has nothing left to forward. Waiting here also makes ProcessState
		// visible.
		<-exited
		code := 0
		reason := "agent exited"
		if c.ProcessState != nil {
			code = c.ProcessState.ExitCode()
			reason = c.ProcessState.String()
		}
		if r.stopped.Load() {
			reason = "run stopped by user"
		}
		d.runMu.Lock()
		delete(d.runs, spec.RunID)
		d.runMu.Unlock()
		r.terminate()
		_ = d.send(protocol.Envelope{Type: "run.exit", RunID: spec.RunID, Code: code, Reason: reason})
		d.log.Info("run finished", "run_id", spec.RunID, "code", code, "reason", reason)
		hostAudit("run.exited", map[string]any{"run_id": spec.RunID, "code": code, "reason": reason})
		_ = d.sendSessions(true)
	}()
}

// commandFor wraps script shims so that Windows npm CLIs start correctly.
// cmd.exe re-parses the arguments it is given, so shim arguments must not
// contain anything that would split the command or expand a variable.
func commandFor(path string, args []string) (string, []string, error) {
	if runtime.GOOS != "windows" {
		return path, args, nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cmd", ".bat":
		if bad, ok := cmdUnsafe(append([]string{path}, args...)); ok {
			return "", nil, fmt.Errorf("argument %q is not safe to pass to a .cmd/.bat launcher", bad)
		}
		comspec := os.Getenv("COMSPEC")
		if comspec == "" {
			comspec = "cmd.exe"
		}
		// cmd.exe /S strips the outermost quote pair, so a plain quoted path is
		// split at the first space ("C:\Program" is not recognized) and Go's own
		// backslash quoting is not understood by cmd. Escape cmd's separators
		// with '^' and pass the whole line as one token instead: a line that
		// contains a space is quoted by Go, /S removes that pair, and the carets
		// keep the path and each argument as one literal token.
		// cmdUnsafe has already rejected quotes, '%' and the other metacharacters
		// that cannot be expressed this way.
		return comspec, []string{"/D", "/S", "/C", cmdEscapedLine(path, args)}, nil
	case ".ps1":
		return powerShellPath(), append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", path}, args...), nil
	}
	return path, args, nil
}

// cmdEscapedLine joins one command and its arguments into a single cmd.exe
// token, escaping the characters cmd treats as separators.
func cmdEscapedLine(path string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, cmdEscapeToken(path))
	for _, arg := range args {
		parts = append(parts, cmdEscapeToken(arg))
	}
	return strings.Join(parts, " ")
}

// cmdEscapeToken escapes cmd.exe separators inside one token. The check in
// cmdUnsafe guarantees no quote, '%' or control character reaches this point.
func cmdEscapeToken(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch r {
		case ' ', '\t', '(', ')', ',', ';', '=', '&', '|', '<', '>', '^':
			b.WriteRune('^')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// powerShellPath prefers PowerShell 7 and falls back to Windows PowerShell
// 5.1. npm shims work with both; an agent shim may require 7.
func powerShellPath() string {
	if path, err := exec.LookPath("pwsh.exe"); err == nil {
		return path
	}
	for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432")} {
		if base == "" {
			continue
		}
		path := filepath.Join(base, "PowerShell", "7", "pwsh.exe")
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			return path
		}
	}
	return "powershell.exe"
}

// cmdUnsafe finds the first argument cmd.exe would treat as a command
// separator, redirection, caret escape or variable expansion. Parentheses are
// allowed because paths such as "Program Files (x86)" need them.
func cmdUnsafe(parts []string) (string, bool) {
	for _, part := range parts {
		if strings.ContainsAny(part, "&|<>^\"%\r\n") {
			return part, true
		}
	}
	return "", false
}

func versionWith(path string, args []string, timeout time.Duration) string {
	key := path + "\x00" + strings.Join(args, "\x00")
	var modTime time.Time
	var size int64
	if st, err := os.Stat(path); err == nil {
		modTime, size = st.ModTime(), st.Size()
		agentVersionCache.Lock()
		entry, ok := agentVersionCache.entries[key]
		agentVersionCache.Unlock()
		if ok && entry.modTime.Equal(modTime) && entry.size == size {
			return entry.version
		}
	}
	version := runVersion(path, args, timeout)
	// A timeout or a broken shim must be retried, not pinned in the cache.
	if modTime.IsZero() || version == "unknown" {
		return version
	}
	agentVersionCache.Lock()
	if len(agentVersionCache.entries) >= versionCacheLimit {
		agentVersionCache.entries = make(map[string]versionCacheEntry)
	}
	agentVersionCache.entries[key] = versionCacheEntry{modTime: modTime, size: size, version: version}
	agentVersionCache.Unlock()
	return version
}

// versionWith is called from the inventory refresh every few seconds. Caching
// by binary path and fingerprint keeps the daemon from spawning a version
// command (and a console window) for every unchanged agent.
var agentVersionCache = struct {
	sync.Mutex
	entries map[string]versionCacheEntry
}{entries: make(map[string]versionCacheEntry)}

const versionCacheLimit = 256

type versionCacheEntry struct {
	modTime time.Time
	size    int64
	version string
}

// newVersionCommand is the single place that builds a version probe, so the
// hidden-window flags are covered by TestVersionCommandUsesHiddenWindow.
func newVersionCommand(ctx context.Context, path string, args []string) (*exec.Cmd, error) {
	name, argv, err := commandFor(path, args)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, name, argv...)
	hideProcessWindow(cmd)
	return cmd, nil
}

func runVersion(path string, args []string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd, err := newVersionCommand(ctx, path, args)
	if err != nil {
		return "unknown"
	}
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "unknown"
	}
	line := strings.TrimSpace(string(out))
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	if line == "" {
		return "unknown"
	}
	if len(line) > 80 {
		line = line[:80]
	}
	return line
}
