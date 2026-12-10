package host

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

const (
	maxAttachmentBytes = 8 << 20
	maxAttachmentCount = 6
	maxAttachmentTotal = 16 << 20
)

type promptFile struct {
	Name string
	MIME string
	Path string
}

// decodedAttachment is one validated upload. The original base64 text is kept
// so a protocol that carries inline base64 (ACP) does not have to re-encode.
type decodedAttachment struct {
	name string
	mime string
	data []byte
	raw  string
}

// decodeAttachments validates count, base64, size and MIME for every upload.
// Agents that forward inline data and agents that stage files share it, so the
// same limits apply on every path.
func decodeAttachments(attachments []protocol.Attachment) ([]decodedAttachment, error) {
	if len(attachments) > maxAttachmentCount {
		return nil, fmt.Errorf("at most %d attachments are allowed", maxAttachmentCount)
	}
	var total int
	out := make([]decodedAttachment, 0, len(attachments))
	for i, attachment := range attachments {
		name := safeAttachmentName(attachment.Name, i+1)
		data, err := base64.StdEncoding.DecodeString(attachment.Data)
		if err != nil {
			return nil, errors.New("attachment is not valid base64")
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("%s is empty", name)
		}
		if len(data) > maxAttachmentBytes {
			return nil, fmt.Errorf("%s exceeds the %d MB attachment limit", name, maxAttachmentBytes>>20)
		}
		if err := validateAttachmentMIME(name, attachment.MIME, data); err != nil {
			return nil, err
		}
		total += len(data)
		if total > maxAttachmentTotal {
			return nil, errors.New("attachments exceed the total size limit")
		}
		out = append(out, decodedAttachment{name: name, mime: attachment.MIME, data: data, raw: attachment.Data})
	}
	return out, nil
}

// validRunID bounds the hub-supplied run identifier. It is used as a
// directory name under the attachment base, so separators, dots and control
// characters are rejected; the hub's own ids are 32 lowercase hex characters.
func validRunID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func attachmentDir(runID string) string {
	return filepath.Join(attachmentBase(), runDirName(runID))
}

// attachmentBase is the shared, per-machine staging root. It is the symlink
// check point: on a multi-user Unix host another user can pre-create it in /tmp
// and point it at a victim directory, so it is verified before any per-run
// directory is created below it.
func attachmentBase() string {
	return filepath.Join(os.TempDir(), "agentnexus-attachments")
}

// ensureAttachmentBase creates the staging base and refuses it when it is a
// symlink or owned by another user. Relative output is expected to be a plain
// directory in the per-user temp directory; anything else is an attack.
func ensureAttachmentBase(base string) error {
	info, err := os.Lstat(base)
	switch {
	case os.IsNotExist(err):
		if err := os.MkdirAll(base, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(base)
		if err != nil {
			return err
		}
	case err != nil:
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing attachment base %s: it is a symbolic link", base)
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing attachment base %s: it is not a directory", base)
	}
	// A pre-created base in a shared temp directory must belong to this user.
	return secureDirOwner(base)
}

// runDirName never lets caller-supplied text escape the attachment base, even
// if a future caller forgets to validate the run id.
func runDirName(runID string) string {
	if validRunID(runID) {
		return runID
	}
	sum := sha256.Sum256([]byte(runID))
	return hex.EncodeToString(sum[:16])
}

// writePromptAttachments materialises browser uploads inside a private
// per-run directory. The hub never writes files; only the host does.
func writePromptAttachments(runID string, attachments []protocol.Attachment) ([]promptFile, error) {
	decoded, err := decodeAttachments(attachments)
	if err != nil {
		return nil, err
	}
	if len(decoded) == 0 {
		return nil, nil
	}
	base := attachmentDir(runID)
	if err := ensureAttachmentBase(attachmentBase()); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	// One directory per prompt: sanitised names from different prompts may
	// collapse to the same file name, and an earlier prompt's staged file must
	// keep the bytes the agent already saw. The whole run directory is still
	// removed when the run stops.
	dir, err := os.MkdirTemp(base, "prompt-")
	if err != nil {
		return nil, err
	}
	if err := secureDirOwner(dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(dir)
		}
	}()
	files := make([]promptFile, 0, len(decoded))
	for i, attachment := range decoded {
		name := attachment.name
		ext := filepath.Ext(name)
		if ext == "" && attachment.mime != "" {
			if exts, _ := mime.ExtensionsByType(attachment.mime); len(exts) > 0 {
				ext = exts[0]
				name += ext
			}
		}
		filePath := filepath.Join(dir, fmt.Sprintf("%02d-%s", i+1, name))
		if err := os.WriteFile(filePath, attachment.data, 0o600); err != nil {
			return nil, err
		}
		_ = os.Chmod(filePath, 0o600)
		files = append(files, promptFile{Name: name, MIME: attachment.mime, Path: filePath})
	}
	success = true
	return files, nil
}

