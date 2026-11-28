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

// QwenAdapter discovers Qwen Code sessions. Qwen Code is a Gemini CLI fork and
// writes one JSONL transcript per session under
// <QWEN_HOME>/projects/<encoded-cwd>/chats/<session-id>.jsonl. Older builds
// used <QWEN_HOME>/tmp/<project-hash>/chats; both roots are scanned.
type QwenAdapter struct {
	bin   string
	root  string
	roots []string
	cache metadataCache
}

func NewQwenAdapter(bin string) *QwenAdapter {
	base := strings.TrimSpace(os.Getenv("QWEN_HOME"))
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".qwen")
	}
	return &QwenAdapter{
		bin:   bin,
		root:  filepath.Join(base, "projects"),
		roots: []string{filepath.Join(base, "projects"), filepath.Join(base, "tmp")},
	}
}

func (a *QwenAdapter) Name() string { return "qwen" }

func (a *QwenAdapter) WatchPaths() []string {
	if len(a.roots) > 0 {
		return a.roots
	}
	return []string{a.root}
}

func (a *QwenAdapter) Detect(context.Context) (protocol.AgentInfo, error) {
	if a.bin == "" {
		if !a.storeExists() {
			return protocol.AgentInfo{Name: "qwen", Version: "unknown", Supported: false, Capabilities: []string{"terminal"}}, os.ErrNotExist
		}
		return protocol.AgentInfo{
			Name: "qwen", Version: "unknown", Supported: false,
			Capabilities: []string{"discovery", "transcript"},
		}, nil
	}
	return detectInfo("qwen", a.bin)
}

func (a *QwenAdapter) storeExists() bool {
	for _, root := range a.WatchPaths() {
		if st, err := os.Stat(root); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

func (a *QwenAdapter) files() []string {
	var out []string
	for _, root := range a.WatchPaths() {
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, ".jsonl") && strings.Contains(path, string(filepath.Separator)+"chats"+string(filepath.Separator)) {
				out = append(out, path)
			}
			return nil
		})
	}
	return out
}

type qwenRecord struct {
	UUID       string `json:"uuid"`
	ParentUUID string `json:"parentUuid"`
	Type       string `json:"type"`
	Subtype    string `json:"subtype"`
	SessionID  string `json:"sessionId"`
	Timestamp  string `json:"timestamp"`
	Cwd        string `json:"cwd"`
	GitBranch  string `json:"gitBranch"`
	Message    *struct {
		Role  string            `json:"role"`
		Parts []json.RawMessage `json:"parts"`
	} `json:"message"`
	SystemPayload *struct {
		CustomTitle string `json:"customTitle"`
	} `json:"systemPayload"`
}

// qwenActiveRecords follows the parentUuid chain from the last record so
// messages rewound onto a dead branch are not replayed. Records without UUIDs
// (legacy or partial writes) are kept.
func qwenActiveRecords(records []qwenRecord) []qwenRecord {
	last := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].UUID != "" {
			last = i
			break
		}
	}
	if last < 0 {
		return records
	}
	byUUID := make(map[string]qwenRecord, len(records))
	for _, record := range records {
		if record.UUID != "" {
			byUUID[record.UUID] = record
		}
	}
	onPath := make(map[string]bool, len(records))
	current := records[last]
	for current.UUID != "" {
		if onPath[current.UUID] {
			break
		}
		onPath[current.UUID] = true
		parent, ok := byUUID[current.ParentUUID]
		if !ok {
			break
		}
		current = parent
	}
	out := make([]qwenRecord, 0, len(onPath))
	for _, record := range records {
		if record.UUID == "" || onPath[record.UUID] {
			out = append(out, record)
		}
	}
	return out
}

