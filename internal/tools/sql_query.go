package tools

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/policy"
	"github.com/wuxujun/ai-agent/internal/types"
	"modernc.org/libc"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"modernc.org/sqlite/vfs"
)

type SQLQueryTool struct{}

const (
	maxSQLResultBytes = 1 << 20
	maxSQLResultRows  = 100
)

func (t *SQLQueryTool) Name() string {
	return "sql_query"
}

func (t *SQLQueryTool) RiskLevel() types.RiskLevel {
	return types.RiskLevelLow
}

func (t *SQLQueryTool) RetryPolicy() RetryPolicy {
	return RetryPolicy{}
}

func (t *SQLQueryTool) Description() string {
	return "Execute SELECT, WITH, or EXPLAIN SELECT queries against an existing workspace SQLite database (WAL databases are unsupported). Uses SQL token checks, a read-only connection, and configured memory/time limits. Results are limited to 100 rows and 1 MiB per observation/evidence text."
}

func (t *SQLQueryTool) Parameters() map[string]any {
	return map[string]any{
		"path":  map[string]any{"type": "string", "description": "Workspace-relative path to SQLite database file (defaults to 'data/agent.db')"},
		"query": map[string]any{"type": "string", "description": "SQL SELECT query to execute"},
	}
}

func (t *SQLQueryTool) Validate(params map[string]any) error {
	query, _ := params["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return fmt.Errorf("sql_query requires non-empty query")
	}

	path, _ := params["path"].(string)
	path = strings.TrimSpace(path)
	if path != "" && (filepath.IsAbs(path) || strings.Contains(path, "..") || strings.ContainsAny(path, "?#\x00")) {
		return fmt.Errorf("invalid database path")
	}

	// This is a conservative SQLite token check, not a SQL AST parser.
	if err := ValidateSQLReadOnly(query); err != nil {
		return fmt.Errorf("SQL safety check failed: %w", err)
	}

	return nil
}

func (t *SQLQueryTool) Execute(ctx context.Context, workspace string, params map[string]interface{}) (*ToolResult, error) {
	if err := policy.ValidateWorkspace(workspace); err != nil {
		return nil, fmt.Errorf("sql_query policy violation: %w", err)
	}
	// Not every caller goes through planner validation.
	if err := t.Validate(params); err != nil {
		return nil, err
	}
	memoryBytes, seconds, err := config.Get().Tool.SQLQuery.Limits()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, min(time.Duration(seconds)*time.Second, toolTimeout()))
	defer cancel()
	path, _ := params["path"].(string)
	path = strings.TrimSpace(path)
	if path == "" {
		path = "data/agent.db"
	}

	query, _ := params["query"].(string)
	query = strings.TrimSpace(query)

	fullPath := filepath.Join(workspace, path)
	if err := policy.ValidateReadPath(workspace, fullPath); err != nil {
		return nil, fmt.Errorf("sql_query policy violation: %w", err)
	}

	if info, err := os.Stat(fullPath); err != nil || !info.Mode().IsRegular() {
		if err == nil {
			err = fmt.Errorf("database path is not a regular file")
		}
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	db, err := openWorkspaceSQLite(workspace, path, memoryBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize database: %w", err)
	}
	defer conn.Close()
	// Heap limits do not reject virtual zero blobs; a length limit also bounds
	// these values before materialization, including inside malicious views.
	if _, err := sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_LENGTH, memoryBytes); err != nil {
		return nil, err
	}

	// The caller's timeout/cancellation applies to opening and iterating too.
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("SQL execution error: %w", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to read columns: %w", err)
	}

	// Reserve room for the observation prefix and truncation marker. Account for
	// column names, separators, and newlines as well as cell data in both outputs.
	const dataBudget = maxSQLResultBytes - 128
	var output []string
	outputBytes := 0
	appendLine := func(parts []string) bool {
		size := 0
		if len(parts) > 0 {
			size = (len(parts) - 1) * len(" | ")
		}
		if len(output) > 0 {
			size++
		}
		for _, part := range parts {
			size += len(part)
		}
		if size > dataBudget-outputBytes {
			return false
		}
		output = append(output, strings.Join(parts, " | "))
		outputBytes += size
		return true
	}
	truncated := !appendLine(cols)

	// Prepare pointers for scanning
	vals := make([]interface{}, len(cols))
	valPtrs := make([]interface{}, len(cols))
	for i := range vals {
		valPtrs[i] = &vals[i]
	}

	rowCount := 0
	for !truncated && rows.Next() {
		if rowCount == maxSQLResultRows {
			truncated = true
			break
		}
		if err := rows.Scan(valPtrs...); err != nil {
			return nil, fmt.Errorf("scan error: %w", err)
		}

		var rowStrs []string
		for _, val := range vals {
			if val == nil {
				rowStrs = append(rowStrs, "NULL")
			} else {
				// Convert to string representation
				switch v := val.(type) {
				case []byte:
					// The driver has already materialized the cell; avoid another
					// unbounded allocation when rendering it.
					if len(v) > dataBudget-outputBytes {
						truncated = true
						break
					}
					rowStrs = append(rowStrs, string(v))
				case string:
					rowStrs = append(rowStrs, v)
				default:
					rowStrs = append(rowStrs, fmt.Sprintf("%v", v))
				}
			}
		}
		if truncated || !appendLine(rowStrs) {
			truncated = true
			break
		}
		rowCount++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("row iteration error: %w", err)
	}
	if truncated {
		output = append(output, "...[truncated, row or byte limit reached]")
	}

	observation := strings.Join(output, "\n")

	return &ToolResult{
		Query:       query,
		Observation: fmt.Sprintf("Query result. Showing %d row(s):\n%s", rowCount, observation),
		Evidence: []types.Evidence{{
			Path:  path,
			Lines: output,
			Query: query,
		}},
	}, nil
}

