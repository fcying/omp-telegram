package bridge

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"omp-telegram/internal/omp"
)

const maxPlanBytes = 256 << 10

func planSessionLocal(workspace, sessionFile string) bool {
	relative, err := filepath.Rel(workspace, sessionFile)
	return err == nil && filepath.IsAbs(workspace) && filepath.IsLocal(relative)
}

// OMP v19.8.8 session-manager.ts removes .jsonl; local-root.ts appends
// "local". plan-files.ts lists direct children ending in plan.md. Accept
// only this session-local subset, not arbitrary state paths or temp roots.
// Never open the path from the event: it must match our derived path exactly.
func planLeaf(sessionFile, reported string) string {
	stem, ok := strings.CutSuffix(sessionFile, ".jsonl")
	if !ok || !filepath.IsAbs(stem) || filepath.Clean(stem) != stem || filepath.Dir(sessionFile) != filepath.Dir(stem) || stem == "/" {
		return ""
	}
	name := filepath.Base(reported)
	if !strings.HasSuffix(strings.ToLower(name), "plan.md") || strings.ContainsAny(name, "\\\x00\r\n") ||
		reported != filepath.Join(stem, "local", name) {
		return ""
	}
	return name
}

// Pin each directory before descending. A symlink swap at any component
// cannot redirect a subsequent lookup, even inside the artifacts directory.
func openPlanDir(path string) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, err
	}
	for part := range strings.SplitSeq(path[1:], "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, flags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func openPlanRegular(dir int, name string) *os.File {
	var before, after unix.Stat_t
	err := unix.Fstatat(dir, name, &before, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 {
		return nil
	}
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil
	}
	err = unix.Fstat(fd, &after)
	if err != nil || after.Mode&unix.S_IFMT != unix.S_IFREG || after.Nlink != 1 || before.Dev != after.Dev || before.Ino != after.Ino {
		_ = unix.Close(fd)
		return nil
	}
	return os.NewFile(uintptr(fd), name)
}

// TDLib's entity cleanup replaces or drops these characters even inside pre.
// Reject them rather than asking the user to approve a different rendering.
func changedByTelegram(r rune) bool {
	return r < ' ' && r != '\n' || r >= '\u2028' && r <= '\u202e' || r == '\u0333' || r == '\u033f' || r == '\u030a'
}

func readSessionPlan(ctx context.Context, workspace, sessionFile, sessionID, leaf string) []byte {
	if ctx.Err() != nil || !planSessionLocal(workspace, sessionFile) || sessionID == "" || leaf == "" || filepath.Base(leaf) != leaf {
		return nil
	}
	dir, err := openPlanDir(filepath.Dir(sessionFile))
	if err != nil {
		return nil
	}
	defer unix.Close(dir)
	base := filepath.Base(sessionFile)
	session := openPlanRegular(dir, base)
	if session == nil {
		return nil
	}
	defer session.Close()
	err = omp.VerifySessionHeader(ctx, session, sessionID, workspace, true)
	if err != nil {
		return nil
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	artifacts, err := unix.Openat(dir, strings.TrimSuffix(base, ".jsonl"), flags, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(artifacts)
	local, err := unix.Openat(artifacts, "local", flags, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(local)
	file := openPlanRegular(local, leaf)
	if file == nil {
		return nil
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || before.Size() <= 0 || before.Size() > maxPlanBytes || ctx.Err() != nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(file, maxPlanBytes+1))
	if err != nil || int64(len(body)) != before.Size() || !utf8.Valid(body) || bytes.IndexFunc(body, changedByTelegram) >= 0 || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	after, err := file.Stat()
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || ctx.Err() != nil {
		return nil
	}
	return body
}
