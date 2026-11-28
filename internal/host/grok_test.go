package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func grokFixture(t *testing.T) *GrokAdapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "%2Fwork%2Fgrok", "grok-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	summary := `{"info":{"id":"grok-1","cwd":"/work/grok"},"generated_title":"Retry budget","created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:09Z","num_messages":2}`
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Cap the retries"}}`,
		`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Look at the loop"}}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Add a "}}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"counter."}}`,
		`{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","title":"read","toolCallId":"t1","rawInput":{"path":"a.go"}}}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &GrokAdapter{root: root}
}

func TestGrokSessionsTranscriptAndSearch(t *testing.T) {
	a := grokFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != "grok-1" || s.Agent != "grok" || s.Title != "Retry budget" || s.Cwd != "/work/grok" {
		t.Fatalf("session metadata: %+v", s)
	}
	tr, err := a.Transcript(context.Background(), "grok-1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 4 {
		t.Fatalf("transcript: %+v", tr)
	}
	if tr.Messages[1].Kind != "reasoning" || !strings.Contains(tr.Messages[1].Text, "loop") {
		t.Fatalf("thought chunk: %+v", tr.Messages[1])
	}
	if got := tr.Messages[2].Text; got != "Add a counter." {
		t.Fatalf("chunks were not merged: %q", got)
	}
	if tr.Messages[3].Kind != "tool_call" || tr.Messages[3].ToolName != "read" {
		t.Fatalf("tool call: %+v", tr.Messages[3])
	}
	hits, err := a.Search(context.Background(), "counter", 10)
	if err != nil || len(hits) != 1 || hits[0].Agent != "grok" {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

func TestGrokCwdFallsBackToEncodedGroup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "%2Fwork%2Fgrok", "grok-2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(`{"sessionUpdate":"user_message_chunk","content":{"text":"hello"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &GrokAdapter{root: root}
	sessions, err := a.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %+v %v", sessions, err)
	}
	if sessions[0].Cwd != "/work/grok" {
		t.Fatalf("cwd was not decoded: %+v", sessions[0])
	}
}

func TestGrokBuildCommand(t *testing.T) {
	a := &GrokAdapter{bin: "grok"}
	cmd, err := a.BuildCommand(Action{Kind: "resume", NativeID: "grok-1", Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) != 2 || cmd.Args[0] != "--resume" || cmd.Args[1] != "grok-1" {
		t.Fatalf("resume command: %+v", cmd)
	}
	fork, err := a.BuildCommand(Action{Kind: "fork", NativeID: "grok-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fork.Args) != 3 || fork.Args[2] != "--fork-session" {
		t.Fatalf("fork command: %+v", fork)
	}
}
