package store

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/wuxujun/ai-agent/internal/policy"
)

// SQLiteDataDirectory follows Open's backend fallback and modernc's filename
// handling. It resolves the database itself before taking its parent, so a
// symlinked database cannot leave the actual data directory unprotected.
// An empty result means the backend has no local persistent SQLite file.
func SQLiteDataDirectory(kind, dsn string) (string, error) {
	switch kind {
	case "memory", "postgres", "redis":
		return "", nil
	}
	if dsn == "" {
		dsn = "data/agent.db"
	}
	filename := dsn
	if strings.HasPrefix(dsn, "file:") {
		u, err := url.Parse(dsn)
		if err != nil || (u.Host != "" && u.Host != "localhost") {
			return "", errors.New("invalid SQLite file URI")
		}
		filename = u.Path
		if u.Opaque != "" {
			filename, err = url.PathUnescape(u.Opaque)
			if err != nil {
				return "", errors.New("invalid SQLite file URI path")
			}
		}
		// SQLite applies repeated mode parameters in order; '+' is literal
		// in a SQLite URI, unlike net/url's form-style Query decoding.
		mode := ""
		for _, parameter := range strings.Split(u.RawQuery, "&") {
			key, value, _ := strings.Cut(parameter, "=")
			key, keyErr := url.PathUnescape(key)
			value, valueErr := url.PathUnescape(value)
			if keyErr != nil || valueErr != nil {
				return "", errors.New("invalid SQLite URI parameter")
			}
			if key == "mode" {
				mode = value
			}
		}
		if mode == "memory" || filename == ":memory:" || filename == "" {
			return "", nil
		}
	} else if i := strings.IndexByte(dsn, '?'); i >= 1 {
		// modernc strips driver query parameters from non-URI filenames.
		filename = dsn[:i]
	}
	if filename == ":memory:" {
		return "", nil
	}
	if strings.ContainsRune(filename, '\x00') {
		return "", errors.New("invalid SQLite filename")
	}
	real, err := policy.CanonicalPath(filename)
	if err != nil {
		return "", errors.New("cannot resolve SQLite data path")
	}
	return filepath.Dir(real), nil
}
