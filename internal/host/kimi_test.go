package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func kimiFixture(t *testing.T) *KimiAdapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "wd_demo_abc", "kimi-1", "agents", "main")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := `{"createdAt":"2026-01-02T03:04:00Z","updatedAt":"2026-01-02T03:05:00Z","title":"Upload retries","lastPrompt":"Fix the upload retry loop"}`
	if err := os.WriteFile(filepath.Join(dir, "..", "..", "state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"metadata","protocol_version":"1.1","created_at":1767323040000}`,
		`{"type":"config.update","cwd":"/work/demo","profileName":"agent","time":1767323040100}`,
		`{"type":"context.append_message","message":{"role":"user","origin":{"kind":"user"},"content":[{"type":"text","text":"Fix the upload retry loop"}],"toolCalls":[]},"time":1767323040200}`,
		`{"type":"context.append_message","message":{"role":"assistant","content":[{"type":"text","text":"The retry cap is missing."},{"type":"think","think":"Inspect the loop"}],"toolCalls":[{"id":"call-1","name":"Read","arguments":"{\"path\":\"a.go\"}"}]},"time":1767323040300}`,
		`{"type":"context.append_message","message":{"role":"tool","toolCallId":"call-1","content":[{"type":"text","text":"package a"}],"isError":false},"time":1767323040400}`,
		`{broken`,
	}
	if err := os.WriteFile(filepath.Join(dir, "wire.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &KimiAdapter{root: root}
}

func TestKimiSessionsTranscriptAndSearch(t *testing.T) {
	a := kimiFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != "kimi-1" || s.Agent != "kimi" || s.Title != "Upload retries" || s.Cwd != "/work/demo" {
		t.Fatalf("session metadata: %+v", s)
	}
	if s.MessageCount != 2 {
		t.Fatalf("message count: %+v", s)
	}
	wantUpdated, _ := time.Parse(time.RFC3339, "2026-01-02T03:05:00Z")
	if !s.UpdatedAt.Equal(wantUpdated) {
		t.Fatalf("state timestamp was overwritten by the journal: %s", s.UpdatedAt)
	}
	tr, err := a.Transcript(context.Background(), "kimi-1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 5 {
		t.Fatalf("transcript: %+v", tr)
	}
	if tr.Messages[2].Kind != "reasoning" || !strings.Contains(tr.Messages[2].Text, "Inspect the loop") {
		t.Fatalf("thinking part was dropped: %+v", tr.Messages[2])
	}
	if tr.Messages[3].Kind != "tool_call" || tr.Messages[3].ToolName != "Read" {
		t.Fatalf("tool call: %+v", tr.Messages[3])
	}
	if tr.Messages[4].Kind != "tool_result" || tr.Messages[4].ToolCallID != "call-1" {
		t.Fatalf("tool result: %+v", tr.Messages[4])
	}
	hits, err := a.Search(context.Background(), "retry cap", 10)
	if err != nil || len(hits) != 1 || hits[0].Agent != "kimi" {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

func TestKimiFoldsLoopEventsWithoutAssembledAssistant(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "wd_demo_abc", "kimi-2", "agents", "main")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"metadata","protocol_version":"1.1","created_at":1767323040000}`,
		`{"type":"config.update","cwd":"/work/demo","time":1767323040100}`,
		`{"type":"context.append_message","message":{"role":"user","origin":{"kind":"user"},"content":[{"type":"text","text":"hi"}],"toolCalls":[]},"time":1767323040200}`,
		`{"type":"context.append_loop_event","event":{"type":"step.begin","uuid":"s1"},"time":1767323040300}`,
		`{"type":"context.append_loop_event","event":{"type":"content.part","stepUuid":"s1","part":{"type":"text","text":"hello"}},"time":1767323040400}`,
		`{"type":"context.append_loop_event","event":{"type":"content.part","stepUuid":"s1","part":{"type":"think","think":"thinking"}},"time":1767323040500}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "wire.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &KimiAdapter{root: root}
	tr, err := a.Transcript(context.Background(), "kimi-2", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 3 {
		t.Fatalf("loop fallback: %+v", tr)
	}
	if tr.Messages[1].Text != "hello" || tr.Messages[2].Kind != "reasoning" {
		t.Fatalf("loop content: %+v", tr.Messages)
	}
}

func TestKimiLoopFallbackPreservesOrder(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "wd_demo_abc", "kimi-3", "agents", "main")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"metadata","protocol_version":"1.1","created_at":1767323040000}`,
		`{"type":"context.append_message","message":{"role":"user","origin":{"kind":"user"},"content":[{"type":"text","text":"first"}],"toolCalls":[]},"time":1767323040200}`,
		`{"type":"context.append_loop_event","event":{"type":"content.part","part":{"type":"text","text":"answer one"}},"time":1767323040300}`,
		`{"type":"context.append_message","message":{"role":"user","origin":{"kind":"user"},"content":[{"type":"text","text":"second"}],"toolCalls":[]},"time":1767323040400}`,
		`{"type":"context.append_loop_event","event":{"type":"content.part","part":{"type":"text","text":"answer two"}},"time":1767323040500}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "wire.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &KimiAdapter{root: root}
	tr, err := a.Transcript(context.Background(), "kimi-3", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"first", "answer one", "second", "answer two"}
	if len(tr.Messages) != len(want) {
		t.Fatalf("loop order: %+v", tr.Messages)
	}
	for i, text := range want {
		if tr.Messages[i].Text != text {
			t.Fatalf("message %d = %q, want %q (%+v)", i, tr.Messages[i].Text, text, tr.Messages)
		}
	}
}

func TestKimiTitleCacheTracksStateFile(t *testing.T) {
	a := kimiFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %+v %v", sessions, err)
	}
	statePath := filepath.Join(a.root, "wd_demo_abc", "kimi-1", "state.json")
	state := `{"createdAt":"2026-01-02T03:04:00Z","updatedAt":"2026-01-02T03:05:00Z","title":"Upload retries fixed"}`
	if err := os.WriteFile(statePath, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	sessions, err = a.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions after state change: %+v %v", sessions, err)
	}
	if sessions[0].Title != "Upload retries fixed" {
		t.Fatalf("state title was cached: %+v", sessions[0])
	}
}

func TestKimiBuildCommand(t *testing.T) {
	a := &KimiAdapter{bin: "kimi"}
	cmd, err := a.BuildCommand(Action{Kind: "resume", NativeID: "kimi-1", Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Cwd != "/tmp" || len(cmd.Args) < 2 || cmd.Args[0] != "--session" || cmd.Args[1] != "kimi-1" {
		t.Fatalf("resume command: %+v", cmd)
	}
	if _, err := a.BuildCommand(Action{Kind: "fork", NativeID: "kimi-1"}); err == nil {
		t.Fatal("fork without a documented flag was accepted")
	}
	if _, err := a.BuildCommand(Action{Kind: "resume"}); err == nil {
		t.Fatal("resume without native id accepted")
	}
}
