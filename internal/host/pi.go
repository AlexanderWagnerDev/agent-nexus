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

// PiAdapter discovers pi sessions. pi appends one JSONL file per session under
// ~/.pi/agent/sessions/<encoded-cwd>/, beginning with a session header and then
// tree-linked message entries. Unreadable or unknown entries are skipped.
type PiAdapter struct {
	bin   string
	root  string
	cache metadataCache
}

func NewPiAdapter(bin string) *PiAdapter {
	root := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR"))
	if root == "" {
		home, _ := os.UserHomeDir()
		root = filepath.Join(home, ".pi", "agent", "sessions")
	}
	return &PiAdapter{bin: bin, root: root}
}

func (a *PiAdapter) Name() string { return "pi" }

func (a *PiAdapter) WatchPaths() []string { return []string{a.root} }

func (a *PiAdapter) Detect(context.Context) (protocol.AgentInfo, error) {
	if a.bin == "" {
		if !a.storeExists() {
			return protocol.AgentInfo{Name: "pi", Version: "unknown", Supported: false, Capabilities: []string{"terminal"}}, os.ErrNotExist
		}
		return protocol.AgentInfo{
			Name: "pi", Version: "unknown", Supported: false,
			Capabilities: []string{"discovery", "transcript"},
		}, nil
	}
	return detectInfo("pi", a.bin)
}

func (a *PiAdapter) storeExists() bool {
	st, err := os.Stat(a.root)
	return err == nil && st.IsDir()
}

func (a *PiAdapter) files() []string {
	var out []string
	_ = filepath.WalkDir(a.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".jsonl") {
			out = append(out, path)
		}
		return nil
	})
	return out
}

type piEntry struct {
	Type          string `json:"type"`
	ID            string `json:"id"`
	ParentID      string `json:"parentId"`
	Timestamp     string `json:"timestamp"`
	Cwd           string `json:"cwd"`
	Name          string `json:"name"`
	ParentSession string `json:"parentSession"`
	Message       *struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolName   string          `json:"toolName"`
		ToolCallID string          `json:"toolCallId"`
		Timestamp  int64           `json:"timestamp"`
	} `json:"message"`
}

type piBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Arguments json.RawMessage `json:"arguments"`
}

func piParts(raw json.RawMessage) []piBlock {
	if len(raw) == 0 {
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []piBlock{{Type: "text", Text: text}}
	}
	var blocks []piBlock
	if json.Unmarshal(raw, &blocks) == nil {
		return blocks
	}
	return nil
}

// piActiveBranch returns the entries on the tree path that ends at the last
// written entry. Abandoned branches stay on disk but are not the conversation.
func piActiveBranch(entries []piEntry) []piEntry {
	if len(entries) == 0 {
		return nil
	}
	byID := make(map[string]piEntry, len(entries))
	for _, entry := range entries {
		if entry.ID != "" {
			byID[entry.ID] = entry
		}
	}
	onPath := make(map[string]bool, len(entries))
	for current := entries[len(entries)-1]; current.ID != ""; {
		if onPath[current.ID] {
			break
		}
		onPath[current.ID] = true
		parent, ok := byID[current.ParentID]
		if !ok {
			break
		}
		current = parent
	}
	if len(onPath) == 0 {
		return entries
	}
	out := make([]piEntry, 0, len(onPath))
	for _, entry := range entries {
		if entry.ID == "" || onPath[entry.ID] {
			out = append(out, entry)
		}
	}
	return out
}

