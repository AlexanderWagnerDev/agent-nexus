package host

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

func TestSafeAttachmentName(t *testing.T) {
	cases := map[string]string{
		"../../evil.txt":                  "evil.txt",
		"..\\..\\evil.txt":                "evil.txt",
		"dir/sub/report.md":               "report.md",
		"bad\x00name.txt":                 "badname.txt",
		"  spaced name.txt  ":             "spaced name.txt",
		"..":                              "attachment-1",
		"":                                "attachment-1",
		"a/b/":                            "b",
		strings.Repeat("x", 200) + ".txt": strings.Repeat("x", 116) + ".txt",
		// Characters that are legal on Unix but invalid on Windows used to make
		// the whole prompt fail when the host staged the file.
		"report: final?.txt": "report_ final_.txt",
		`a<b>c"d|e*f.txt`:    "a_b_c_d_e_f.txt",
		"trailing dots... ":  "trailing dots",
		"CON.txt":            "CON.txt",
		// A dot-only basename with a long "extension" used to truncate to an
		// empty name.
		strings.Repeat(".", 120) + strings.Repeat("x", 17): "attachment-1",
	}
	for input, want := range cases {
		if got := safeAttachmentName(input, 1); got != want {
			t.Errorf("safeAttachmentName(%q) = %q, want %q", input, got, want)
		}
	}
	if got := safeAttachmentName("a"+strings.Repeat("ä", 100), 1); !utf8.ValidString(got) {
		t.Errorf("truncated name is not valid UTF-8: %q", got)
	} else if len(got) > 120 {
		t.Errorf("truncated name has %d bytes, want at most 120", len(got))
	}
}

