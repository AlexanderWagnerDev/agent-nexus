package host

import (
	"bufio"
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AlexanderWagnerDev/agent-nexus/internal/protocol"
)

// childEnv is the environment handed to an agent process. AgentNexus' own
// secrets (update tokens, hub API tokens) must not be inherited by a
// prompt-injected or malicious agent. The agent's own credentials are files it
// manages itself and are never added here.
func childEnv() []string {
	parent := os.Environ()
	out := make([]string, 0, len(parent))
	for _, entry := range parent {
		key := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			key = entry[:i]
		}
		upper := strings.ToUpper(key)
		if upper == "GITHUB_TOKEN" || upper == "GH_TOKEN" ||
			upper == "NEXUS_GITHUB_TOKEN" || upper == "NEXUS_PASSWORD" || upper == "NEXUS_METRICS_TOKEN" {
			continue
		}
		if strings.HasPrefix(upper, "NEXUS_") &&
			(strings.HasSuffix(upper, "_TOKEN") || strings.HasSuffix(upper, "_SECRET") || strings.HasSuffix(upper, "_KEY")) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func pageMessages(all []protocol.Message, offset, limit int) (protocol.Transcript, error) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	total := len(all)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	tr := protocol.Transcript{Messages: all[offset:end], Total: total}
	if end < total {
		tr.Next = end
	}
	return tr, nil
}

// searchJSONL is a tolerant, linear transcript search used by adapters that
// store JSONL. It is intentionally simple: the host cache/FTS5 index is a
// later optimization, but search must already work without the hub storing
// any content.
func searchJSONL(ctx context.Context, root, agent, query string, limit int, extract func([]byte) (string, time.Time)) ([]protocol.SearchHit, error) {
	if limit <= 0 {
		limit = 50
	}
	q := strings.ToLower(query)
	var hits []protocol.SearchHit
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(hits) >= limit {
			return filepath.SkipAll
		}
		if !strings.HasSuffix(path, ".jsonl") && !strings.HasSuffix(path, ".jsonl.zst") && !strings.HasSuffix(path, ".json") {
			return nil
		}
		rc, err := openSessionFile(path)
		if err != nil {
			return nil
		}
		defer rc.Close()
		nativeID := sessionIDFromFilename(path)
		title := ""
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 64*1024), 16<<20)
		for sc.Scan() {
			line := sc.Bytes()
			if !strings.Contains(strings.ToLower(string(line)), q) {
				continue
			}
			text, ts := extract(line)
			if strings.TrimSpace(text) == "" {
				continue
			}
			snippet := searchSnippet(text, query)
			hits = append(hits, protocol.SearchHit{NativeID: nativeID, Agent: agent, Title: title, Snippet: snippet, At: ts})
			if len(hits) >= limit {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return hits, err
}

// searchSnippet returns a compact window around the first case-insensitive
// match. It is shared by the JSONL and document-based search adapters.
func searchSnippet(text, query string) string {
	idx := strings.Index(strings.ToLower(text), strings.ToLower(query))
	if idx < 0 {
		idx = 0
	}
	start := idx - 80
	if start < 0 {
		start = 0
	}
	end := idx + len(query) + 120
	if end > len(text) {
		end = len(text)
	}
	return strings.TrimSpace(strings.ReplaceAll(text[start:end], "\n", " "))
}

// eachJSONLine streams a JSONL file with the large-line buffer the agent
// stores need. A malformed or oversized line is skipped by the caller.
func eachJSONLine(path string, fn func(line []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		if err := fn(sc.Bytes()); err != nil {
			return err
		}
	}
	return sc.Err()
}

// flattenContent flattens the common content shapes (plain string, text block,
// parts array, nested message) that agent JSONL stores use.
func flattenContent(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if text := flattenContent(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, key := range []string{"text", "thinking", "content", "message"} {
			if text := flattenContent(x[key]); text != "" {
				return text
			}
		}
	}
	return ""
}

// stringFromMap returns the first non-empty string value for the given keys.
func stringFromMap(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func sessionIDFromFilename(path string) string {
	name := filepath.Base(path)
	name = strings.TrimSuffix(name, ".zst")
	name = strings.TrimSuffix(name, ".jsonl")
	name = strings.TrimSuffix(name, ".json")
	if strings.HasPrefix(name, "rollout-") {
		// rollout-2026-09-20T23-16-25-<uuid>
		parts := strings.Split(name, "-")
		if len(parts) >= 7 {
			return strings.Join(parts[len(parts)-5:], "-")
		}
	}
	return name
}

// likePattern escapes LIKE metacharacters so a search for "%" or "_" matches
// those characters instead of every row. Queries that use it must add
// ESCAPE '\'.
func likePattern(query string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + replacer.Replace(query) + "%"
}

func sliceContains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func sqliteTableExists(db *sql.DB, table string) bool {
	exists, err := sqliteTableExistsErr(db, table)
	return err == nil && exists
}

// sqliteTableExistsErr distinguishes a missing table from a failed schema
// lookup. Discovery paths use it so a broken sqlite_master query is not
// mistaken for an empty store.
func sqliteTableExistsErr(db *sql.DB, table string) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func sqliteTableColumns(db *sql.DB, table string) map[string]bool {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey) == nil {
			columns[name] = true
		}
	}
	return columns
}

// fileURI renders a local path as a standards-compliant file URL. Windows
// drive letters need the empty authority form (file:///C:/...), otherwise a
// parser treats the drive letter as the host.
func fileURI(path string) string {
	slash := strings.ReplaceAll(path, `\`, "/")
	if len(slash) >= 2 && slash[1] == ':' {
		// The leading slash makes the drive letter part of the path instead of
		// a URL host; url.URL also escapes spaces, '#' and '%' correctly.
		return (&url.URL{Scheme: "file", Path: "/" + slash}).String()
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

// metadataCache keeps the parsed metadata of unchanged agent session files.
// Discovery used to re-read every transcript on every poll; keying on the file
// fingerprint means one changed file costs one parse instead of a full store
// re-read.
type metadataCache struct {
	mu      sync.Mutex
	entries map[string]cachedMetadata
}

type cachedMetadata struct {
	modTime time.Time
	size    int64
	session protocol.Session
}

const metadataCacheLimit = 20000

func (c *metadataCache) get(path string, modTime time.Time, size int64) (protocol.Session, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok || !entry.modTime.Equal(modTime) || entry.size != size {
		return protocol.Session{}, false
	}
	return entry.session, true
}

func (c *metadataCache) put(path string, modTime time.Time, size int64, session protocol.Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= metadataCacheLimit {
		c.entries = make(map[string]cachedMetadata, metadataCacheLimit)
	}
	c.entries[path] = cachedMetadata{modTime: modTime, size: size, session: session}
}
