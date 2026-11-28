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

// CopilotAdapter discovers GitHub Copilot CLI sessions. The CLI keeps one
// event log per session under ~/.copilot/session-state/<session-id>/events.jsonl
// and resumes with `copilot --resume=<id>`. The event schema is best effort:
// unknown event types are skipped and never break indexing.
type CopilotAdapter struct {
	bin   string
	root  string
	cache metadataCache
}

func NewCopilotAdapter(bin string) *CopilotAdapter {
	home := strings.TrimSpace(os.Getenv("COPILOT_HOME"))
	if home == "" {
		base, _ := os.UserHomeDir()
		home = filepath.Join(base, ".copilot")
	}
	return &CopilotAdapter{bin: bin, root: filepath.Join(home, "session-state")}
}

func (a *CopilotAdapter) Name() string { return "copilot" }

func (a *CopilotAdapter) WatchPaths() []string { return []string{a.root} }

func (a *CopilotAdapter) Detect(context.Context) (protocol.AgentInfo, error) {
	if a.bin == "" {
		if !a.storeExists() {
			return protocol.AgentInfo{Name: "copilot", Version: "unknown", Supported: false, Capabilities: []string{"terminal"}}, os.ErrNotExist
		}
		return protocol.AgentInfo{
			Name: "copilot", Version: "unknown", Supported: false,
			Capabilities: []string{"discovery", "transcript"},
		}, nil
	}
	return detectInfoVersion("copilot", a.bin, []string{"version"})
}

func (a *CopilotAdapter) storeExists() bool {
	st, err := os.Stat(a.root)
	return err == nil && st.IsDir()
}

// files returns the event log of every session directory.
func (a *CopilotAdapter) files() []string {
	entries, err := os.ReadDir(a.root)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(a.root, entry.Name(), "events.jsonl")
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			out = append(out, path)
		}
	}
	return out
}

type copilotEvent struct {
	Type      string         `json:"type"`
	Timestamp string         `json:"timestamp"`
	Data      map[string]any `json:"data"`
}

func copilotCwd(data map[string]any) string {
	if cwd := stringFromMap(data, "cwd", "workingDirectory", "working_directory"); cwd != "" {
		return cwd
	}
	for _, key := range []string{"context", "workspace"} {
		if nested, ok := data[key].(map[string]any); ok {
			if cwd := stringFromMap(nested, "cwd", "path", "workingDirectory"); cwd != "" {
				return cwd
			}
		}
	}
	return ""
}

func (a *CopilotAdapter) read(path string) (protocol.Session, []protocol.Message, error) {
	st, err := os.Stat(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	s := protocol.Session{
		Agent: "copilot", State: protocol.StateIdle,
		NativeID: filepath.Base(filepath.Dir(path)),
	}
	var messages []protocol.Message
	var created, updated time.Time
	var title string
	err = eachJSONLine(path, func(line []byte) error {
		var event copilotEvent
		if json.Unmarshal(line, &event) != nil {
			return nil
		}
		kind := strings.ToLower(event.Type)
		if t := parseTime(event.Timestamp); !t.IsZero() {
			if created.IsZero() {
				created = t
			}
			updated = t
		}
		if event.Data == nil {
			return nil
		}
		if strings.HasPrefix(kind, "session.") {
			if id := stringFromMap(event.Data, "sessionId", "session_id", "id"); id != "" {
				s.NativeID = id
			}
			if cwd := copilotCwd(event.Data); cwd != "" {
				s.Cwd = cwd
			}
			if name := stringFromMap(event.Data, "name", "summary", "title"); name != "" {
				title = name
			}
			return nil
		}
		if strings.Contains(kind, "delta") {
			// Deltas precede the completed message that is also persisted.
			return nil
		}
		text := flattenContent(event.Data["content"])
		if text == "" {
			text = flattenContent(event.Data["message"])
		}
		if text == "" {
			text = flattenContent(event.Data["text"])
		}
		if text == "" {
			return nil
		}
		switch {
		case strings.HasPrefix(kind, "user") && strings.Contains(kind, "message"):
			messages = append(messages, protocol.Message{Role: "user", Kind: "text", Text: text, Timestamp: updated})
		case strings.HasPrefix(kind, "assistant") && strings.Contains(kind, "reasoning"):
			messages = append(messages, protocol.Message{Role: "assistant", Kind: "reasoning", Text: text, Timestamp: updated})
		case strings.HasPrefix(kind, "assistant") && strings.Contains(kind, "message"):
			messages = append(messages, protocol.Message{Role: "assistant", Kind: "text", Text: text, Timestamp: updated})
		}
		return nil
	})
	if err != nil {
		return protocol.Session{}, nil, err
	}
	if s.Cwd == "" {
		s.Cwd = homeDir()
		s.Warning = "Copilot CLI stores only the session event log; verify the working directory before resuming"
	}
	if title != "" {
		s.Title = usableTitle(title)
	}
	if s.Title == "" {
		for _, m := range messages {
			if m.Role == "user" && m.Kind == "text" {
				s.Title = cleanTitle(m.Text)
				break
			}
		}
	}
	if s.Title == "" {
		s.Title = "Copilot session"
	}
	for _, m := range messages {
		if m.Kind == "text" && (m.Role == "user" || m.Role == "assistant") {
			s.MessageCount++
		}
	}
	s.CreatedAt, s.UpdatedAt = created, updated
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = st.ModTime().UTC()
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = s.UpdatedAt
	}
	return s, messages, nil
}

func (a *CopilotAdapter) ListSessions(ctx context.Context) ([]protocol.Session, error) {
	var out []protocol.Session
	for _, path := range a.files() {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if cached, ok := a.cache.get(path, st.ModTime(), st.Size()); ok {
			out = append(out, cached)
			continue
		}
		s, _, err := a.read(path)
		if err == nil {
			a.cache.put(path, st.ModTime(), st.Size(), s)
			out = append(out, s)
		}
	}
	return out, nil
}

func (a *CopilotAdapter) resolve(nativeID string) (protocol.Session, []protocol.Message, error) {
	for _, path := range a.files() {
		s, messages, err := a.read(path)
		if err == nil && s.NativeID == nativeID {
			return s, messages, nil
		}
	}
	return protocol.Session{}, nil, fmt.Errorf("copilot session %s not found", nativeID)
}

func (a *CopilotAdapter) Transcript(ctx context.Context, nativeID string, offset, limit int) (protocol.Transcript, error) {
	_, messages, err := a.resolve(nativeID)
	if err != nil {
		return protocol.Transcript{}, err
	}
	return pageMessages(messages, offset, limit)
}

func (a *CopilotAdapter) Search(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error) {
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
				NativeID: s.NativeID, Agent: "copilot", Title: s.Title,
				Snippet: searchSnippet(m.Text, query), At: s.UpdatedAt,
			})
			break
		}
	}
	return hits, nil
}

func (a *CopilotAdapter) BuildCommand(action Action) (Command, error) {
	var args []string
	switch action.Kind {
	case protocol.ActionResume, "":
		if action.NativeID == "" {
			return Command{}, fmt.Errorf("native session id is required")
		}
		args = []string{"--resume=" + action.NativeID}
	case protocol.ActionNew:
	case protocol.ActionFork:
		return Command{}, fmt.Errorf("copilot does not expose a documented fork command")
	default:
		return Command{}, fmt.Errorf("unsupported action %q", action.Kind)
	}
	path, argv, err := commandFor(a.bin, args)
	if err != nil {
		return Command{}, err
	}
	return Command{Path: path, Args: argv, Cwd: action.Cwd}, nil
}
