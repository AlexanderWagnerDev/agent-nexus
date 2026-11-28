package host

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

// GrokAdapter discovers Grok CLI sessions. Each session is a directory under
// ~/.grok/sessions/<encoded-cwd>/<session-id>/ with a summary.json index and an
// updates.jsonl ACP update stream. JSONL is the authoritative conversation log.
type GrokAdapter struct {
	bin   string
	root  string
	cache metadataCache
}

func NewGrokAdapter(bin string) *GrokAdapter {
	home := strings.TrimSpace(os.Getenv("GROK_HOME"))
	if home == "" {
		base, _ := os.UserHomeDir()
		home = filepath.Join(base, ".grok")
	}
	return &GrokAdapter{bin: bin, root: filepath.Join(home, "sessions")}
}

func (a *GrokAdapter) Name() string { return "grok" }

func (a *GrokAdapter) WatchPaths() []string { return []string{a.root} }

func (a *GrokAdapter) Detect(context.Context) (protocol.AgentInfo, error) {
	if a.bin == "" {
		if !a.storeExists() {
			return protocol.AgentInfo{Name: "grok", Version: "unknown", Supported: false, Capabilities: []string{"terminal"}}, os.ErrNotExist
		}
		return protocol.AgentInfo{
			Name: "grok", Version: "unknown", Supported: false,
			Capabilities: []string{"discovery", "transcript"},
		}, nil
	}
	return detectInfo("grok", a.bin)
}

func (a *GrokAdapter) storeExists() bool {
	st, err := os.Stat(a.root)
	return err == nil && st.IsDir()
}