// Names that normalise to the same file name in different prompts must not
// overwrite the file an earlier prompt already handed to the agent.
func TestWritePromptAttachmentsKeepsEarlierPrompts(t *testing.T) {
	runID := "test-prompt-batches"
	t.Cleanup(func() { cleanupPromptAttachments(runID) })
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	first, err := writePromptAttachments(runID, []protocol.Attachment{{
		Name: "draft?.txt", MIME: "text/plain", Data: encode("first"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := writePromptAttachments(runID, []protocol.Attachment{{
		Name: "draft_.txt", MIME: "text/plain", Data: encode("second"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if first[0].Path == second[0].Path {
		t.Fatalf("both prompts staged the same path %q", first[0].Path)
	}
	for path, want := range map[string]string{first[0].Path: "first", second[0].Path: "second"} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("staged file is missing: %v", err)
		}
		if string(got) != want {
			t.Fatalf("%s contains %q, want %q", path, got, want)
		}
	}
}

func TestWritePromptAttachmentsStagesNamesWindowsRejects(t *testing.T) {
	runID := "test-name-characters"
	t.Cleanup(func() { cleanupPromptAttachments(runID) })
	data := base64.StdEncoding.EncodeToString([]byte("hello"))
	files, err := writePromptAttachments(runID, []protocol.Attachment{{
		Name: "report: final?.txt", MIME: "text/plain", Data: data,
	}})
	if err != nil {
		t.Fatalf("attachment with Windows-invalid characters was not staged: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("staged %d files, want 1", len(files))
	}
	if _, err := os.Stat(files[0].Path); err != nil {
		t.Fatalf("staged file is missing: %v", err)
	}
}

func TestAttachmentDirStaysInsideBase(t *testing.T) {
	base := filepath.Join(os.TempDir(), "agentnexus-attachments")
	// The hub is treated as untrusted here: a traversal in the run id must not
	// reach a directory that cleanupPromptAttachments would later RemoveAll.
	for _, id := range []string{
		"../../../../etc",
		"..\\..\\..\\Windows\\System32",
		"/absolute/path",
		"C:\\Windows",
		"run/../../escape",
		"",
	} {
		dir := attachmentDir(id)
		rel, err := filepath.Rel(base, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("attachment dir for %q escaped the base: %q", id, dir)
		}
	}
	if got := attachmentDir("abc123"); got != filepath.Join(base, "abc123") {
		t.Fatalf("valid run id changed the directory: %q", got)
	}
}

func TestValidateAttachmentMIME(t *testing.T) {
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	if err := validateAttachmentMIME("a.png", "image/png", png); err != nil {
		t.Fatalf("valid PNG rejected: %v", err)
	}
	if err := validateAttachmentMIME("a.png", "image/png", []byte("not an image")); err == nil {
		t.Fatal("text disguised as PNG was accepted")
	}
	if err := validateAttachmentMIME("a.pdf", "application/pdf", []byte("%PDF-1.7\n")); err != nil {
		t.Fatalf("valid PDF rejected: %v", err)
	}
	if err := validateAttachmentMIME("a.pdf", "application/pdf", []byte("hello")); err == nil {
		t.Fatal("text disguised as PDF was accepted")
	}
	if err := validateAttachmentMIME("a.txt", "text/plain", []byte("hello")); err != nil {
		t.Fatalf("valid text rejected: %v", err)
	}
	if err := validateAttachmentMIME("a.bin", "application/octet-stream", []byte{0, 1, 2, 3}); err != nil {
		t.Fatalf("generic binary rejected: %v", err)
	}
}

func TestWritePromptAttachmentsRejectsBadPayloads(t *testing.T) {
	runID := "test-bad-attachments"
	t.Cleanup(func() { cleanupPromptAttachments(runID) })
	if _, err := writePromptAttachments(runID, []protocol.Attachment{{Name: "empty.txt", MIME: "text/plain", Data: ""}}); err == nil {
		t.Fatal("empty attachment was accepted")
	}
	badImage := base64.StdEncoding.EncodeToString([]byte("not an image"))
	if _, err := writePromptAttachments(runID, []protocol.Attachment{{Name: "fake.png", MIME: "image/png", Data: badImage}}); err == nil {
		t.Fatal("mislabelled image was accepted")
	}
	if _, err := os.Stat(attachmentDir(runID)); !os.IsNotExist(err) {
		t.Fatal("failed upload left a partial attachment directory")
	}
}

func TestEnsureAttachmentBaseRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "victim")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "agentnexus-attachments")
	if err := os.Symlink(target, base); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	// Regression: MkdirAll follows an existing symlink, so the base used to be
	// accepted and cleanupStaleAttachments then deleted directories inside the
	// link target.
	if err := ensureAttachmentBase(base); err == nil {
		t.Fatal("symlinked attachment base was accepted")
	}
	// cleanup must not walk through it either.
	doomed := filepath.Join(target, "old-project")
	if err := os.MkdirAll(doomed, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(doomed, old, old); err != nil {
		t.Fatal(err)
	}
	// Run the cleanup on the fixture's own base. Using the real temp directory
	// would let this assertion pass even with the symlink guard removed.
	cleanupStaleAttachmentsIn(base, 24*time.Hour)
	if _, err := os.Stat(doomed); err != nil {
		t.Fatal("cleanup deleted a directory outside the attachment staging area")
	}
}

func TestEnsureAttachmentBaseRejectsNonDirectory(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "agentnexus-attachments")
	if err := os.WriteFile(base, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureAttachmentBase(base); err == nil {
		t.Fatal("attachment base that is a regular file was accepted")
	}
}

func TestCleanupPromptAttachmentsRefusesSymlinkedBase(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	victim := filepath.Join(root, "victim")
	runDir := filepath.Join(victim, "run-1")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "agentnexus-attachments")
	makeDirLinkOrSkip(t, victim, base)
	// Regression: RemoveAll follows an intermediate symlink/junction, so a
	// pre-created base used to delete <victim>/<run id> when the run ended.
	cleanupPromptAttachments("run-1")
	if _, err := os.Stat(runDir); err != nil {
		t.Fatal("cleanup followed a linked base and deleted outside the staging area")
	}
}

// makeDirLinkOrSkip creates a directory link at link pointing to target. It
// uses a Windows junction when symlink creation is not permitted (the default
// without Developer Mode or elevation).
func makeDirLinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err == nil {
			return
		} else {
			t.Skipf("links are not available here: %v %s", err, strings.TrimSpace(string(out)))
		}
	}
	t.Skip("links are not available here")
}

func TestAttachmentBaseIsAPlainDirectory(t *testing.T) {
	base := filepath.Join(os.TempDir(), "agentnexus-attachments")
	if err := ensureAttachmentBase(base); err != nil {
		t.Fatalf("staging base was refused: %v", err)
	}
	info, err := os.Lstat(base)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("staging base is not a plain directory: %v", info.Mode())
	}
}

func TestCleanupStaleAttachments(t *testing.T) {
	base := filepath.Join(os.TempDir(), "agentnexus-attachments")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Join(base, "stale-test-old")
	newDir := filepath.Join(base, "stale-test-new")
	t.Cleanup(func() {
		_ = os.RemoveAll(oldDir)
		_ = os.RemoveAll(newDir)
	})
	for _, dir := range []string{oldDir, newDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldDir, old, old); err != nil {
		t.Fatal(err)
	}
	cleanupStaleAttachments(24 * time.Hour)
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatal("stale attachment directory was not removed")
	}
	if _, err := os.Stat(newDir); err != nil {
		t.Fatal("fresh attachment directory was removed")
	}
}

// onePixelPNG is a valid 1x1 PNG. The MIME check sniffs the actual bytes, so a
// placeholder string is rejected.
const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFAAH/q842iQAAAABJRU5ErkJggg=="

func TestDecodeAttachmentsEnforcesTheSharedLimits(t *testing.T) {
	if _, err := decodeAttachments([]protocol.Attachment{{Name: "ok.png", MIME: "image/png", Data: onePixelPNG}}); err != nil {
		t.Fatalf("valid image rejected: %v", err)
	}
	if _, err := decodeAttachments([]protocol.Attachment{{Name: "bad.png", MIME: "image/png", Data: "not base64!"}}); err == nil {
		t.Fatal("invalid base64 was accepted")
	}
	if _, err := decodeAttachments([]protocol.Attachment{{Name: "bad.png", MIME: "image/png", Data: "cG5n"}}); err == nil {
		t.Fatal("text bytes labelled as an image were accepted")
	}
	var many []protocol.Attachment
	for i := 0; i <= maxAttachmentCount; i++ {
		many = append(many, protocol.Attachment{Name: "x.png", MIME: "image/png", Data: onePixelPNG})
	}
	if _, err := decodeAttachments(many); err == nil {
		t.Fatal("more than the attachment count limit was accepted")
	}
}
