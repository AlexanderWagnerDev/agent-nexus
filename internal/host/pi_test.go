package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func piFixture(t *testing.T) *PiAdapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "--work-pi--")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"session","version":3,"id":"pi-1","timestamp":"2026-01-02T03:04:05Z","cwd":"/work/pi"}`,
		`{"type":"message","id":"a","parentId":null,"timestamp":"2026-01-02T03:04:06Z","message":{"role":"user","content":"Fix pagination","timestamp":1767323046000}}`,
		`{"type":"message","id":"b","parentId":"a","timestamp":"2026-01-02T03:04:07Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Inspect the cursor"},{"type":"text","text":"Use a stable cursor."}],"timestamp":1767323047000}}`,
		`{"type":"session_info","id":"c","parentId":"b","timestamp":"2026-01-02T03:04:08Z","name":"Pagination"}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "20260102_pi-1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &PiAdapter{root: root}
}

func TestPiSessionsTranscriptAndSearch(t *testing.T) {
	a := piFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != "pi-1" || s.Agent != "pi" || s.Title != "Pagination" || s.Cwd != "/work/pi" {
		t.Fatalf("session metadata: %+v", s)
	}
	if s.MessageCount != 2 {
		t.Fatalf("message count: %+v", s)
	}
	tr, err := a.Transcript(context.Background(), "pi-1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 3 {
		t.Fatalf("transcript: %+v", tr)
	}
	if tr.Messages[1].Kind != "reasoning" || !strings.Contains(tr.Messages[1].Text, "Inspect the cursor") {
		t.Fatalf("thinking block was dropped: %+v", tr.Messages[1])
	}
	if tr.Messages[2].Role != "assistant" || !strings.Contains(tr.Messages[2].Text, "stable cursor") {
		t.Fatalf("assistant text: %+v", tr.Messages[2])
	}
	hits, err := a.Search(context.Background(), "stable cursor", 10)
	if err != nil || len(hits) != 1 || hits[0].NativeID != "pi-1" {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

func TestPiUsesActiveBranch(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "--work-pi--")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"session","version":3,"id":"pi-2","timestamp":"2026-01-02T03:04:05Z","cwd":"/work/pi"}`,
		`{"type":"message","id":"a","parentId":null,"timestamp":"2026-01-02T03:04:06Z","message":{"role":"user","content":"Root question"}}`,
		`{"type":"message","id":"b","parentId":"a","timestamp":"2026-01-02T03:04:07Z","message":{"role":"assistant","content":[{"type":"text","text":"Chosen answer"}]}}`,
		`{"type":"message","id":"c","parentId":"a","timestamp":"2026-01-02T03:04:08Z","message":{"role":"assistant","content":[{"type":"text","text":"Abandoned answer"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "20260102_pi-2.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &PiAdapter{root: root}
	tr, err := a.Transcript(context.Background(), "pi-2", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 2 || tr.Messages[1].Text != "Abandoned answer" {
		t.Fatalf("active branch: %+v", tr)
	}
	for _, m := range tr.Messages {
		if strings.Contains(m.Text, "Chosen answer") {
			t.Fatalf("abandoned branch leaked into transcript: %+v", tr)
		}
	}
}

func TestPiBuildCommand(t *testing.T) {
	a := &PiAdapter{bin: "pi"}
	cmd, err := a.BuildCommand(Action{Kind: "resume", NativeID: "pi-1", Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cmd.Args) != 2 || cmd.Args[0] != "--session" || cmd.Args[1] != "pi-1" {
		t.Fatalf("resume command: %+v", cmd)
	}
	fork, err := a.BuildCommand(Action{Kind: "fork", NativeID: "pi-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(fork.Args) != 2 || fork.Args[0] != "--fork" {
		t.Fatalf("fork command: %+v", fork)
	}
}