// files returns one updates.jsonl path per session directory.
func (a *GrokAdapter) files() []string {
	var out []string
	_ = filepath.WalkDir(a.root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Name() == "updates.jsonl" {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func (a *GrokAdapter) read(path string) (protocol.Session, []protocol.Message, error) {
	st, err := os.Stat(path)
	if err != nil {
		return protocol.Session{}, nil, err
	}
	dir := filepath.Dir(path)
	group := filepath.Dir(dir)
	s := protocol.Session{
		Agent: "grok", State: protocol.StateIdle,
		NativeID: filepath.Base(dir),
	}
	var summary map[string]any
	if data, err := os.ReadFile(filepath.Join(dir, "summary.json")); err == nil {
		_ = json.Unmarshal(data, &summary)
	}
	if summary != nil {
		info, _ := summary["info"].(map[string]any)
		if id := stringFromMap(info, "id", "session_id", "sessionId"); id != "" {
			s.NativeID = id
		} else if id := stringFromMap(summary, "session_id", "sessionId", "id"); id != "" {
			s.NativeID = id
		}
		if cwd := stringFromMap(info, "cwd", "working_directory", "workingDirectory"); cwd != "" {
			s.Cwd = cwd
		} else if cwd := stringFromMap(summary, "cwd", "working_directory", "workingDirectory"); cwd != "" {
			s.Cwd = cwd
		}
		s.Title = usableTitle(grokSummaryTitle(summary))
		s.ForkedFromNativeID = stringFromMap(summary, "parent_session_id", "parentSessionId")
		if created := parseTime(stringFromMap(summary, "created_at", "createdAt")); !created.IsZero() {
			s.CreatedAt = created
		}
		if updated := parseTime(stringFromMap(summary, "updated_at", "updatedAt")); !updated.IsZero() {
			s.UpdatedAt = updated
		}
		if count, ok := summary["num_messages"].(float64); ok && count > 0 {
			s.MessageCount = int(count)
		}
	}
	if s.Cwd == "" {
		if data, err := os.ReadFile(filepath.Join(group, ".cwd")); err == nil {
			s.Cwd = strings.TrimSpace(string(data))
		}
	}
	if s.Cwd == "" {
		s.Cwd = grokCwdFromGroup(filepath.Base(group))
	}
	if s.Cwd == "" {
		s.Cwd = homeDir()
		s.Warning = "Grok stores sessions per encoded working directory; verify the path before resuming"
	}

	var messages []protocol.Message
	err = eachJSONLine(path, func(line []byte) error {
		update := grokUpdate(line)
		if update == nil {
			return nil
		}
		kind := strings.ToLower(stringFromMap(update, "sessionUpdate", "type"))
		text := flattenContent(update["content"])
		switch kind {
		case "user_message_chunk":
			appendGrokText(&messages, "user", "text", text)
		case "agent_message_chunk":
			appendGrokText(&messages, "assistant", "text", text)
		case "agent_thought_chunk":
			appendGrokText(&messages, "assistant", "reasoning", text)
		case "tool_call":
			name := stringFromMap(update, "title", "kind", "name")
			input, _ := json.Marshal(update["rawInput"])
			messages = append(messages, protocol.Message{
				Role: "assistant", Kind: "tool_call", ToolName: name,
				ToolCallID: stringFromMap(update, "toolCallId", "tool_call_id"),
				ToolInput:  string(input), Timestamp: s.UpdatedAt,
			})
		case "tool_call_update":
			if text != "" {
				messages = append(messages, protocol.Message{
					Role: "tool", Kind: "tool_result",
					ToolCallID: stringFromMap(update, "toolCallId", "tool_call_id"),
					Text:       text, Timestamp: s.UpdatedAt,
				})
			}
		}
		return nil
	})
	if err != nil {
		return protocol.Session{}, nil, err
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
		s.Title = "Grok session"
	}
	if s.MessageCount == 0 {
		for _, m := range messages {
			if m.Kind == "text" && (m.Role == "user" || m.Role == "assistant") {
				s.MessageCount++
			}
		}
	}
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = st.ModTime().UTC()
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = s.UpdatedAt
	}
	return s, messages, nil
}

// appendGrokText merges consecutive ACP chunks so a transcript reads as turns
// instead of one row per token.
func appendGrokText(messages *[]protocol.Message, role, kind, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if len(*messages) > 0 {
		last := (*messages)[len(*messages)-1]
		if last.Role == role && last.Kind == kind && last.ToolName == "" {
			last.Text += text
			(*messages)[len(*messages)-1] = last
			return
		}
	}
	*messages = append(*messages, protocol.Message{Role: role, Kind: kind, Text: text})
}

// grokUpdate accepts both a bare ACP update and a JSON-RPC session/update
// notification saved verbatim.
func grokUpdate(line []byte) map[string]any {
	var top map[string]any
	if json.Unmarshal(line, &top) != nil {
		return nil
	}
	if params, ok := top["params"].(map[string]any); ok {
		if update, ok := params["update"].(map[string]any); ok {
			return update
		}
	}
	if update, ok := top["update"].(map[string]any); ok {
		return update
	}
	return top
}

func grokSummaryTitle(summary map[string]any) string {
	for _, key := range []string{"generated_title", "session_summary", "last_turn_summary", "last_recap"} {
		if value, ok := summary[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if nested, ok := summary[key].(map[string]any); ok {
			if value := stringFromMap(nested, "title", "summary", "text"); value != "" {
				return value
			}
		}
	}
	return ""
}

// grokCwdFromGroup decodes the URL-encoded working-directory name. Long paths
// are stored as a slug plus hash; the caller reads the group's .cwd file first.
func grokCwdFromGroup(name string) string {
	decoded, err := url.PathUnescape(name)
	if err != nil || decoded == name && !strings.Contains(name, "%") {
		return ""
	}
	return decoded
}

func (a *GrokAdapter) ListSessions(ctx context.Context) ([]protocol.Session, error) {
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

func (a *GrokAdapter) resolve(nativeID string) (protocol.Session, []protocol.Message, error) {
	for _, path := range a.files() {
		s, messages, err := a.read(path)
		if err == nil && s.NativeID == nativeID {
			return s, messages, nil
		}
	}
	return protocol.Session{}, nil, fmt.Errorf("grok session %s not found", nativeID)
}

func (a *GrokAdapter) Transcript(ctx context.Context, nativeID string, offset, limit int) (protocol.Transcript, error) {
	_, messages, err := a.resolve(nativeID)
	if err != nil {
		return protocol.Transcript{}, err
	}
	return pageMessages(messages, offset, limit)
}

func (a *GrokAdapter) Search(ctx context.Context, query string, limit int) ([]protocol.SearchHit, error) {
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
				NativeID: s.NativeID, Agent: "grok", Title: s.Title,
				Snippet: searchSnippet(m.Text, query), At: s.UpdatedAt,
			})
			break
		}
	}
	return hits, nil
}

func (a *GrokAdapter) BuildCommand(action Action) (Command, error) {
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