// Filenames are opened as literal filesystem paths, never URI parameters.
// modernc applies _pragma to every newly opened connection, including replacements.
func openReadOnlySQLite(path string) (*readOnlySQLite, error) {
	memoryBytes, _, err := config.Get().Tool.SQLQuery.Limits()
	if err != nil {
		return nil, err
	}
	return openWorkspaceSQLite(filepath.Dir(path), filepath.Base(path), memoryBytes)
}

// modernc v1.50.1 ignores nofollow=1. Pin the file through os.Root instead:
// SQLite's VFS can only read this handle, never reopen an attacker-swapped path.
// The fs.FS VFS does not support WAL; reject that format rather than read stale data.
func openWorkspaceSQLite(workspace, path string, memoryBytes int) (*readOnlySQLite, error) {
	if sqliteMemoryConfigErr != nil {
		return nil, sqliteMemoryConfigErr
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("database must be a regular file: %v", err)
	}
	var header [20]byte
	if _, err := file.ReadAt(header[:], 0); err != nil && err != io.EOF {
		file.Close()
		return nil, err
	}
	if header[18] == 2 || header[19] == 2 {
		file.Close()
		return nil, fmt.Errorf("WAL databases are unsupported by the pinned read-only VFS")
	}
	name, filesystem, err := vfs.New(pinnedSQLiteFile{file, info})
	if err != nil {
		file.Close()
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: "/database", RawQuery: url.Values{
		"mode": {"ro"}, "nofollow": {"1"}, "vfs": {name},
		// The URI preserves this order; modernc executes in lexicographic order.
		"_pragma": {"query_only(1)", "trusted_schema(0)", fmt.Sprintf("hard_heap_limit(%d)", memoryBytes), "mmap_size(0)"},
	}.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		filesystem.Close()
		file.Close()
		return nil, err
	}
	return &readOnlySQLite{DB: db, filesystem: filesystem, file: file}, nil
}

type pinnedSQLiteFile struct {
	file *os.File
	info fs.FileInfo
}

func (p pinnedSQLiteFile) Open(name string) (fs.File, error) {
	if name != "database" && name != "/database" {
		return nil, fs.ErrNotExist
	}
	return &pinnedSQLiteReader{SectionReader: io.NewSectionReader(p.file, 0, p.info.Size()), info: p.info}, nil
}

type pinnedSQLiteReader struct {
	*io.SectionReader
	info fs.FileInfo
}

func (r *pinnedSQLiteReader) Stat() (fs.FileInfo, error) { return r.info, nil }
func (r *pinnedSQLiteReader) Close() error               { return nil }

type readOnlySQLite struct {
	*sql.DB
	filesystem *vfs.FS
	file       *os.File
	once       sync.Once
	closeErr   error
}

func (db *readOnlySQLite) Close() error {
	db.once.Do(func() { db.closeErr = errors.Join(db.DB.Close(), db.filesystem.Close(), db.file.Close()) })
	return db.closeErr
}

