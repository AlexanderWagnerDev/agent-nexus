package host

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

// KimiAdapter discovers Kimi Code CLI sessions. Each session is a directory
// under $KIMI_CODE_HOME/sessions/<workspace>/<session-id>/ with state.json
// metadata and agents/main/wire.jsonl, the append-only agent event journal.
type KimiAdapter struct {
	bin   string
	root  string
	cache metadataCache
}

func NewKimiAdapter(bin string) *KimiAdapter {
	home := strings.TrimSpace(os.Getenv("KIMI_CODE_HOME"))
	if home == "" {
		home = filepath.Join(homeDir(), ".kimi-code")
	}
	return &KimiAdapter{bin: bin, root: filepath.Join(home, "sessions")}
}

func (a *KimiAdapter) Name() string { return "kimi" }

func (a *KimiAdapter) WatchPaths() []string { return []string{a.root} }

func (a *KimiAdapter) Detect(context.Context) (protocol.AgentInfo, error) {
	if a.bin == "" {
		if !a.storeExists() {
			return protocol.AgentInfo{Name: "kimi", Version: "unknown", Supported: false, Capabilities: []string{"terminal"}}, os.ErrNotExist
		}
		return protocol.AgentInfo{
			Name: "kimi", Version: "unknown", Supported: false,
			Capabilities: []string{"discovery", "transcript"},
		}, nil
	}
	return detectInfo("kimi", a.bin)
}

func (a *KimiAdapter) storeExists() bool {
	st, err := os.Stat(a.root)
	return err == nil && st.IsDir()
}

// files returns the main agent's wire.jsonl per session; subagent journals are
// not top-level sessions.
func (a *KimiAdapter) files() []string {
	var out []string
	_ = filepath.WalkDir(a.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if d.Name() != "wire.jsonl" {
			return nil
		}
		if filepath.Base(filepath.Dir(path)) != "main" || filepath.Base(filepath.Dir(filepath.Dir(path))) != "agents" {
			return nil
		}
		out = append(out, path)
		return nil
	})
	return out
}

type kimiState struct {
	CreatedAt  string `json:"createdAt"`
	UpdatedAt  string `json:"updatedAt"`
	Title      string `json:"title"`
	LastPrompt string `json:"lastPrompt"`
}

type kimiPart struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Think string `json:"think"`
}

type kimiToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type kimiMessage struct {
	Role       string         `json:"role"`
	Content    []kimiPart     `json:"content"`
	ToolCalls  []kimiToolCall `json:"toolCalls"`
	ToolCallID string         `json:"toolCallId"`
	IsError    bool           `json:"isError"`
	Origin     *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
}

type kimiLoopEvent struct {
	Type       string    `json:"type"`
	Part       *kimiPart `json:"part"`
	ToolCallID string    `json:"toolCallId"`
	Name       string    `json:"name"`
	Args       any       `json:"args"`
	ArgsRaw    string    `json:"argsRaw"`
	Result     *struct {
		Output  any  `json:"output"`
		IsError bool `json:"isError"`
	} `json:"result"`
}

type kimiRecord struct {
	Type    string         `json:"type"`
	Time    int64          `json:"time"`
	Cwd     string         `json:"cwd"`
	Title   string         `json:"title"`
	Message *kimiMessage   `json:"message"`
	Event   *kimiLoopEvent `json:"event"`
}