// windowsInvalidNameChars cannot appear in a Windows file name. They are legal
// on Unix, but the same upload must stage on every supported host, so they are
// replaced instead of failing the whole prompt on Windows.
const windowsInvalidNameChars = `<>:"|?*`

// safeAttachmentName keeps only a basename, strips control characters and
// bounds the length. Both separator styles are treated as separators so the
// same payload is safe on Windows, Linux and macOS.
func safeAttachmentName(raw string, index int) string {
	name := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	name = path.Base(name)
	name = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f || r == 0x202e:
			return -1
		case strings.ContainsRune(windowsInvalidNameChars, r):
			return '_'
		default:
			return r
		}
	}, name)
	// Windows silently strips trailing dots and spaces, so the staged path
	// would differ from the one the agent is told about.
	name = strings.TrimRight(name, ". ")
	if name == "" || name == "." || name == ".." || name == "/" {
		name = fmt.Sprintf("attachment-%d", index)
	}
	if len(name) > 120 {
		name = truncateAttachmentName(name, 120)
	}
	// Truncation can strip an all-dot basename down to nothing.
	if name == "" || name == "." || name == ".." {
		name = fmt.Sprintf("attachment-%d", index)
	}
	return name
}

// truncateAttachmentName keeps the extension and never splits a UTF-8 rune.
func truncateAttachmentName(name string, limit int) string {
	ext := filepath.Ext(name)
	if len(ext) > 16 {
		ext = ""
	}
	stem := name[:len(name)-len(ext)]
	budget := limit - len(ext)
	var b strings.Builder
	for _, r := range stem {
		size := utf8.RuneLen(r)
		if b.Len()+size > budget {
			break
		}
		b.WriteString(string(r))
	}
	return strings.TrimRight(b.String(), ". ") + ext
}

// validateAttachmentMIME rejects a declared type that contradicts the actual
// bytes. This catches mislabelled executables and broken image uploads before
// they reach an agent. Generic binary uploads remain allowed.
func validateAttachmentMIME(name, declared string, data []byte) error {
	declared = strings.ToLower(strings.TrimSpace(strings.Split(declared, ";")[0]))
	detected := http.DetectContentType(data)
	detectedFamily := strings.SplitN(detected, "/", 2)[0]
	switch {
	case strings.HasPrefix(declared, "image/"):
		// DetectContentType returns application/octet-stream for newer formats
		// such as AVIF/HEIC. Reject content that is clearly text, but do not
		// reject an image only because the sniffer does not know its format.
		if detectedFamily == "text" {
			return fmt.Errorf("%s does not contain valid image data", name)
		}
	case declared == "application/pdf":
		if detected != "application/pdf" {
			return fmt.Errorf("%s does not contain a valid PDF", name)
		}
	case strings.HasPrefix(declared, "text/"):
		if detectedFamily != "text" && detected != "application/pdf" {
			return fmt.Errorf("%s does not contain text data", name)
		}
	}
	return nil
}

// cleanupStaleAttachments removes per-run directories left behind by a crash
// or a forced kill. Runs normally clean their own directory on stop.
func cleanupStaleAttachments(maxAge time.Duration) {
	cleanupStaleAttachmentsIn(attachmentBase(), maxAge)
}

// cleanupStaleAttachmentsIn is the testable form: it only ever walks the base it
// was given, so a caller cannot accidentally scan another directory.
func cleanupStaleAttachmentsIn(base string, maxAge time.Duration) {
	// Never walk a base that another user pre-created or turned into a symlink:
	// RemoveAll below would otherwise delete directories outside the staging
	// area. A refused base simply leaves the entries for a later start.
	if info, err := os.Lstat(base); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || secureDirOwner(base) != nil {
			return
		}
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(base, entry.Name()))
	}
}

func cleanupPromptAttachments(runID string) {
	base := attachmentBase()
	// Never recurse through a base that another local user pre-created as a
	// symlink (or that is not a plain directory): RemoveAll follows an
	// intermediate symlink and would delete directories outside the staging
	// area. cleanupStaleAttachmentsIn has the same guard for the same reason.
	if info, err := os.Lstat(base); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || secureDirOwner(base) != nil {
		return
	}
	_ = os.RemoveAll(attachmentDir(runID))
}
