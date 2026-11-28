package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func qwenFixture(t *testing.T) *QwenAdapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "project-hash", "chats")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"uuid":"1","parentUuid":null,"sessionId":"qwen-1","timestamp":"2026-01-02T03:04:05Z","type":"user","cwd":"/work/demo","message":{"role":"user","parts":[{"text":"Fix the upload retry loop"}]}}`,
		`{"uuid":"2","parentUuid":"1","sessionId":"qwen-1","timestamp":"2026-01-02T03:04:06Z","type":"assistant","message":{"role":"model","parts":[{"text":"Inspect the loop","thought":true},{"text":"The retry cap is missing."}]}}`,
		`{"uuid":"3","parentUuid":"2","sessionId":"qwen-1","timestamp":"2026-01-02T03:04:07Z","type":"system","subtype":"custom_title","systemPayload":{"customTitle":"Upload retries"}}`,
		`{broken`,
	}
	if err := os.WriteFile(filepath.Join(dir, "qwen-1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &QwenAdapter{root: root}
}

func TestQwenSessionsTranscriptAndSearch(t *testing.T) {
	a := qwenFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != "qwen-1" || s.Agent != "qwen" || s.Title != "Upload retries" || s.Cwd != "/work/demo" {
		t.Fatalf("session metadata: %+v", s)
	}
	if s.MessageCount != 2 {
		t.Fatalf("message count: %+v", s)
	}
	tr, err := a.Transcript(context.Background(), "qwen-1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 3 {
		t.Fatalf("transcript: %+v", tr)
	}
	if tr.Messages[1].Kind != "reasoning" || !strings.Contains(tr.Messages[1].Text, "Inspect the loop") {
		t.Fatalf("thought part was dropped: %+v", tr.Messages[1])
	}
	if tr.Messages[2].Role != "assistant" || !strings.Contains(tr.Messages[2].Text, "retry cap") {
		t.Fatalf("assistant text: %+v", tr.Messages[2])
	}
	hits, err := a.Search(context.Background(), "retry cap", 10)
	if err != nil || len(hits) != 1 || hits[0].Agent != "qwen" {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

func TestQwenUsesActiveBranch(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project-hash", "chats")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"uuid":"1","parentUuid":null,"sessionId":"qwen-2","timestamp":"2026-01-02T03:04:05Z","type":"user","cwd":"/work/demo","message":{"role":"user","parts":[{"text":"Root question"}]}}`,
		`{"uuid":"2","parentUuid":"1","sessionId":"qwen-2","timestamp":"2026-01-02T03:04:06Z","type":"assistant","message":{"role":"model","parts":[{"text":"Chosen answer"}]}}`,
		`{"uuid":"3","parentUuid":"1","sessionId":"qwen-2","timestamp":"2026-01-02T03:04:07Z","type":"assistant","message":{"role":"model","parts":[{"text":"Abandoned answer"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "qwen-2.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &QwenAdapter{root: root}
	tr, err := a.Transcript(context.Background(), "qwen-2", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 2 || tr.Messages[1].Text != "Abandoned answer" {
		t.Fatalf("active branch: %+v", tr)
	}
	for _, m := range tr.Messages {
		if strings.Contains(m.Text, "Chosen answer") {
			t.Fatalf("rewound record leaked into transcript: %+v", tr)
		}
	}
}

func TestQwenBuildCommand(t *testing.T) {
	a := &QwenAdapter{bin: "qwen"}
	cmd, err := a.BuildCommand(Action{Kind: "resume", NativeID: "qwen-1", Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Cwd != "/tmp" || len(cmd.Args) < 2 || cmd.Args[0] != "--resume" || cmd.Args[1] != "qwen-1" {
		t.Fatalf("resume command: %+v", cmd)
	}
	fork, err := a.BuildCommand(Action{Kind: "fork", NativeID: "qwen-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fork.Args) != 3 || fork.Args[2] != "--fork-session" {
		t.Fatalf("fork command: %+v", fork)
	}
	if _, err := a.BuildCommand(Action{Kind: "resume"}); err == nil {
		t.Fatal("resume without native id accepted")
	}
	if _, err := a.BuildCommand(Action{Kind: "bogus"}); err == nil {
		t.Fatal("unknown action accepted")
	}
}
