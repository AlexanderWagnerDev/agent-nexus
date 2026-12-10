package host

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

// DSHAdapter discovers DeepSeek Harness sessions. Each session is a directory
// under $DSH_HOME/sessions/<workspace>/<session-id>/ with a session.v4.jsonl
// event journal (Zstandard-framed by default) and a projection cache beside it
// under storages/session_projcache. Harness has no documented terminal resume;
// sessions continue through the Web UI or the ACP profile in structured mode.
type DSHAdapter struct {
	bin      string
	root     string
	storages string
	cache    metadataCache
}

func NewDSHAdapter(bin string) *DSHAdapter {
	home := strings.TrimSpace(os.Getenv("DSH_HOME"))
	if home == "" {
		home = filepath.Join(homeDir(), ".dsh")
	}
	return &DSHAdapter{
		bin:      bin,
		root:     filepath.Join(home, "sessions"),
		storages: filepath.Join(home, "storages"),
	}
}

func (a *DSHAdapter) Name() string { return "dsh" }

func (a *DSHAdapter) WatchPaths() []string { return []string{a.root} }

func (a *DSHAdapter) Detect(ctx context.Context) (protocol.AgentInfo, error) {
	if a.bin == "" {
		if !a.storeExists() {
			return protocol.AgentInfo{Name: "dsh", Version: "unknown", Supported: false, Capabilities: []string{"discovery"}}, os.ErrNotExist
		}
		return protocol.AgentInfo{
			Name: "dsh", Version: "unknown", Supported: false,
			Capabilities: []string{"discovery", "transcript"},
		}, nil
	}
	info, err := detectInfo("dsh", a.bin)
	// Harness has no terminal session resume; structured ACP is added by the
	// daemon when the dsh binary resolves.
	info.Capabilities = []string{"discovery", "transcript"}
	return info, err
}

func (a *DSHAdapter) storeExists() bool {
	st, err := os.Stat(a.root)
	return err == nil && st.IsDir()
}

func (a *DSHAdapter) files() []string {
	var out []string
	_ = filepath.WalkDir(a.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, "session") &&
			(strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zstd") || strings.HasSuffix(name, ".zst")) {
			out = append(out, path)
		}
		return nil
	})
	return out
}

type dshCache struct {
	Record struct {
		Identity struct {
			Cwd       string `json:"cwd"`
			CreatedAt int64  `json:"createdAt"`
		} `json:"identity"`
		Rows map[string]struct {
			Val json.RawMessage `json:"val"`
		} `json:"rows"`
	} `json:"record"`
}

type dshWorkspaceFile struct {
	Tables struct {
		Workspaces map[string]struct {
			Path       string   `json:"path"`
			Title      string   `json:"title"`
			SessionIDs []string `json:"sessionIds"`
		} `json:"workspaces"`
	} `json:"tables"`
}

type dshBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type dshMessage struct {
	Role       string     `json:"role"`
	Content    []dshBlock `json:"content"`
	ToolCallID string     `json:"toolCallId"`
	IsError    bool       `json:"isError"`
}

type dshRecord struct {
	Type string          `json:"type"`
	Seq  int             `json:"seq"`
	Time int64           `json:"time"`
	Data json.RawMessage `json:"data"`
	// Session header fields share the record shape.
	Version   int    `json:"version"`
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	Cwd       string `json:"cwd"`
}

