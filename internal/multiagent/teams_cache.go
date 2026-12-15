package multiagent

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// teamsFileCandidates is the historical lookup order for teams.yaml.
var teamsFileCandidates = []string{"teams.yaml", "../teams.yaml", "../../teams.yaml"}

type teamsFileStamp struct {
	path    string
	size    int64
	modTime time.Time
}

// teamsFileCache avoids re-reading teams.yaml on every task and keeps the
// last successfully parsed content when an edit introduces invalid YAML.
var teamsFileCache struct {
	sync.Mutex
	stamp     teamsFileStamp
	data      []byte // last content that parsed successfully
	lastError error  // most recent parse error, nil when current file is valid
}

// loadTeamsFileCached returns raw teams.yaml content that is known to parse.
// ok is false when no teams.yaml exists (callers use built-in defaults).
func loadTeamsFileCached() ([]byte, bool) {
	stamp, found := statTeamsFile()

	teamsFileCache.Lock()
	defer teamsFileCache.Unlock()

	if !found {
		teamsFileCache.stamp = teamsFileStamp{}
		teamsFileCache.data = nil
		teamsFileCache.lastError = nil
		return nil, false
	}
	if stamp == teamsFileCache.stamp {
		return teamsFileCache.data, teamsFileCache.data != nil
	}

	data, err := os.ReadFile(stamp.path)
	if err != nil {
		log.Error("Failed to read teams.yaml; keeping last valid configuration", "path", stamp.path, "error", err)
		teamsFileCache.lastError = err
		return teamsFileCache.data, teamsFileCache.data != nil
	}
	var probe TeamsConfig
	if err := yaml.Unmarshal(data, &probe); err != nil {
		teamsFileCache.stamp = stamp // do not re-parse the same broken file on every call
		teamsFileCache.lastError = err
		if teamsFileCache.data != nil {
			log.Error("Failed to parse teams.yaml; keeping last valid configuration", "path", stamp.path, "error", err)
		} else {
			log.Error("Failed to parse teams.yaml and no previous valid configuration exists; using defaults", "path", stamp.path, "error", err)
		}
		return teamsFileCache.data, teamsFileCache.data != nil
	}
	// Strict decoding surfaces misspelled keys that yaml.Unmarshal silently
	// ignores. It only warns so existing deployments keep working.
	if err := teamsUnknownFieldsError(data); err != nil {
		log.Warn("teams.yaml contains unknown or misspelled fields; they are ignored", "path", stamp.path, "error", err)
	}
	teamsFileCache.stamp = stamp
	teamsFileCache.data = data
	teamsFileCache.lastError = nil
	return data, true
}

// teamsUnknownFieldsError decodes strictly and returns an error naming any
// field TeamsConfig does not know. Valid or empty documents return nil.
func teamsUnknownFieldsError(data []byte) error {
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	var probe TeamsConfig
	if err := strict.Decode(&probe); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func statTeamsFile() (teamsFileStamp, bool) {
	candidates := teamsFileCandidates
	// AI_AGENT_TEAMS_FILE pins the file so lookup no longer depends on the
	// process working directory.
	if explicit := strings.TrimSpace(os.Getenv("AI_AGENT_TEAMS_FILE")); explicit != "" {
		candidates = []string{explicit}
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		path, err := filepath.Abs(candidate)
		if err != nil {
			path = candidate
		}
		return teamsFileStamp{path: path, size: info.Size(), modTime: info.ModTime()}, true
	}
	return teamsFileStamp{}, false
}

// TeamsConfigLoadError reports the most recent teams.yaml read/parse error.
// It is nil when the current file is valid or absent. Readiness checks can
// use it to surface that a stale (last valid) configuration is being served.
func TeamsConfigLoadError() error {
	teamsFileCache.Lock()
	defer teamsFileCache.Unlock()
	return teamsFileCache.lastError
}

// resetTeamsFileCacheForTest clears cached state between tests.
func resetTeamsFileCacheForTest() {
	teamsFileCache.Lock()
	defer teamsFileCache.Unlock()
	teamsFileCache.stamp = teamsFileStamp{}
	teamsFileCache.data = nil
	teamsFileCache.lastError = nil
}