// ValidateSQLReadOnly checks that the SQL query is strictly read-only
// and doesn't contain any mutating keywords or operations.
func ValidateSQLReadOnly(query string) error {
	tokens, err := tokenizeSQL(query)
	if err != nil {
		return err
	}

	if len(tokens) == 0 {
		return fmt.Errorf("empty query")
	}

	// Block list of mutating verbs
	forbidden := map[string]bool{
		"INSERT":   true,
		"UPDATE":   true,
		"DELETE":   true,
		"DROP":     true,
		"ALTER":    true,
		"CREATE":   true,
		"TRUNCATE": true,
		"MERGE":    true,
		"GRANT":    true,
		"REVOKE":   true,
		"INTO":     true, // Blocks SELECT INTO
		"PRAGMA":   true, // Some pragmas run during preparation, even under EXPLAIN.
		"ATTACH":   true,
		"DETACH":   true,
		"VACUUM":   true,
		"REINDEX":  true,
		"ANALYZE":  true,
	}

	for _, token := range tokens {
		upper := strings.ToUpper(token)
		if forbidden[upper] {
			return fmt.Errorf("query contains mutating token %q which is prohibited in read-only queries", token)
		}
	}

	// Ensure each statement (separated by ;) starts with SELECT, WITH, or EXPLAIN
	newStmt := true
	for _, token := range tokens {
		if newStmt {
			upper := strings.ToUpper(token)
			if upper != "SELECT" && upper != "WITH" && upper != "EXPLAIN" {
				return fmt.Errorf("statement starts with forbidden verb %q (only SELECT, WITH, and EXPLAIN are allowed)", token)
			}
			newStmt = false
		}
		if token == ";" {
			newStmt = true
		}
	}

	return nil
}

func tokenizeSQL(query string) ([]string, error) {
	if strings.IndexByte(query, 0) >= 0 {
		return nil, fmt.Errorf("NUL byte in query")
	}
	var tokens []string
	var buf strings.Builder
	runes := []rune(query)
	n := len(runes)

	for i := 0; i < n; {
		r := runes[i]
		// SQLite can treat a token-leading UTF-8 BOM as whitespace. Reject it
		// outside literals/comments so it cannot hide PRAGMA from this check.
		if r == '\ufeff' {
			return nil, fmt.Errorf("BOM outside quoted SQL literal or comment")
		}

		// Skip inline comments
		if r == '-' && i+1 < n && runes[i+1] == '-' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			i += 2
			for i < n && runes[i] != '\n' {
				i++
			}
			continue
		}

		// Skip block comments
		if r == '/' && i+1 < n && runes[i+1] == '*' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			i += 2
			foundEnd := false
			for i < n {
				if runes[i] == '*' && i+1 < n && runes[i+1] == '/' {
					i += 2
					foundEnd = true
					break
				}
				i++
			}
			if !foundEnd {
				return nil, fmt.Errorf("unclosed comment block")
			}
			continue
		}

		// Handle string literals (treat as token placeholder to avoid false-positives inside strings)
		if r == '[' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			i++
			foundEnd := false
			for i < n {
				if runes[i] == ']' {
					i++
					foundEnd = true
					break
				}
				i++
			}
			if !foundEnd {
				return nil, fmt.Errorf("unclosed bracketed identifier")
			}
			tokens = append(tokens, "[identifier]")
			continue
		}
		if r == '\'' || r == '"' || r == '`' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			quote := r
			i++
			foundEnd := false
			for i < n {
				if runes[i] == quote {
					if i+1 < n && runes[i+1] == quote {
						i += 2
						continue
					}
					i++
					foundEnd = true
					break
				}
				i++
			}
			if !foundEnd {
				return nil, fmt.Errorf("unclosed string literal")
			}
			tokens = append(tokens, "'string'")
			continue
		}

		// Whitespace
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			i++
			continue
		}

		// Separators
		if r == ';' || r == '(' || r == ')' || r == ',' {
			if buf.Len() > 0 {
				tokens = append(tokens, buf.String())
				buf.Reset()
			}
			tokens = append(tokens, string(r))
			i++
			continue
		}

		buf.WriteRune(r)
		i++
	}

	if buf.Len() > 0 {
		tokens = append(tokens, buf.String())
	}

	return tokens, nil
}

var sqliteMemoryConfigErr error

func init() {
	// This SQLite build defaults MEMSTATUS off, which disables heap enforcement.
	// Configure it before any connection initializes SQLite; fail closed if late.
	tls := libc.NewTLS()
	p := tls.Alloc(8)
	libc.VaList(p, int32(1))
	if rc := sqlite3.Xsqlite3_config(tls, sqlite3.SQLITE_CONFIG_MEMSTATUS, p); rc != sqlite3.SQLITE_OK {
		sqliteMemoryConfigErr = fmt.Errorf("cannot enable SQLite heap accounting: code %d", rc)
	}
	tls.Free(8)
	tls.Close()
	Register(&SQLQueryTool{})
}