// read parses one session. The first line is the immutable header; message
// events carry the assembled conversation, so tool/call request records are
// ignored to avoid duplicating the tool-call blocks on the assistant message.
func (a *DSHAdapter) read(path string) (protocol.Session, []protocol.Message, error) {
	st, err := os.Stat(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	sessionDir := filepath.Dir(path)
	nativeID := filepath.Base(sessionDir)
	s := protocol.Session{
		Agent: "dsh", State: protocol.StateIdle,
		NativeID: nativeID,
	}
	var cache dshCache
	if data, err := os.ReadFile(filepath.Join(a.storages, "session_projcache", "sessions", nativeID+".json")); err == nil {
		_ = json.Unmarshal(data, &cache)
	}
	if cache.Record.Identity.Cwd != "" {
		s.Cwd = cache.Record.Identity.Cwd
	}
	if cachedAt := timeFromMillis(cache.Record.Identity.CreatedAt); !cachedAt.IsZero() {
		s.CreatedAt = cachedAt
	}
	if title := dshCachedTitle(cache); title != "" {
		s.Title = usableTitle(title)
	}

	rc, err := openSessionFile(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	defer rc.Close()

	var messages []protocol.Message
	var title, firstPrompt, cwd string
	var created, updated time.Time
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		var rec dshRecord
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if t := timeFromMillis(rec.Time); !t.IsZero() {
			if created.IsZero() {
				created = t
			}
			updated = t
		}
		switch rec.Type {
		case "session":
			// The journal is untrusted store content and this id is later used
			// as a path component (resolve globs root/*/<id>/session*). Keep
			// only ids that validNativeID accepts; the directory name remains
			// the fallback.
			if validNativeID(rec.ID) {
				s.NativeID = rec.ID
			}
			if rec.Cwd != "" {
				cwd = rec.Cwd
			}
			if t := timeFromMillis(rec.CreatedAt); !t.IsZero() {
				created = t
			}
		case "user/message":
			var msg dshMessage
			if json.Unmarshal(rec.Data, &msg) != nil {
				continue
			}
			ts := timeFromMillis(rec.Time)
			if text := dshText(msg.Content); text != "" {
				if firstPrompt == "" {
					firstPrompt = text
				}
				messages = append(messages, protocol.Message{Role: "user", Kind: "text", Text: text, Timestamp: ts})
			}
		case "assistant/message":
			var payload struct {
				Message dshMessage `json:"message"`
			}
			if json.Unmarshal(rec.Data, &payload) != nil {
				continue
			}
			ts := timeFromMillis(rec.Time)
			for _, block := range payload.Message.Content {
				switch block.Type {
				case "text":
					if text := strings.TrimSpace(block.Text); text != "" {
						messages = append(messages, protocol.Message{Role: "assistant", Kind: "text", Text: text, Timestamp: ts})
					}
				case "reasoning":
					if text := strings.TrimSpace(block.Text); text != "" {
						messages = append(messages, protocol.Message{Role: "assistant", Kind: "reasoning", Text: text, Timestamp: ts})
					}
				case "tool-call":
					messages = append(messages, protocol.Message{
						Role: "assistant", Kind: "tool_call", ToolName: block.Name,
						ToolCallID: block.ID, ToolInput: block.Arguments, Timestamp: ts,
					})
				}
			}
		case "tool/result":
			var payload struct {
				Message dshMessage `json:"message"`
			}
			if json.Unmarshal(rec.Data, &payload) != nil {
				continue
			}
			if text := dshText(payload.Message.Content); text != "" {
				messages = append(messages, protocol.Message{
					Role: "tool", Kind: "tool_result", ToolCallID: payload.Message.ToolCallID,
					Text: text, Timestamp: timeFromMillis(rec.Time),
				})
			}
		case "session/title":
			var payload struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(rec.Data, &payload) == nil && strings.TrimSpace(payload.Title) != "" {
				title = payload.Title
			}
		case "working-directory/change":
			var payload struct {
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(rec.Data, &payload) == nil && payload.Cwd != "" {
				cwd = payload.Cwd
			}
		}
	}
	if err := sc.Err(); err != nil {
		return protocol.Session{}, nil, err
	}
	if cwd != "" {
		s.Cwd = cwd
	}
	if s.Cwd == "" {
		s.Cwd = homeDir()
		s.Warning = "DeepSeek Harness stores sessions per workspace; verify the working directory before continuing"
	}
	if title != "" {
		s.Title = usableTitle(title)
	}
	if s.Title == "" && firstPrompt != "" {
		s.Title = cleanTitle(firstPrompt)
	}
	if s.Title == "" {
		s.Title = dshWorkspaceTitle(a.storages, s.NativeID)
	}
	if s.Title == "" {
		s.Title = "DeepSeek Harness session"
	}
	for _, m := range messages {
		if m.Kind == "text" && (m.Role == "user" || m.Role == "assistant") {
			s.MessageCount++
		}
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = created
	}
	s.UpdatedAt = updated
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = st.ModTime().UTC()
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = s.UpdatedAt
	}
	return s, messages, nil
}

func dshCachedTitle(cache dshCache) string {
	row, ok := cache.Record.Rows["title"]
	if !ok || len(row.Val) == 0 {
		return ""
	}
	var title string
	if json.Unmarshal(row.Val, &title) != nil {
		return ""
	}
	return strings.TrimSpace(title)
}

// dshWorkspaceTitle reads the workspace index only when the journal has no
// generated title. The workspace title is the user-facing project name.
func dshWorkspaceTitle(storages, sessionID string) string {
	data, err := os.ReadFile(filepath.Join(storages, "workspace.json"))
	if err != nil {
		return ""
	}
	var file dshWorkspaceFile
	if json.Unmarshal(data, &file) != nil {
		return ""
	}
	for _, workspace := range file.Tables.Workspaces {
		for _, id := range workspace.SessionIDs {
			if id == sessionID && strings.TrimSpace(workspace.Title) != "" {
				return usableTitle(workspace.Title)
			}
		}
	}
	return ""
}

func dshText(blocks []dshBlock) string {
	var texts []string
	for _, block := range blocks {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// dshCacheStamp includes the projection cache and the workspace index because
// either can change the title or cwd without touching the session journal.
func (a *DSHAdapter) dshCacheStamp(path string) (time.Time, int64) {
	nativeID := filepath.Base(filepath.Dir(path))
	var mod time.Time
	var size int64
	for _, p := range []string{
		path,
		filepath.Join(a.storages, "session_projcache", "sessions", nativeID+".json"),
		filepath.Join(a.storages, "workspace.json"),
	} {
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

func (a *DSHAdapter) ListSessions(ctx context.Context) ([]protocol.Session, error) {
	var out []protocol.Session
	for _, path := range a.files() {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		mod, size := a.dshCacheStamp(path)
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

func (a *DSHAdapter) resolve(nativeID string) (protocol.Session, []protocol.Message, error) {
	matches, _ := filepath.Glob(filepath.Join(a.root, "*", nativeID, "session*"))
	for _, match := range matches {
		s, messages, err := a.read(match)
		if err == nil && s.NativeID == nativeID {
			return s, messages, nil
		}
	}
	return protocol.Session{}, nil, fmt.Errorf("dsh session %s not found", nativeID)
}

func (a *DSHAdapter) Transcript(ctx context.Context, nativeID string, offset, limit int) (protocol.Transcript, error) {
	_, messages, err := a.resolve(nativeID)
	if err != nil {
		return protocol.Transcript{}, err
	}
	return pageMessages(messages, offset, limit)
}

func (a *DSHAdapter) Search(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error) {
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
				NativeID: s.NativeID, Agent: "dsh", Title: s.Title,
				Snippet: searchSnippet(m.Text, query), At: s.UpdatedAt,
			})
			break
		}
	}
	return hits, nil
}

func (a *DSHAdapter) BuildCommand(action Action) (Command, error) {
	return Command{}, fmt.Errorf("DeepSeek Harness has no documented terminal session command; continue through its Web UI or ACP structured mode")
}
