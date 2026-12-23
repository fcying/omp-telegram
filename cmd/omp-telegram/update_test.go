package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestUpdateRejectsUnsupportedArguments(t *testing.T) {
	for _, args := range [][]string{
		{"update", "--dev"}, {"update", "--check"}, {"update", "dev-latest"},
		{"update", "v1.2.3-rc1"}, {"update", "v01.2.3"}, {"update", "v1.2"},
		{"update", "v1.2.3/other"}, {"update", "v1.2.3", "extra"}, {"--check", "update"},
	} {
		out, stderr, err := cliCommand(t, false, args...)
		if err == nil || out != "" || !strings.Contains(stderr, "Usage: omp-telegram update") {
			t.Fatalf("unexpected result for %q: %q, %q, %v", args, out, stderr, err)
		}
	}
}

// Only the isolated CLI subprocess uses this transport. All release URLs are
// still built by the real updater, including GitHub's latest tag redirect.
type updateTransport struct {
	scenario string
}

func (f updateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{Request: r, StatusCode: 200, Header: make(http.Header), Body: http.NoBody}
	name := "omp-telegram-linux-" + runtime.GOARCH + ".txz"
	const releases = "https://github.com/fcying/omp-telegram/releases/"
	const tag = "v0.18.10"
	const base = releases + "download/" + tag + "/"
	switch r.URL.String() {
	case releases + "latest":
		if f.scenario == "pinned" {
			return nil, fmt.Errorf("pinned upgrade queried latest")
		}
		resp.StatusCode = http.StatusFound
		resp.Header.Set("Location", releases+"tag/"+tag)
	case base + "SHA256SUMS", base + name:
		data, err := os.ReadFile("release.txz")
		if err != nil {
			return nil, err
		}
		if r.URL.String() == base+"SHA256SUMS" {
			line := fmt.Sprintf("%x  ./%s\n", sha256.Sum256(data), name)
			switch f.scenario {
			case "duplicate":
				line += line
			case "missing":
				line = strings.Replace(line, name, "other.txz", 1)
			}
			resp.Body = io.NopCloser(strings.NewReader(line))
		} else {
			if f.scenario == "corrupt" {
				data = append(data, 'x')
			}
			resp.Body = io.NopCloser(bytes.NewReader(data))
		}
	default:
		return nil, fmt.Errorf("unexpected release URL")
	}
	return resp, nil
}

func TestUpdateReleaseSizeLimit(t *testing.T) {
	const size = 32 << 20
	file, err := os.CreateTemp(t.TempDir(), "release-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	err = file.Truncate(size + 1)
	if err != nil {
		t.Fatal(err)
	}
	err = copyRelease(io.Discard, io.NewSectionReader(file, 0, size), maxReleaseBytes)
	if err != nil {
		t.Fatalf("32 MiB release rejected: %v", err)
	}
	err = copyRelease(io.Discard, io.NewSectionReader(file, 0, size+1), maxReleaseBytes)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size error at 32 MiB plus one byte, got %v", err)
	}
}

func TestUpdateExtractSizeBoundary(t *testing.T) {
	dir := t.TempDir()
	const limit = 4096
	for _, size := range []int{limit, limit + 1, 128 * limit} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			data := bytes.Repeat([]byte{'x'}, size)
			err := os.WriteFile(filepath.Join(dir, "omp-telegram"), data, 0600)
			if err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(dir, "release.txz")
			tar := exec.CommandContext(t.Context(), releaseTarPath(), "-cJf", archive, "omp-telegram")
			tar.Dir = dir
			tar.Env = []string{"PATH=/usr/bin:/bin"}
			err = tar.Run()
			if err != nil {
				t.Fatal(err)
			}
			out, err := os.CreateTemp(dir, "candidate-*")
			if err != nil {
				t.Fatal(err)
			}
			extractErr := extractRelease(t.Context(), archive, out, limit)
			err = out.Close()
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(out.Name())
			if err != nil || !bytes.Equal(got, data[:limit]) {
				t.Fatalf("expected exactly %d bytes on disk, got %d: %v", limit, len(got), err)
			}
			if size == limit {
				if extractErr != nil {
					t.Fatal(extractErr)
				}
			} else if extractErr == nil || !strings.Contains(extractErr.Error(), "exceeds") {
				t.Fatalf("oversized binary was not rejected: %v", extractErr)
			}
		})
	}
}