type qwenPart struct {
	Text         string `json:"text"`
	Thought      bool   `json:"thought"`
	FunctionCall *struct {
		Name string `json:"name"`
		Args any    `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		Name     string `json:"name"`
		Response any    `json:"response"`
	} `json:"functionResponse"`
}

// read parses one transcript. The latest custom title wins because Qwen
// re-anchors it at the end of long sessions.
func (a *QwenAdapter) read(path string) (protocol.Session, []protocol.Message, error) {
	st, err := os.Stat(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	s := protocol.Session{
		Agent: "qwen", State: protocol.StateIdle,
		NativeID: strings.TrimSuffix(filepath.Base(path), ".jsonl"),
		Title:    filepath.Base(filepath.Dir(filepath.Dir(path))),
	}
	var messages []protocol.Message
	var created, updated time.Time
	var title string
	var records []qwenRecord
	err = eachJSONLine(path, func(line []byte) error {
		var rec qwenRecord
		if json.Unmarshal(line, &rec) != nil {
			return nil
		}
		records = append(records, rec)
		return nil
	})
	if err != nil {
		return protocol.Session{}, nil, err
	}
	for _, rec := range qwenActiveRecords(records) {
		if rec.SessionID != "" {
			s.NativeID = rec.SessionID
		}
		if rec.Cwd != "" {
			s.Cwd = rec.Cwd
		}
		if rec.GitBranch != "" {
			s.GitBranch = rec.GitBranch
		}
		if t := parseTime(rec.Timestamp); !t.IsZero() {
			if created.IsZero() {
				created = t
			}
			updated = t
		}
		if rec.SystemPayload != nil && rec.SystemPayload.CustomTitle != "" {
			title = rec.SystemPayload.CustomTitle
		}
		if rec.Message == nil {
			continue
		}
		role := rec.Message.Role
		if role == "model" {
			role = "assistant"
		}
		if role != "user" && role != "assistant" {
			continue
		}
		s.MessageCount++
		for _, raw := range rec.Message.Parts {
			var part qwenPart
			if json.Unmarshal(raw, &part) != nil {
				continue
			}
			if part.FunctionCall != nil {
				input, _ := json.Marshal(part.FunctionCall.Args)
				messages = append(messages, protocol.Message{
					Role: "assistant", Kind: "tool_call", ToolName: part.FunctionCall.Name,
					ToolInput: string(input), Timestamp: updated,
				})
				continue
			}
			text := strings.TrimSpace(part.Text)
			if text == "" {
				continue
			}
			if part.Thought {
				messages = append(messages, protocol.Message{Role: "assistant", Kind: "reasoning", Text: text, Timestamp: updated})
				continue
			}
			messages = append(messages, protocol.Message{Role: role, Kind: "text", Text: text, Timestamp: updated})
		}
	}
	if s.Cwd == "" {
		s.Cwd = homeDir()
		s.Warning = "Qwen stores chats per project hash; verify the working directory before resuming"
	}
	if title != "" {
		s.Title = usableTitle(title)
	} else {
		for _, m := range messages {
			if m.Role == "user" && m.Kind == "text" {
				s.Title = cleanTitle(m.Text)
				break
			}
		}
	}
	if s.Title == "" {
		s.Title = "Qwen session"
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

func (a *QwenAdapter) ListSessions(ctx context.Context) ([]protocol.Session, error) {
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

func (a *QwenAdapter) resolve(nativeID string) (protocol.Session, []protocol.Message, error) {
	for _, path := range a.files() {
		s, messages, err := a.read(path)
		if err == nil && s.NativeID == nativeID {
			return s, messages, nil
		}
	}
	return protocol.Session{}, nil, fmt.Errorf("qwen session %s not found", nativeID)
}

func (a *QwenAdapter) Transcript(ctx context.Context, nativeID string, offset, limit int) (protocol.Transcript, error) {
	_, messages, err := a.resolve(nativeID)
	if err != nil {
		return protocol.Transcript{}, err
	}
	return pageMessages(messages, offset, limit)
}

func (a *QwenAdapter) Search(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error) {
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
				NativeID: s.NativeID, Agent: "qwen", Title: s.Title,
				Snippet: searchSnippet(m.Text, query), At: s.UpdatedAt,
			})
			break
		}
	}
	return hits, nil
}

func (a *QwenAdapter) BuildCommand(action Action) (Command, error) {
	var args []string
	switch action.Kind {
	case protocol.ActionResume, "":
		if action.NativeID == "" {
			return Command{}, fmt.Errorf("native session id is required")
		}
		args = []string{"--resume", action.NativeID}
	case protocol.ActionNew:
	case protocol.ActionFork:
		if action.NativeID == "" {
			return Command{}, fmt.Errorf("native session id is required")
		}
		args = []string{"--resume", action.NativeID, "--fork-session"}
	default:
		return Command{}, fmt.Errorf("unsupported action %q", action.Kind)
	}
	path, argv, err := commandFor(a.bin, args)
	if err != nil {
		return Command{}, err
	}
	return Command{Path: path, Args: argv, Cwd: action.Cwd}, nil
}
