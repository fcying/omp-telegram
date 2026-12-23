package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"omp-telegram/internal/release"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

func update(ctx context.Context, tag string) error {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return errors.New("updates require Linux amd64 or arm64")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if tag == "" {
		// Pin the redirect once so both assets come from the same release.
		latest, err := release.Latest(ctx)
		if err != nil {
			return err
		}
		tag = latest
		if release.IsStable(Version) && !release.Newer(tag, Version) {
			fmt.Printf("No update needed (installed %s, latest %s).\n", Version, tag)
			return nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	fmt.Printf("Updating omp-telegram %s -> %s ...\n", Version, tag)
	backup, err := installRelease(ctx, exe, tag)
	if err != nil {
		return err
	}
	fmt.Printf("Installed %s. Previous binary: %s\nRestart the service to use the new version.\n", tag, backup)
	return nil
}

func releaseGET(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, release.URL+path, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		host := req.URL.Host
		if len(via) >= 5 || req.URL.Scheme != "https" || (host != "github.com" && host != "release-assets.githubusercontent.com" && host != "objects.githubusercontent.com") {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		// Redirect URLs can include signed query strings.
		return nil, fmt.Errorf("cannot download %s from GitHub; check network access", path)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GitHub returned HTTP %d for %s", resp.StatusCode, path)
	}
	return resp, nil
}

func releaseChecksum(ctx context.Context, base, name string) (string, error) {
	resp, err := releaseGET(ctx, base+"SHA256SUMS")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return "", errors.New("cannot read release checksums")
	}
	var sum string
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "./") != name {
			continue
		}
		if sum != "" || len(fields[0]) != 2*sha256.Size {
			return "", errors.New("invalid or duplicate release checksum")
		}
		sum = fields[0]
	}
	if sum == "" {
		return "", fmt.Errorf("no release checksum for %s", name)
	}
	return sum, nil
}

const maxReleaseBytes = 32 << 20

// Apply the same bound to the archive and the extracted binary. Probe EOF
// separately so even the first overflow byte is never written to disk.
func copyRelease(dst io.Writer, src io.Reader, limit int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, limit))
	if err != nil || n < limit {
		return err
	}
	extra, err := io.Copy(io.Discard, io.LimitReader(src, 1))
	if extra != 0 {
		return fmt.Errorf("release file exceeds %d bytes", limit)
	}
	return err
}

func downloadRelease(ctx context.Context, tag, archive string) error {
	base := "download/" + tag + "/"
	name := "omp-telegram-linux-" + runtime.GOARCH + ".txz"
	want, err := releaseChecksum(ctx, base, name)
	if err != nil {
		return err
	}
	resp, err := releaseGET(ctx, base+name)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out, err := os.Create(archive)
	if err != nil {
		return err
	}
	hash := sha256.New()
	err = copyRelease(io.MultiWriter(out, hash), resp.Body, maxReleaseBytes)
	closeErr := out.Close()
	if err != nil {
		return fmt.Errorf("download %s: %w", name, err)
	}
	if closeErr != nil {
		return closeErr
	}
	if hex.EncodeToString(hash.Sum(nil)) != want {
		return fmt.Errorf("SHA-256 mismatch for %s", name)
	}
	return nil
}

func releaseTarPath() string {
	// CommandContext resolves bare names before the child environment is set.
	const primary = "/usr/bin/tar"
	_, err := os.Stat(primary)
	if errors.Is(err, os.ErrNotExist) {
		return "/bin/tar"
	}
	return primary
}

func extractRelease(ctx context.Context, archive string, out *os.File, limit int64) error {
	// Stream just the binary to a file we own. Never unpack archive paths,
	// links, ownership or permissions into the installation directory.
	cmd := exec.CommandContext(ctx, releaseTarPath(), "-xJOf", archive, "omp-telegram")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	err = cmd.Start()
	if err != nil {
		return err
	}
	err = copyRelease(out, stdout, limit)
	if err != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	return waitErr
}

func stageRelease(ctx context.Context, archive, candidate, tag string) error {
	out, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	err = extractRelease(ctx, archive, out, maxReleaseBytes)
	if err == nil {
		err = out.Sync()
	}
	closeErr := out.Close()
	if err != nil {
		return fmt.Errorf("cannot extract release (requires tar and xz): %w", err)
	}
	if closeErr != nil {
		return closeErr
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, candidate, "--version")
	cmd.Env = []string{}
	cmd.Dir = filepath.Dir(candidate)
	output, err := cmd.Output()
	line := strings.TrimSpace(string(output))
	version, _, _ := strings.Cut(line, " (")
	if err != nil || version != "omp-telegram "+tag || strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("downloaded binary failed version check for %s", tag)
	}
	return nil
}

func installRelease(ctx context.Context, exe, tag string) (string, error) {
	current, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer current.Close()
	err = syscall.Flock(int(current.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return "", fmt.Errorf("cannot lock executable for update: %w", err)
	}
	original, err := current.Stat()
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".omp-update-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "release.txz")
	candidate := filepath.Join(dir, "omp-telegram")
	err = downloadRelease(ctx, tag, archive)
	if err != nil {
		return "", err
	}
	err = stageRelease(ctx, archive, candidate, tag)
	if err != nil {
		return "", err
	}
	stat := original.Sys().(*syscall.Stat_t)
	err = os.Chown(candidate, int(stat.Uid), int(stat.Gid))
	if err != nil {
		return "", err
	}
	err = os.Chmod(candidate, original.Mode().Perm())
	if err != nil {
		return "", err
	}
	err = ctx.Err()
	if err != nil {
		return "", err
	}
	// Never overwrite a prior backup. Both paths are on the same filesystem.
	backup := exe + ".bak-" + strings.TrimPrefix(filepath.Base(dir), ".omp-update-")
	err = os.Link(exe, backup)
	if err != nil {
		return "", fmt.Errorf("cannot back up executable: %w", err)
	}
	linked, err := os.Lstat(backup)
	if err != nil || !os.SameFile(original, linked) {
		os.Remove(backup)
		return "", errors.New("executable changed during update")
	}
	err = os.Rename(candidate, exe)
	if err != nil {
		os.Remove(backup)
		return "", err
	}
	return backup, nil
}