func TestUpdateRelease(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("no release asset for this platform")
	}
	// Keep the CLI subprocess separate from the test runner, even on success.
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(testExe)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	original := filepath.Join(t.TempDir(), "original")
	copyFile, err := os.OpenFile(original, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(copyFile, source)
	closeErr := copyFile.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	for _, scenario := range []string{"latest", "pinned", "newer-installed", "equal", "corrupt", "duplicate", "missing", "bad-archive", "wrong-version"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "bridge")
			err := os.Link(original, exe)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(exe)
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "alias")
			err = os.Symlink(exe, link)
			if err != nil {
				t.Fatal(err)
			}
			write := func(name, content string) {
				t.Helper()
				err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600)
				if err != nil {
					t.Fatal(err)
				}
			}
			write("config.toml", "not valid TOML")
			tag := "v0.18.10"
			if scenario == "wrong-version" {
				tag = "v0.18.100"
			}
			script := "#!/bin/sh\n[ \"$1\" = --version ] && [ -z \"$OMP_TELEGRAM_CLI_TEST\" ] || exit 1\necho 'omp-telegram " + tag + " (abc123)'\n"
			if scenario == "bad-archive" {
				write("release.txz", "not an archive")
			} else if scenario != "newer-installed" && scenario != "equal" {
				write("omp-telegram", script)
				write("LICENSE", "not installed")
				tar := exec.CommandContext(t.Context(), releaseTarPath(), "-cJf", "release.txz", "omp-telegram", "LICENSE")
				tar.Dir = dir
				tar.Env = []string{"PATH=/usr/bin:/bin"}
				err = tar.Run()
				if err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"-test.run=^TestCLIProcess$", "--", "update"}
			if scenario == "pinned" {
				args = append(args, tag)
			}
			cmd := exec.CommandContext(t.Context(), link, args...)
			cmd.WaitDelay = time.Second
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "OMP_TELEGRAM_CLI_TEST=1", "OMP_TELEGRAM_CLI_UPDATE="+scenario, "GORACE=atexit_sleep_ms=0")
			if scenario == "latest" {
				// Neither the updater nor tar's xz child may use the caller's PATH.
				for _, tool := range []string{"tar", "xz"} {
					err = os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexit 77\n"), 0700)
					if err != nil {
						t.Fatal(err)
					}
				}
				cmd.Env = append(cmd.Env, "PATH="+dir)
			}
			out, runErr := cmd.CombinedOutput()
			installed, err := os.Stat(link)
			if err != nil {
				t.Fatal(err)
			}
			backups, _ := filepath.Glob(exe + ".bak-*")
			stages, _ := filepath.Glob(filepath.Join(dir, ".omp-update-*"))
			config, err := os.ReadFile(filepath.Join(dir, "config.toml"))
			if err != nil || string(config) != "not valid TOML" || len(stages) != 0 {
				t.Fatalf("configuration changed or staging leaked: %v %v", err, stages)
			}
			if scenario == "latest" || scenario == "pinned" {
				if runErr != nil || len(backups) != 1 || installed.Mode().Perm() != before.Mode().Perm() {
					t.Fatalf("upgrade failed or lost backup/permissions: %v %s", runErr, out)
				}
				old, err := os.Stat(backups[0])
				if err != nil || !os.SameFile(old, before) {
					t.Fatal("backup is not the original executable")
				}
				data, err := os.ReadFile(link)
				if err != nil || string(data) != script {
					t.Fatal("the symlink did not resolve to the new executable")
				}
				return
			}
			if !os.SameFile(before, installed) || len(backups) != 0 {
				t.Fatal("failed or unnecessary update changed the installation")
			}
			if scenario == "newer-installed" || scenario == "equal" {
				if runErr != nil || !strings.Contains(string(out), "No update needed") {
					t.Fatalf("unexpected update: %v %s", runErr, out)
				}
				return
			}
			want := map[string]string{
				"corrupt": "SHA-256 mismatch", "duplicate": "duplicate release checksum",
				"missing": "no release checksum", "bad-archive": "cannot extract release",
				"wrong-version": "failed version check",
			}
			if runErr == nil || !strings.Contains(string(out), want[scenario]) {
				t.Fatalf("expected %q: %v %s", want[scenario], runErr, out)
			}
		})
	}
}