// read parses state.json and the main agent's wire journal. The journal stores
// assembled context messages; transient loop events are folded only when a
// build never wrote an assembled assistant message.
func (a *KimiAdapter) read(path string) (protocol.Session, []protocol.Message, error) {
	st, err := os.Stat(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	sessionDir := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	s := protocol.Session{
		Agent: "kimi", State: protocol.StateIdle,
		NativeID: filepath.Base(sessionDir),
	}
	var state kimiState
	if data, err := os.ReadFile(filepath.Join(sessionDir, "state.json")); err == nil {
		_ = json.Unmarshal(data, &state)
	}
	if state.Title != "" {
		s.Title = usableTitle(state.Title)
	}
	if created := parseTime(state.CreatedAt); !created.IsZero() {
		s.CreatedAt = created
	}
	if updated := parseTime(state.UpdatedAt); !updated.IsZero() {
		s.UpdatedAt = updated
	}

	var messages []protocol.Message
	var fallback []bool
	appendMessage := func(msg protocol.Message, loopEvent bool) {
		messages = append(messages, msg)
		fallback = append(fallback, loopEvent)
	}
	var created, updated time.Time
	var firstPrompt string
	assistantSeen := false
	err = eachJSONLine(path, func(line []byte) error {
		var rec kimiRecord
		if json.Unmarshal(line, &rec) != nil {
			return nil
		}
		if t := timeFromMillis(rec.Time); !t.IsZero() {
			if created.IsZero() {
				created = t
			}
			updated = t
		}
		switch rec.Type {
		case "metadata":
			// created_at is only a fallback for state.json.
		case "config.update":
			if rec.Cwd != "" {
				s.Cwd = rec.Cwd
			}
		case "context.append_message":
			if rec.Message == nil {
				return nil
			}
			msg := rec.Message
			ts := timeFromMillis(rec.Time)
			role := normalizeKimiRole(msg.Role)
			if role == "" {
				return nil
			}
			if role == "assistant" {
				assistantSeen = true
			}
			if role == "user" && (msg.Origin == nil || msg.Origin.Kind == "user") && firstPrompt == "" {
				firstPrompt = kimiText(msg.Content)
			}
			if role == "tool" {
				text := kimiText(msg.Content)
				if text != "" {
					appendMessage(protocol.Message{
						Role: "tool", Kind: "tool_result", ToolCallID: msg.ToolCallID, Text: text, Timestamp: ts,
					}, false)
				}
				return nil
			}
			for _, part := range msg.Content {
				switch part.Type {
				case "text":
					if text := strings.TrimSpace(part.Text); text != "" {
						appendMessage(protocol.Message{Role: role, Kind: "text", Text: text, Timestamp: ts}, false)
					}
				case "think":
					if text := strings.TrimSpace(part.Think); text != "" {
						appendMessage(protocol.Message{Role: "assistant", Kind: "reasoning", Text: text, Timestamp: ts}, false)
					}
				}
			}
			for _, call := range msg.ToolCalls {
				appendMessage(protocol.Message{
					Role: "assistant", Kind: "tool_call", ToolName: call.Name,
					ToolCallID: call.ID, ToolInput: call.Arguments, Timestamp: ts,
				}, false)
			}
		case "context.append_loop_event":
			if rec.Event == nil || assistantSeen {
				return nil
			}
			ts := timeFromMillis(rec.Time)
			switch rec.Event.Type {
			case "content.part":
				if rec.Event.Part == nil {
					return nil
				}
				if text := strings.TrimSpace(rec.Event.Part.Text); text != "" {
					appendMessage(protocol.Message{Role: "assistant", Kind: "text", Text: text, Timestamp: ts}, true)
				}
				if text := strings.TrimSpace(rec.Event.Part.Think); text != "" {
					appendMessage(protocol.Message{Role: "assistant", Kind: "reasoning", Text: text, Timestamp: ts}, true)
				}
			case "tool.call":
				input := rec.Event.ArgsRaw
				if input == "" && rec.Event.Args != nil {
					raw, _ := json.Marshal(rec.Event.Args)
					input = string(raw)
				}
				appendMessage(protocol.Message{
					Role: "assistant", Kind: "tool_call", ToolName: rec.Event.Name,
					ToolCallID: rec.Event.ToolCallID, ToolInput: input, Timestamp: ts,
				}, true)
			case "tool.result":
				if rec.Event.Result != nil {
					appendMessage(protocol.Message{
						Role: "tool", Kind: "tool_result", ToolCallID: rec.Event.ToolCallID,
						Text: flattenContent(rec.Event.Result.Output), Timestamp: ts,
					}, true)
				}
			}
		}
		return nil
	})
	if err != nil {
		return protocol.Session{}, nil, err
	}
	if assistantSeen {
		kept := messages[:0]
		for i, msg := range messages {
			if !fallback[i] {
				kept = append(kept, msg)
			}
		}
		messages = kept
	}
	if s.Cwd == "" {
		s.Cwd = homeDir()
		s.Warning = "Kimi Code stores sessions per workspace; verify the working directory before resuming"
	}
	if s.Title == "" {
		s.Title = usableTitle(state.LastPrompt)
	}
	if s.Title == "" && firstPrompt != "" {
		s.Title = cleanTitle(firstPrompt)
	}
	if s.Title == "" {
		s.Title = "Kimi session"
	}
	for _, m := range messages {
		if m.Kind == "text" && (m.Role == "user" || m.Role == "assistant") {
			s.MessageCount++
		}
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = created
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = updated
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = st.ModTime().UTC()
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = s.UpdatedAt
	}
	return s, messages, nil
}

func normalizeKimiRole(role string) string {
	switch role {
	case "user", "assistant", "system", "tool":
		return role
	}
	return ""
}

func kimiText(parts []kimiPart) string {
	var texts []string
	for _, part := range parts {
		if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func timeFromMillis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// kimiCacheStamp includes state.json because it can change the title or the
// timestamps without touching the journal.
func kimiCacheStamp(path string) (time.Time, int64) {
	statePath := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(path))), "state.json")
	var mod time.Time
	var size int64
	for _, p := range []string{path, statePath} {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if st.ModTime().After(mod) {
			mod = st.ModTime()
		}
		size += st.Size()
	}
	return mod, size
}

