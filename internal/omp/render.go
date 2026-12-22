package omp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
)

const (
	maxRenderDiagnostics  = 1 << 20
	maxSessionHeaderBytes = 1 << 20
	maxSessionHeaderLines = 8
)

var errSessionPathResolution = errors.New("omp: native session path resolution failed")

// ErrCustomSessionDir reports that native render cannot resolve sessions from a custom store.
var ErrCustomSessionDir = errors.New("omp: native render does not support custom session directory")

// HasCustomSessionDir reports whether OMP is configured to use a non-default session store.
func HasCustomSessionDir(args []string, environment Environment) bool {
	for _, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		if name == "--session-dir" {
			return true
		}
	}
	dir, _ := environment.Lookup("PI_CODING_AGENT_SESSION_DIR")
	return dir != ""
}

// ResolveSessionPath asks the native renderer to resolve a resumable session.
// It does not start an RPC runtime or implement OMP's session-store rules.
func ResolveSessionPath(ctx context.Context, cfg Config, sessionID string) (string, error) {
	source, err := OpenRenderedSession(ctx, cfg, sessionID, false)
	if err != nil {
		return "", err
	}
	defer source.File.Close()
	return source.File.Name(), nil
}

// SessionSource is an open regular session file and its metadata at open time.
// Consumers must close File when done and use its name only for display.
type SessionSource struct {
	File *os.File
	Info os.FileInfo
}

// OpenSessionSource opens an absolute session path read-only without following a final symlink.
func OpenSessionSource(ctx context.Context, path string) (*SessionSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("session file must be absolute")
	}
	stat, err := os.Lstat(path)
	if err != nil {
		return nil, errors.New("cannot open session file")
	}
	if !stat.Mode().IsRegular() {
		return nil, errors.New("session file must be a regular file")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("cannot open session file")
	}
	stat, err = file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		file.Close()
		return nil, errors.New("session file must be a regular file")
	}
	return &SessionSource{File: file, Info: stat}, nil
}

// OpenRenderedSession resolves a session with native render and returns the very
// file whose header was verified, positioned at the start for snapshotting.
// exactID disables prefix matching for IDs chosen from a listing.
func OpenRenderedSession(ctx context.Context, cfg Config, sessionID string, exactID bool) (*SessionSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Resume != "" || !filepath.IsAbs(cfg.CWD) || !validRenderSessionID(sessionID) {
		return nil, errSessionPathResolution
	}
	if HasCustomSessionDir(cfg.Args, cfg.Environment) {
		return nil, ErrCustomSessionDir
	}
	if err := ValidateArgs(cfg.Args); err != nil {
		return nil, errSessionPathResolution
	}
	cwd, err := filepath.EvalSymlinks(cfg.CWD)
	if err != nil {
		return nil, errSessionPathResolution
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return nil, errSessionPathResolution
	}

	binary := cfg.Binary
	if binary == "" {
		binary = "omp"
	}
	args := make([]string, 0, len(cfg.Args)+4)
	args = append(args, cfg.Args...)
	args = append(args, "render", sessionID, "-q", "-t")
	cmd := exec.Command(binary, args...)
	cmd.Env = ChildEnv(cfg.Environment)
	cmd.Dir = cfg.CWD
	cmd.Stdout = io.Discard
	diagnostics := &limitedBuffer{limit: maxRenderDiagnostics}
	cmd.Stderr = diagnostics
	if err := runProcess(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errSessionPathResolution
	}

	path, ok := parseRenderedSessionPath(diagnostics.Bytes())
	if !ok || !filepath.IsAbs(path) {
		return nil, errSessionPathResolution
	}
	source, err := OpenSessionSource(ctx, path)
	if err == nil {
		err = VerifySessionHeader(ctx, source.File, sessionID, cwd, exactID)
		if err == nil {
			return source, nil
		}
		source.File.Close()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errSessionPathResolution
}

func validRenderSessionID(id string) bool {
	if id == "" || len(id) > 4096 || strings.HasPrefix(id, "-") || strings.ContainsAny(id, "\r\n\x00") {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func parseRenderedSessionPath(diagnostics []byte) (string, bool) {
	line := diagnostics
	if index := bytes.IndexByte(line, '\n'); index >= 0 {
		line = line[:index]
	}
	line = bytes.TrimSuffix(line, []byte{'\r'})
	const prefix = "session  "
	if !bytes.HasPrefix(line, []byte(prefix)) {
		return "", false
	}
	path := string(line[len(prefix):])
	if path == "" || strings.TrimSpace(path) != path || strings.ContainsAny(path, "\r\n\x00") {
		return "", false
	}
	return filepath.Clean(path), true
}

// VerifySessionHeader checks the first session record on an already open file.
// Titles can precede it, but a mismatched session must never be skipped.
func VerifySessionHeader(ctx context.Context, file *os.File, requestedID, expectedCWD string, exactID bool) error {
	// Read the header without advancing the descriptor used for the snapshot.
	decoder := json.NewDecoder(io.NewSectionReader(file, 0, maxSessionHeaderBytes))
	for range maxSessionHeaderLines {
		if err := ctx.Err(); err != nil {
			return err
		}
		var header struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			CWD  string `json:"cwd"`
		}
		if err := decoder.Decode(&header); err != nil {
			return errSessionPathResolution
		}
		if header.Type != "session" {
			continue
		}
		if !validRenderSessionID(header.ID) || !renderSessionIDMatches(header.ID, requestedID, exactID) || !filepath.IsAbs(header.CWD) {
			return errSessionPathResolution
		}
		resolvedCWD, err := filepath.EvalSymlinks(header.CWD)
		if err != nil || filepath.Clean(resolvedCWD) != filepath.Clean(expectedCWD) {
			return errSessionPathResolution
		}
		return nil
	}
	return errSessionPathResolution
}

func renderSessionIDMatches(actual, requested string, exactID bool) bool {
	actual, requested = strings.ToLower(actual), strings.ToLower(requested)
	return actual == requested || !exactID && strings.HasPrefix(actual, requested)
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len() < b.limit {
		remaining := b.limit - b.Len()
		if len(p) > remaining {
			_, _ = b.Buffer.Write(p[:remaining])
			return len(p), nil
		}
		_, _ = b.Buffer.Write(p)
		return len(p), nil
	}
	return len(p), nil
}
