package host

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func dshFixture(t *testing.T) *DSHAdapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "wd_demo_abc", "session-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(root, "storages", "session_projcache", "sessions")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := `{"version":7,"record":{"identity":{"formatVersion":4,"createdAt":1767323040000,"cwd":"/work/dsh"},"rows":{"title":{"val":"Cached title"}}}}`
	if err := os.WriteFile(filepath.Join(cacheDir, "session-1.json"), []byte(cache), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"session","version":4,"id":"session-1","createdAt":1767323040000,"cwd":"/work/dsh","isSeeded":false}`,
		`{"type":"user/message","seq":0,"time":1767323040100,"data":{"role":"user","content":[{"type":"text","text":"Fix the upload retry loop"}]},"surfaceOp":"append"}`,
		`{"type":"assistant/message","seq":1,"time":1767323040200,"data":{"message":{"role":"assistant","content":[{"type":"text","text":"The retry cap is missing."},{"type":"reasoning","text":"Inspect the loop"},{"type":"tool-call","id":"call-1","name":"Read","arguments":"{\"path\":\"a.go\"}"}]}},"surfaceOp":"append"}`,
		`{"type":"tool/result","seq":2,"time":1767323040300,"data":{"message":{"role":"tool","toolCallId":"call-1","content":[{"type":"text","text":"package a"}]}},"surfaceOp":"append"}`,
		`{"type":"session/title","seq":3,"time":1767323040400,"data":{"title":"DeepSeek title"}}`,
	}
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(strings.Join(lines, "\n") + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl.zstd"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return &DSHAdapter{root: filepath.Join(root, "sessions"), storages: filepath.Join(root, "storages")}
}

func TestDSHSessionsTranscriptAndSearch(t *testing.T) {
	a := dshFixture(t)
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions: %+v", sessions)
	}
	s := sessions[0]
	if s.NativeID != "session-1" || s.Agent != "dsh" || s.Title != "DeepSeek title" || s.Cwd != "/work/dsh" {
		t.Fatalf("session metadata: %+v", s)
	}
	if s.MessageCount != 2 {
		t.Fatalf("message count: %+v", s)
	}
	tr, err := a.Transcript(context.Background(), "session-1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Messages) != 5 {
		t.Fatalf("transcript: %+v", tr)
	}
	if tr.Messages[2].Kind != "reasoning" || tr.Messages[2].Text != "Inspect the loop" {
		t.Fatalf("reasoning block: %+v", tr.Messages[2])
	}
	if tr.Messages[3].Kind != "tool_call" || tr.Messages[3].ToolName != "Read" {
		t.Fatalf("tool call: %+v", tr.Messages[3])
	}
	if tr.Messages[4].Kind != "tool_result" || tr.Messages[4].Text != "package a" {
		t.Fatalf("tool result: %+v", tr.Messages[4])
	}
	hits, err := a.Search(context.Background(), "retry cap", 10)
	if err != nil || len(hits) != 1 || hits[0].Agent != "dsh" {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

func TestDSHDetectHidesTerminalMode(t *testing.T) {
	a := &DSHAdapter{root: filepath.Join(t.TempDir(), "missing")}
	info, err := a.Detect(context.Background())
	if err == nil {
		t.Fatalf("empty store should report not installed: %+v", info)
	}
	if err := os.MkdirAll(a.root, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err = a.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(info.Capabilities, ","), "discovery") {
		t.Fatalf("capabilities: %+v", info)
	}
	for _, capability := range info.Capabilities {
		if capability == "terminal" {
			t.Fatalf("terminal mode advertised without a resume command: %+v", info)
		}
	}
}

func TestDSHBuildCommandExplainsNoTerminalResume(t *testing.T) {
	a := &DSHAdapter{}
	if _, err := a.BuildCommand(Action{Kind: "resume", NativeID: "session-1"}); err == nil {
		t.Fatal("resume without a terminal command was accepted")
	}
}

// writeZstdLines writes a zstd-compressed JSONL journal.
func writeZstdLines(t *testing.T, path string, lines []string) {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(strings.Join(lines, "\n") + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDSHDoesNotTrustTraversalSessionIDs(t *testing.T) {
	a := dshFixture(t)
	// The journal is store content, not a trusted id source: a header id with
	// path separators must not become the advertised native id or a glob path.
	workspace := filepath.Join(a.root, "wd_demo_abc", "session-1")
	writeZstdLines(t, filepath.Join(workspace, "session.v4.jsonl.zstd"), []string{
		`{"type":"session","version":4,"id":"../../outside","createdAt":1767323040000,"cwd":"/work/dsh"}`,
		`{"type":"user/message","seq":0,"time":1767323040100,"data":{"role":"user","content":[{"type":"text","text":"inside"}]}}`,
	})
	// A matching journal one level above the store root would be reachable
	// through the glob root/*/../../outside/session*.
	outside := filepath.Join(filepath.Dir(a.root), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	writeZstdLines(t, filepath.Join(outside, "session.v4.jsonl.zstd"), []string{
		`{"type":"session","version":4,"id":"../../outside","createdAt":1767323040000,"cwd":"/work/dsh"}`,
		`{"type":"user/message","seq":0,"time":1767323040100,"data":{"role":"user","content":[{"type":"text","text":"outside the store"}]}}`,
	})
	sessions, err := a.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.NativeID == "../../outside" {
			t.Fatalf("a path traversal id was advertised: %+v", s)
		}
	}
	if _, err := a.Transcript(context.Background(), "../../outside", 0, 10); err == nil {
		t.Fatal("a transcript outside the store was readable through a traversal id")
	}
}