func (a *KimiAdapter) ListSessions(ctx context.Context) ([]protocol.Session, error) {
	var out []protocol.Session
	for _, path := range a.files() {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		mod, size := kimiCacheStamp(path)
		if cached, ok := a.cache.get(path, mod, size); ok {
			out = append(out, cached)
			continue
		}
		s, _, err := a.read(path)
		if err == nil {
			a.cache.put(path, mod, size, s)
			out = append(out, s)
		}
	}
	return out, nil
}

func (a *KimiAdapter) resolve(nativeID string) (protocol.Session, []protocol.Message, error) {
	path := filepath.Join(a.root, "*", nativeID, "agents", "main", "wire.jsonl")
	matches, _ := filepath.Glob(path)
	for _, match := range matches {
		s, messages, err := a.read(match)
		if err == nil && s.NativeID == nativeID {
			return s, messages, nil
		}
	}
	return protocol.Session{}, nil, fmt.Errorf("kimi session %s not found", nativeID)
}

func (a *KimiAdapter) Transcript(ctx context.Context, nativeID string, offset, limit int) (protocol.Transcript, error) {
	_, messages, err := a.resolve(nativeID)
	if err != nil {
		return protocol.Transcript{}, err
	}
	return pageMessages(messages, offset, limit)
}

func (a *KimiAdapter) Search(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error) {
	if limit <= 0 {
		limit = 50
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil, nil
	}
	var hits []protocol.SearchHit
	for _, path := range a.files() {
		if ctx.Err() != nil {
			return hits, ctx.Err()
		}
		if len(hits) >= limit {
			break
		}
		s, messages, err := a.read(path)
		if err != nil {
			continue
		}
		for _, m := range messages {
			if m.Kind != "text" || !strings.Contains(strings.ToLower(m.Text), q) {
				continue
			}
			hits = append(hits, protocol.SearchHit{
				NativeID: s.NativeID, Agent: "kimi", Title: s.Title,
				Snippet: searchSnippet(m.Text, query), At: s.UpdatedAt,
			})
			break
		}
	}
	return hits, nil
}

func (a *KimiAdapter) BuildCommand(action Action) (Command, error) {
	var args []string
	switch action.Kind {
	case protocol.ActionResume, "":
		if action.NativeID == "" {
			return Command{}, fmt.Errorf("native session id is required")
		}
		args = []string{"--session", action.NativeID}
	case protocol.ActionNew:
	case protocol.ActionFork:
		return Command{}, fmt.Errorf("kimi does not expose a documented terminal fork command")
	default:
		return Command{}, fmt.Errorf("unsupported action %q", action.Kind)
	}
	path, argv, err := commandFor(a.bin, args)
	if err != nil {
		return Command{}, err
	}
	return Command{Path: path, Args: argv, Cwd: action.Cwd}, nil
}
