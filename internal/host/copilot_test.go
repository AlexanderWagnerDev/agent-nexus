package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func copilotFixture(t *testing.T) *CopilotAdapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "cop-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"session.start","timestamp":"2026-01-02T03:04:05Z","data":{"sessionId":"cop-1","name":"Upload fixes","context":{"cwd":"/work/cop"}}}`,
		`{"type":"user.message","timestamp":"2026-01-02T03:04:06Z","data":{"content":"Fix the uploads"}}`,
		`{"type":"assistant.message_delta","timestamp":"2026-01-02T03:04:07Z","data":{"content":"ignored"}}`,
		`{"type":"assistant.message","timestamp":"2026-01-02T03:04:08Z","data":{"content":[{"type":"text","text":"Uploads are fixed."}]}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &CopilotAdapter{root: root}
}

func TestCopilotSessionsTranscriptAndSearch(t *testing.T) {
	a := copilotFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != "cop-1" || s.Agent != "copilot" || s.Title != "Upload fixes" || s.Cwd != "/work/cop" {
		t.Fatalf("session metadata: %+v", s)
	}
	if s.MessageCount != 2 {
		t.Fatalf("message count: %+v", s)
	}
	tr, err := a.Transcript(context.Background(), "cop-1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 2 || tr.Messages[1].Role != "assistant" {
		t.Fatalf("transcript: %+v", tr)
	}
	hits, err := a.Search(context.Background(), "Uploads are", 10)
	if err != nil || len(hits) != 1 || hits[0].Agent != "copilot" {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

func TestCopilotBuildCommand(t *testing.T) {
	a := &CopilotAdapter{bin: "copilot"}
	cmd, err := a.BuildCommand(Action{Kind: "resume", NativeID: "cop-1", Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) != 1 || cmd.Args[0] != "--resume=cop-1" {
		t.Fatalf("resume command: %+v", cmd)
	}
	if _, err := a.BuildCommand(Action{Kind: "fork", NativeID: "cop-1"}); err == nil {
		t.Fatal("unsupported fork was accepted")
	}
}
