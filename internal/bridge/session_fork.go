package bridge

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const sessionForkMaxHops = 64

// sessionHeader is the identity record omp writes first in every session file.
type sessionHeader struct {
	Type           string `json:"type"`
	ID             string `json:"id"`
	ParentSession  string `json:"parentSession"`
	ContinuationOf string `json:"continuationOf"`
}

func readSessionHeader(path string) (sessionHeader, bool) {
	f, err := os.Open(path)
	if err != nil {
		return sessionHeader{}, false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for lines := 0; scanner.Scan() && lines < sessionForkMaxHops; lines++ {
		var header sessionHeader
		if json.Unmarshal(scanner.Bytes(), &header) == nil && header.Type == "session" && header.ID != "" {
			return header, true
		}
	}
	return sessionHeader{}, false
}

// findSessionFileByID locates the file for id in dir, accepting both the plain
// "<id>.jsonl" name and omp's "<timestamp>_<id>.jsonl" form.
func findSessionFileByID(dir, id string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	suffix := "_" + strings.ToLower(id) + ".jsonl"
	exact := strings.ToLower(id) + ".jsonl"
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := strings.ToLower(entry.Name())
		if name != exact && !strings.HasSuffix(name, suffix) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if header, ok := readSessionHeader(path); ok && strings.EqualFold(header.ID, id) {
			return path
		}
	}
	return ""
}

// sessionFileHeaderMatches reports whether file's own header identifies id, so
// a reported identity can be trusted before following its continuation chain.
func sessionFileHeaderMatches(file, id string) bool {
	header, ok := readSessionHeader(file)
	return ok && strings.EqualFold(header.ID, id)
}

// sessionContinuesFrom reports whether file is the requested session or a
// continuation forked from it. The requested ID may be a case-insensitive prefix.
func sessionContinuesFrom(file, requestedID string) bool {
	if requestedID == "" {
		return false
	}
	prefix := strings.ToLower(requestedID)
	return sessionChainMatches(file, func(id, _ string) bool {
		return strings.HasPrefix(strings.ToLower(id), prefix)
	})
}

// sessionFileContinuesFrom reports whether file is target or a continuation
// forked from the session saved at target.
func sessionFileContinuesFrom(file, target, targetID string) bool {
	if target == "" || targetID == "" {
		return false
	}
	return sessionChainMatches(file, func(id, path string) bool {
		return strings.EqualFold(id, targetID) && sameSessionFile(path, target)
	})
}

func sessionChainMatches(file string, match func(id, path string) bool) bool {
	seen := make(map[string]bool, sessionForkMaxHops)
	for hops := 0; hops < sessionForkMaxHops && file != ""; hops++ {
		header, ok := readSessionHeader(file)
		if !ok {
			return false
		}
		if match(header.ID, file) {
			return true
		}
		key := strings.ToLower(header.ID)
		if seen[key] {
			return false
		}
		seen[key] = true
		// Ordinary user forks also have parentSession. Only continuationOf
		// authorizes following the conversation to a different file.
		parent := header.ContinuationOf
		if parent == "" || header.ParentSession != "" && !strings.EqualFold(header.ParentSession, parent) {
			return false
		}
		file = findSessionFileByID(filepath.Dir(file), parent)
	}
	return false
}