func (a *PiAdapter) read(path string) (protocol.Session, []protocol.Message, error) {
	st, err := os.Stat(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	s := protocol.Session{
		Agent: "pi", State: protocol.StateIdle,
		NativeID: piNativeID(path),
	}
	var entries []piEntry
	var created time.Time
	err = eachJSONLine(path, func(line []byte) error {
		var entry piEntry
		if json.Unmarshal(line, &entry) != nil {
			return nil
		}
		if entry.Type == "session" {
			if entry.ID != "" {
				s.NativeID = entry.ID
			}
			if entry.Cwd != "" {
				s.Cwd = entry.Cwd
			}
			if entry.ParentSession != "" {
				s.ForkedFromNativeID = piNativeID(entry.ParentSession)
			}
			if t := parseTime(entry.Timestamp); !t.IsZero() {
				created = t
			}
			return nil
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return protocol.Session{}, nil, err
	}
	// Sessions are a tree; only the active branch is the conversation.
	var messages []protocol.Message
	var updated time.Time
	var title string
	for _, entry := range piActiveBranch(entries) {
		if t := parseTime(entry.Timestamp); !t.IsZero() {
			if created.IsZero() {
				created = t
			}
			updated = t
		}
		if entry.Type == "session_info" && entry.Name != "" {
			title = entry.Name
			continue
		}
		if entry.Message == nil || entry.Type != "message" {
			continue
		}
		role := entry.Message.Role
		ts := updated
		if entry.Message.Timestamp > 0 {
			ts = time.UnixMilli(entry.Message.Timestamp).UTC()
		}
		if role == "toolResult" {
			messages = append(messages, protocol.Message{
				Role: "tool", Kind: "tool_result", ToolName: entry.Message.ToolName,
				ToolCallID: entry.Message.ToolCallID, Text: flattenContent(entry.Message.Content), Timestamp: ts,
			})
			continue
		}
		for _, block := range piParts(entry.Message.Content) {
			switch block.Type {
			case "text":
				if block.Text != "" {
					messages = append(messages, protocol.Message{Role: role, Kind: "text", Text: block.Text, Timestamp: ts})
				}
			case "thinking":
				if block.Thinking != "" {
					messages = append(messages, protocol.Message{Role: "assistant", Kind: "reasoning", Text: block.Thinking, Timestamp: ts})
				}
			case "toolCall":
				input, _ := json.Marshal(block.Arguments)
				messages = append(messages, protocol.Message{
					Role: "assistant", Kind: "tool_call", ToolName: block.Name,
					ToolCallID: block.ID, ToolInput: string(input), Timestamp: ts,
				})
			}
		}
	}
	if s.Cwd == "" {
		s.Cwd = homeDir()
		s.Warning = "pi stores sessions per encoded working directory; verify the path before resuming"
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
		s.Title = "pi session"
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

// piNativeID falls back to the "<timestamp>_<session-id>" filename when a file
// has no session header.
func piNativeID(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if i := strings.Index(name, "_"); i >= 0 && i+1 < len(name) {
		return name[i+1:]
	}
	return name
}

func (a *PiAdapter) ListSessions(ctx context.Context) ([]protocol.Session, error) {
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

func (a *PiAdapter) resolve(nativeID string) (protocol.Session, []protocol.Message, error) {
	for _, path := range a.files() {
		s, messages, err := a.read(path)
		if err == nil && s.NativeID == nativeID {
			return s, messages, nil
		}
	}
	return protocol.Session{}, nil, fmt.Errorf("pi session %s not found", nativeID)
}

func (a *PiAdapter) Transcript(ctx context.Context, nativeID string, offset, limit int) (protocol.Transcript, error) {
	_, messages, err := a.resolve(nativeID)
	if err != nil {
		return protocol.Transcript{}, err
	}
	return pageMessages(messages, offset, limit)
}

func (a *PiAdapter) Search(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error) {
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
				NativeID: s.NativeID, Agent: "pi", Title: s.Title,
				Snippet: searchSnippet(m.Text, query), At: s.UpdatedAt,
			})
			break
		}
	}
	return hits, nil
}

func (a *PiAdapter) BuildCommand(action Action) (Command, error) {
	var args []string
	switch action.Kind {
	case protocol.ActionResume, "":
		if action.NativeID == "" {
			return Command{}, fmt.Errorf("native session id is required")
		}
		args = []string{"--session", action.NativeID}
	case protocol.ActionNew:
	case protocol.ActionFork:
		if action.NativeID == "" {
			return Command{}, fmt.Errorf("native session id is required")
		}
		args = []string{"--fork", action.NativeID}
	default:
		return Command{}, fmt.Errorf("unsupported action %q", action.Kind)
	}
	path, argv, err := commandFor(a.bin, args)
	if err != nil {
		return Command{}, err
	}
	return Command{Path: path, Args: argv, Cwd: action.Cwd}, nil
}
