package omp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"omp-telegram/internal/pathprobe"
)

func TestDeleteMockChild(t *testing.T) {
	if os.Getenv("OMP_TEST_DELETE_CHILD") != "1" {
		return
	}
	file := os.Getenv("OMP_TEST_DELETE_FILE")
	artifacts := os.Getenv("OMP_TEST_DELETE_ARTIFACTS")
	mode := os.Getenv("OMP_TEST_DELETE_MODE")
	if mode == "policy" && (os.Getenv(botTokenName) != "" || os.Getenv("OMP_TEST_DELETE_SHOULD_HIDE") != "" || os.Getenv("OMP_TEST_DELETE_KEEP") != "permitted") {
		os.Exit(2)
	}
	emit := func(frame any) {
		data, _ := json.Marshal(frame)
		fmt.Println(string(data))
	}
	reply := func(command map[string]any, success bool, data any) {
		emit(map[string]any{"type": "response", "id": command["id"], "command": command["type"], "success": success, "data": data})
	}
	emit(map[string]any{"type": "ready", "protocolVersion": 1, "supportedProtocolVersions": []int{1, 2}, "maxFrameBytes": 1048576, "maxReassembledFrameBytes": 67108864})
	input := bufio.NewScanner(os.Stdin)
	awaitEOF := func() {
		if !input.Scan() {
			_ = os.WriteFile(file, []byte("resurrected"), 0600)
			os.Exit(0)
		}
	}
	replaceWithHardLink := func() {
		moved, err := replaceDeletionParent(file)
		if err != nil || os.Link(moved, file) != nil {
			os.Exit(3)
		}
	}
	if mode == "success_parent_changed_on_start" {
		replaceWithHardLink()
	}
	for input.Scan() {
		var command map[string]any
		if json.Unmarshal(input.Bytes(), &command) != nil {
			os.Exit(2)
		}
		switch command["type"] {
		case "set_ask_dialog":
			reply(command, true, map[string]any{"enabled": true})
		case "negotiate_protocol":
			reply(command, true, map[string]any{"accepted": true})
		case "get_state":
			id := "native-id"
			if mode == "state_mismatch" || mode == "identity_mismatch" {
				id = "other-id"
			}
			reply(command, true, map[string]any{"sessionId": id, "sessionFile": file})
		case "prompt":
			switch command["message"] {
			case "/session info":
				if reached := os.Getenv("OMP_TEST_DELETE_INFO_REACHED"); reached != "" {
					if err := os.WriteFile(reached, []byte("reached"), 0600); err != nil {
						os.Exit(3)
					}
				}
				if mode != "missing_info" {
					id := "native-id"
					if mode == "info_mismatch" || mode == "identity_mismatch" {
						id = "other-id"
					}
					cwd := filepath.Dir(file)
					if original := os.Getenv("OMP_TEST_DELETE_CWD"); original != "" {
						cwd = original
					}
					if mode == "cwd_mismatch" {
						cwd = os.TempDir()
					}
					emit(map[string]any{"type": "command_output", "text": "Session: " + id + "\nTitle: fixture\nCWD: " + cwd})
				}
				reply(command, true, map[string]any{"agentInvoked": false})
			case "/session delete":
				if reached := os.Getenv("OMP_TEST_DELETE_REACHED"); reached != "" {
					_ = os.WriteFile(reached, []byte("reached"), 0600)
				}
				if mode == "success_retarget" {
					replaceWithHardLink()
				}
				deleted := mode == "success" || strings.HasPrefix(mode, "success_") || strings.HasPrefix(mode, "deleted_") || mode == "policy"
				if deleted {
					if err := os.Remove(file); err != nil {
						os.Exit(3)
					}
					if mode == "success_path_reoccupied" {
						if _, err := replaceDeletionParent(file); err != nil || os.WriteFile(file, []byte("replacement"), 0600) != nil {
							os.Exit(3)
						}
					}
					if artifacts != "" {
						if err := os.RemoveAll(artifacts); err != nil {
							os.Exit(3)
						}
					}
					if mutated := os.Getenv("OMP_TEST_DELETE_MUTATED"); mutated != "" {
						_ = os.WriteFile(mutated, []byte("mutated"), 0600)
					}
					cwd := os.Getenv("OMP_TEST_DELETE_CWD")
					if mode == "success_nonempty" {
						if err := os.WriteFile(filepath.Join(cwd, "keep"), []byte("user data"), 0600); err != nil {
							os.Exit(3)
						}
					}
					if mode == "success_replaced" {
						if os.Rename(cwd, cwd+"-moved") != nil || os.Mkdir(cwd, 0700) != nil {
							os.Exit(3)
						}
					}
				}
				if mode == "timeout" || mode == "cancel" {
					for {
						time.Sleep(time.Second)
					}
				}
				if mode == "deleted_timeout" || mode == "deleted_cancel" || mode == "deleted_output_lost" {
					if mode == "deleted_output_lost" {
						_ = os.Stdout.Close()
					}
					awaitEOF()
					continue
				}
				if mode == "deleted_protocol" {
					fmt.Println("{invalid-frame")
					awaitEOF()
					continue
				}
				if mode == "reject" {
					reply(command, false, map[string]any{"error": "SECRET_DELETE_DIAGNOSTIC"})
					continue
				}
				if mode == "native_failure" {
					emit(map[string]any{"type": "command_output", "text": "Failed to delete session: SECRET_DELETE_DIAGNOSTIC " + file})
					reply(command, true, map[string]any{"agentInvoked": false})
					break
				}
				if mode == "unrelated_events" {
					for range 128 {
						emit(map[string]any{"type": "agent_start"})
					}
					reply(command, true, map[string]any{"agentInvoked": false})
					continue
				}
				if mode != "missing_output" && mode != "deleted_missing_output" {
					text := "Session deleted: " + file + ". Use ACP to resume another session."
					if mode == "wrong_output" || mode == "deleted_wrong_output" {
						text = "Session deleted: " + file + "-different. Use ACP to resume another session."
					}
					emit(map[string]any{"type": "agent_start"})
					emit(map[string]any{"type": "command_output", "text": text})
				}
				if mode == "deleted_bad_ack" {
					reply(command, true, map[string]any{"agentInvoked": true})
				} else {
					reply(command, true, map[string]any{"agentInvoked": mode == "agent_invoked"})
				}
				if deleted {
					// Native OMP recreates history on EOF after deletion; SIGKILL must precede stdin closure.
					awaitEOF()
				}
			default:
				os.Exit(2)
			}
		default:
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func replaceDeletionParent(file string) (string, error) {
	parent := filepath.Dir(file)
	moved := parent + "-moved"
	if err := os.Rename(parent, moved); err != nil {
		return "", err
	}
	if err := os.Mkdir(parent, 0700); err != nil {
		return "", err
	}
	return filepath.Join(moved, filepath.Base(file)), nil
}

func deletionFixture(t *testing.T, mode string) (Config, string, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(file, []byte("native history"), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := filepath.Join(t.TempDir(), "argv")
	script := filepath.Join(t.TempDir(), "mock-omp")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	contents := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + quote(argv) + "\nexec " + quote(executable) + " -test.run='^TestDeleteMockChild$'\n"
	if err := os.WriteFile(script, []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TEST_DELETE_CHILD", "1")
	t.Setenv("OMP_TEST_DELETE_FILE", file)
	t.Setenv("OMP_TEST_DELETE_MODE", mode)
	return Config{Binary: script, CWD: filepath.Dir(file)}, file, argv
}

func TestDeleteSessionNativeCommandAndHardStop(t *testing.T) {
	cfg, file, argv := deletionFixture(t, "success")
	cfg.Args = []string{"--model", "fixture-model"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deletedFile, _, unverified, err := DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger())
	if err != nil || unverified != 0 {
		t.Fatalf("native deletion: unverified = %d, err = %v", unverified, err)
	}
	if deletedFile != file {
		t.Fatalf("confirmed path = %q, want %q", deletedFile, file)
	}
	args, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--mode", "rpc-ui", "--cwd", cfg.CWD, "--resume", "native-id", "--model", "fixture-model"}
	if strings.TrimSpace(string(args)) != strings.Join(want, "\n") {
		t.Fatalf("unexpected RPC argv: %q", args)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted file was recreated or remained")
	}
}

func TestDeleteSessionClassifiesDirectoryAliasCandidates(t *testing.T) {
	cfg, canonical, _ := deletionFixture(t, "success")
	root := t.TempDir()
	aliasedDir := filepath.Join(root, "native")
	if err := os.Symlink(filepath.Dir(canonical), aliasedDir); err != nil {
		t.Fatal(err)
	}
	base := filepath.Base(canonical)
	native := filepath.Join(aliasedDir, base)
	t.Setenv("OMP_TEST_DELETE_FILE", native)
	otherAlias := filepath.Join(root, "other-alias")
	if err := os.Symlink(filepath.Dir(canonical), otherAlias); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(otherAlias, base)
	notAlias := func(name string, create func(string) error) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, base)
		if err := create(path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	hardLink := notAlias("hard-link", func(path string) error { return os.Link(canonical, path) })
	// On a case-sensitive volume this is a distinct hard link. On a
	// case-insensitive volume it may already name the original entry.
	caseVariant := filepath.Join(filepath.Dir(canonical), strings.ToUpper(base))
	linkErr := os.Link(canonical, caseVariant)
	if linkErr != nil && !errors.Is(linkErr, os.ErrExist) {
		t.Fatal(linkErr)
	}
	fileSymlink := filepath.Join(filepath.Dir(canonical), "leaf-symlink.jsonl")
	if err := os.Symlink(canonical, fileSymlink); err != nil {
		t.Fatal(err)
	}
	copyFile := notAlias("copy", func(path string) error { return os.WriteFile(path, []byte("native history"), 0600) })
	loopDir := filepath.Join(root, "loop")
	if err := os.Symlink(loopDir, loopDir); err != nil {
		t.Fatal(err)
	}
	missingParent := filepath.Join(root, "missing-dir", base)
	missingLeaf := filepath.Join(filepath.Dir(canonical), "missing-file.jsonl")
	failedLookup := filepath.Join(loopDir, base)
	var entry deletionEntry
	if err := entry.open(native); err != nil {
		t.Fatal(err)
	}
	defer entry.close()
	for _, tc := range []struct {
		path string
		want deletionMatch
	}{
		{canonical, deletionSameEntry},
		{alias, deletionSameEntry},
		{hardLink, deletionNonmatch},
		{fileSymlink, deletionNonmatch},
		{copyFile, deletionNonmatch},
		{caseVariant, deletionUnverified},
		{missingParent, deletionUnverified},
		{missingLeaf, deletionUnverified},
		{failedLookup, deletionUnverified},
	} {
		if got := entry.matches(tc.path); got != tc.want {
			t.Errorf("alias candidate %q = %v, want %v", tc.path, got, tc.want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	deleted, aliases, unverified, err := DeleteSession(ctx, cfg, "native-id", func(verified string) ([]string, error) {
		if verified != native {
			t.Errorf("verified native path = %q, want %q", verified, native)
		}
		if _, err := os.Lstat(canonical); err != nil {
			t.Errorf("entry not available during alias lookup: %v", err)
		}
		return []string{native, canonical, alias, hardLink, caseVariant, fileSymlink, copyFile, missingParent, missingLeaf, failedLookup}, nil
	}, testRPCLogger())
	if err != nil || deleted != native || !slices.Equal(aliases, []string{canonical, alias}) || unverified != 4 {
		t.Fatalf("delete = %q, aliases = %q, unverified = %d, err = %v", deleted, aliases, unverified, err)
	}
	for _, path := range []string{native, canonical, alias} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("directory alias %q still present after deletion: %v", path, err)
		}
	}
	separateEntries := []string{hardLink, fileSymlink, copyFile}
	if linkErr == nil {
		separateEntries = append(separateEntries, caseVariant)
	} else if _, err := os.Lstat(caseVariant); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("alternate spelling of the deleted entry still resolved: %v", err)
	}
	for _, path := range separateEntries {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("separate directory entry %q did not survive: %v", path, err)
		}
	}
}

func TestDeleteSessionBlockedInitialPinReleasesDescriptors(t *testing.T) {
	for _, mode := range []string{"bound", "unbound"} {
		t.Run(mode, func(t *testing.T) {
			cfg, file, argv := deletionFixture(t, "success")
			markers := t.TempDir()
			infoReached := filepath.Join(markers, "info-reached")
			deleteReached := filepath.Join(markers, "delete-reached")
			t.Setenv("OMP_TEST_DELETE_INFO_REACHED", infoReached)
			t.Setenv("OMP_TEST_DELETE_REACHED", deleteReached)
			expectedFile := ""
			if mode == "bound" {
				expectedFile = file
				cfg.CWD = filepath.Join(t.TempDir(), "missing-workspace")
			}

			testCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancel(testCtx)
			defer cancel()
			hold := make(chan struct{})
			defer close(hold)
			// Reserve all but one slot so another probe can both test the cap
			// and wait for the cancelled pin worker to finish its cleanup.
			for range pathprobe.Capacity - 1 {
				if _, err := pathprobe.Start(testCtx, func() struct{} {
					<-hold
					return struct{}{}
				}); err != nil {
					t.Fatal(err)
				}
			}
			pinned := make(chan deletionEntry, 1)
			release := make(chan struct{})
			releasePin := sync.OnceFunc(func() { close(release) })
			defer releasePin()
			checks := nativeDeletionChecks
			checks.open = func(entry *deletionEntry, path string) error {
				if err := entry.open(path); err != nil {
					return err
				}
				pinned <- *entry
				<-release
				return nil
			}
			result := make(chan error, 1)
			go func() {
				deleted, aliases, unverified, err := deleteSession(ctx, cfg, "native-id", expectedFile, nil, checks, testRPCLogger())
				if deleted != "" || len(aliases) != 0 || unverified != 0 {
					err = fmt.Errorf("cancelled deletion returned path %q, aliases %v, and unverified count %d", deleted, aliases, unverified)
				}
				result <- err
			}()
			var entry deletionEntry
			select {
			case entry = <-pinned:
			case err := <-result:
				t.Fatalf("deletion finished before pinning: %v", err)
			case <-testCtx.Done():
				t.Fatal("initial pin did not start")
			}
			if mode == "bound" {
				for _, path := range []string{argv, cfg.CWD} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("bound request started OMP or created the workspace before pinning: %s: %v", path, err)
					}
				}
			} else if _, err := os.Lstat(infoReached); err != nil {
				t.Fatalf("unbound pin started before SessionInfo: %v", err)
			}
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled deletion returned %v", err)
				}
			case <-testCtx.Done():
				t.Fatal("cancelled deletion waited for its blocked initial pin")
			}

			queued, stopQueued := context.WithTimeout(testCtx, 50*time.Millisecond)
			defer stopQueued()
			if _, err := pathprobe.Start(queued, func() struct{} { return struct{}{} }); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cancelled initial pin did not hold its shared probe slot: %v", err)
			}
			for _, fd := range []int{entry.parentFD, entry.leafFD} {
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); err != nil {
					t.Fatalf("descriptor %d closed before its pin completed: %v", fd, err)
				}
			}
			releasePin()
			if _, err := pathprobe.Run(testCtx, func() struct{} { return struct{}{} }); err != nil {
				t.Fatalf("late pin did not return its slot: %v", err)
			}
			for _, fd := range []int{entry.parentFD, entry.leafFD} {
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); !errors.Is(err, unix.EBADF) {
					t.Fatalf("late pin did not close descriptor %d: %v", fd, err)
				}
			}
			if _, err := os.Lstat(deleteReached); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cancelling the blocked pin reached native deletion: %v", err)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "native history" {
				t.Fatalf("cancelled deletion changed native history: %q, %v", data, err)
			}
		})
	}
}

func TestDeleteSessionBlockedAliasDoesNotPreventNativeDelete(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "success")
	root := t.TempDir()
	aliasDir := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Dir(file), aliasDir); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(aliasDir, filepath.Base(file))
	missing := filepath.Join(aliasDir, "missing.jsonl")
	blocked := filepath.Join(root, "blocked.jsonl")
	skippedDir := filepath.Join(root, "skipped-alias")
	if err := os.Symlink(filepath.Dir(file), skippedDir); err != nil {
		t.Fatal(err)
	}
	skipped := filepath.Join(skippedDir, filepath.Base(file))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		close(release)
		select {
		case <-started:
			<-finished
		default:
		}
	}()
	checks := nativeDeletionChecks
	checks.matches = func(identity deletionIdentity, path string) deletionMatch {
		if path == blocked {
			close(started)
			<-release
			close(finished)
			return deletionSameEntry // This proof arrived too late to use.
		}
		return identity.matches(path)
	}
	deleted, aliases, unverified, err := deleteSession(ctx, cfg, "native-id", "", func(string) ([]string, error) {
		return []string{alias, missing, blocked, file, "relative", skipped}, nil
	}, checks, testRPCLogger())
	if err != nil || deleted != file || !slices.Equal(aliases, []string{alias}) || unverified != 3 {
		t.Fatalf("delete = %q, aliases = %q, unverified = %d, err = %v", deleted, aliases, unverified, err)
	}
	select {
	case <-started:
	default:
		t.Fatal("blocked alias probe did not start")
	}
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native session file remains: %v", err)
	}
}

func TestDeleteSessionBlockedIdentityProbeCannotAuthorizeNativeDelete(t *testing.T) {
	for _, target := range []string{"alias", "primary"} {
		t.Run(target, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, "success")
			reached := filepath.Join(t.TempDir(), "reached")
			t.Setenv("OMP_TEST_DELETE_REACHED", reached)
			aliasDir := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(filepath.Dir(file), aliasDir); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(aliasDir, filepath.Base(file))
			blocked := alias
			if target == "primary" {
				blocked = file
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseProbe := sync.OnceFunc(func() { close(release) })
			defer releaseProbe()
			type deletionResult struct {
				file       string
				aliases    []string
				unverified int
				err        error
			}
			result := make(chan deletionResult, 1)
			checks := nativeDeletionChecks
			checks.matches = func(identity deletionIdentity, path string) deletionMatch {
				if path == blocked {
					cancel()
					close(started)
					<-release
					defer close(finished)
				}
				return identity.matches(path)
			}
			go func() {
				file, aliases, unverified, err := deleteSession(ctx, cfg, "native-id", "", func(string) ([]string, error) {
					return []string{alias}, nil
				}, checks, testRPCLogger())
				result <- deletionResult{file, aliases, unverified, err}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("identity probe did not start")
			}
			select {
			case res := <-result:
				if res.file != "" || len(res.aliases) != 0 || res.unverified != 0 || !errors.Is(res.err, context.Canceled) {
					t.Fatalf("cancelled deletion returned %+v", res)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("delete waited for a blocked identity probe despite cancellation")
			}
			releaseProbe()
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("released probe did not finish")
			}
			if _, err := os.Lstat(reached); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("native command reached after cancelling a blocked identity probe: %v", err)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != "native history" {
				t.Fatalf("native session changed: %q, %v", got, err)
			}
		})
	}
}

func TestDeleteSessionConfirmedSuccessSurvivesCallerCancellation(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "success")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	checks := nativeDeletionChecks
	checks.absent = func(entry deletionEntry, path string) bool {
		cancel() // This probe only runs once the confirmed native child has stopped.
		return entry.absent(path)
	}
	deleted, _, _, err := deleteSession(ctx, cfg, "native-id", "", nil, checks, testRPCLogger())
	if err != nil || deleted != file || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("confirmed deletion: path = %q, err = %v, caller = %v", deleted, err, ctx.Err())
	}
}

func TestDeletionPathProbeCapacitySurvivesCancelledWaiters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan struct{}, pathprobe.Capacity)
	release := make(chan struct{})
	releaseAll := sync.OnceFunc(func() { close(release) })
	defer releaseAll()
	results := make([]<-chan bool, 0, pathprobe.Capacity)
	for range pathprobe.Capacity {
		result, err := pathprobe.Start(ctx, func() bool {
			started <- struct{}{}
			<-release
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, result)
	}
	for range pathprobe.Capacity {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("probe capacity did not start concurrently")
		}
	}
	cancel()
	for _, result := range results {
		if got, err := pathprobe.Await(ctx, result); got || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled wait = %t, %v", got, err)
		}
	}
	queued, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer stop()
	overflow := make(chan struct{}, 1)
	if got, err := pathprobe.Run(queued, func() bool { overflow <- struct{}{}; return true }); got || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("saturated probe = %t, %v", got, err)
	}
	releaseAll()
	fresh, stopFresh := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopFresh()
	for _, result := range results {
		if got, err := pathprobe.Await(fresh, result); !got || err != nil {
			t.Fatalf("released worker did not finish = %t, %v", got, err)
		}
	}
	// Even an already-published result cannot win against a cancelled context.
	ready := make(chan bool, 1)
	ready <- true
	if got, err := pathprobe.Await(ctx, ready); got || !errors.Is(err, context.Canceled) {
		t.Fatalf("late result was accepted: %t, %v", got, err)
	}
	if got, err := pathprobe.Run(fresh, func() bool { return true }); !got || err != nil {
		t.Fatalf("capacity did not recover: %t, %v", got, err)
	}
	select {
	case <-overflow:
		t.Fatal("a timed-out request ran a syscall without capacity")
	default:
	}
}

func TestDeletionEntryKeepsPinsDuringLateAbsenceProbe(t *testing.T) {
	file := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	entry := deletionEntry{parentFD: -1}
	if err := entry.open(file); err != nil {
		t.Fatal(err)
	}
	defer entry.close()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	releaseProbe := sync.OnceFunc(func() { close(release) })
	defer releaseProbe()
	verified, result := make(chan bool, 1), make(chan error, 1)
	go func(entry deletionEntry) {
		_, err := entry.probeAbsence(ctx, file, func(pinned deletionEntry, path string) bool {
			close(started)
			<-release
			var parent, leaf unix.Stat_t
			stillPinned := unix.Fstat(pinned.parentFD, &parent) == nil && unix.Fstat(pinned.leafFD, &leaf) == nil &&
				parent.Dev == pinned.parent.Dev && parent.Ino == pinned.parent.Ino && leaf.Dev == pinned.file.Dev && leaf.Ino == pinned.file.Ino && pinned.absent(path)
			verified <- stillPinned
			return stillPinned
		})
		entry.close() // Simulate the caller's deferred cleanup before the probe returns.
		result <- err
	}(entry)
	entry.parentFD = -1 // The caller goroutine owns the entry copy now.
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("absence probe did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("absence wait returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked absence probe held its caller")
	}
	releaseProbe()
	select {
	case ok := <-verified:
		if !ok {
			t.Fatal("late absence probe lost ownership of its pinned inode descriptors")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("released absence probe did not finish")
	}
}

func TestDeletionEntryPinsUnlinkedLeaf(t *testing.T) {
	file := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(file, []byte("native history"), 0600); err != nil {
		t.Fatal(err)
	}
	var original unix.Stat_t
	if err := unix.Lstat(file, &original); err != nil {
		t.Fatal(err)
	}
	var entry deletionEntry
	if err := entry.open(file); err != nil {
		t.Fatal(err)
	}
	defer entry.close()
	var originalPath unix.Stat_t
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lstat(file, &originalPath); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("original path still exists after unlink: %v", err)
	}
	var pinned unix.Stat_t
	if err := unix.Fstat(entry.leafFD, &pinned); err != nil {
		t.Fatalf("cannot stat pinned leaf after unlink: %v", err)
	}
	if pinned.Dev != original.Dev || pinned.Ino != original.Ino {
		t.Fatalf("pinned leaf after unlink: dev=%d ino=%d; want dev=%d ino=%d", pinned.Dev, pinned.Ino, original.Dev, original.Ino)
	}
	if err := os.WriteFile(file, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := entry.matches(file); got != deletionNonmatch {
		t.Fatalf("replacement classification = %v, want nonmatch", got)
	}
}

func TestDeletionEntryMatchesRenamedDirectory(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "sessions")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "session.jsonl")
	if err := os.WriteFile(file, []byte("native history"), 0600); err != nil {
		t.Fatal(err)
	}
	var entry deletionEntry
	if err := entry.open(file); err != nil {
		t.Fatal(err)
	}
	defer entry.close()
	moved, err := replaceDeletionParent(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(moved, file); err != nil {
		t.Fatal(err)
	}
	// The moved path still has the pinned parent and basename despite its new
	// spelling. The old spelling now reaches the same file through another entry.
	if got := entry.matches(moved); got != deletionSameEntry {
		t.Fatalf("moved entry classification = %v, want same entry", got)
	}
	if got := entry.matches(file); got != deletionNonmatch {
		t.Fatalf("old path classification = %v, want nonmatch for hard link", got)
	}
}

func TestDeleteSessionRechecksNativeEntryAfterAliasLookup(t *testing.T) {
	tests := []struct {
		name, want string
		change     func(string) error
	}{
		{"unlinked and replaced", "new entry", func(file string) error {
			if err := os.Remove(file); err != nil {
				return err
			}
			return os.WriteFile(file, []byte("new entry"), 0600)
		}},
		{"leaf symlink to original inode", "native history", func(file string) error {
			if err := os.Rename(file, file+"-old"); err != nil {
				return err
			}
			return os.Symlink(file+"-old", file)
		}},
		{"same inode in different parent", "native history", func(file string) error {
			moved, err := replaceDeletionParent(file)
			if err != nil {
				return err
			}
			return os.Link(moved, file)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, "success")
			reached := filepath.Join(t.TempDir(), "reached")
			t.Setenv("OMP_TEST_DELETE_REACHED", reached)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			deleted, aliases, _, err := DeleteSession(ctx, cfg, "native-id", func(verified string) ([]string, error) {
				return nil, tt.change(verified)
			}, testRPCLogger())
			if deleted != "" || len(aliases) != 0 || ClassifyError(err) != "file_unavailable" || errors.Is(err, ErrSessionFileGone) || errors.Is(err, ErrNativeDeletionReported) {
				t.Fatalf("changed entry: delete = %q, aliases = %q, err = %v", deleted, aliases, err)
			}
			if _, err := os.Stat(reached); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("native delete reached after verified entry changed: %v", err)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != tt.want {
				t.Fatalf("replacement = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestDeleteSessionChecksPinnedEntryAndNativePathAfterHardStop(t *testing.T) {
	for _, mode := range []string{"success_retarget", "success_path_reoccupied"} {
		t.Run(mode, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, mode)
			mutated := filepath.Join(t.TempDir(), "mutated")
			t.Setenv("OMP_TEST_DELETE_MUTATED", mutated)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			deleted, aliases, _, err := DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger())
			if deleted != "" || len(aliases) != 0 || ClassifyError(err) != "native_unconfirmed" || errors.Is(err, ErrSessionFileGone) || !errors.Is(err, ErrNativeDeletionReported) {
				t.Fatalf("changed path after native request: delete = %q, aliases = %q, err = %v", deleted, aliases, err)
			}
			if _, err := os.Stat(mutated); err != nil {
				t.Fatalf("native delete did not finish its filesystem changes: %v", err)
			}
			moved := filepath.Join(filepath.Dir(file)+"-moved", filepath.Base(file))
			present, want, absent := moved, "native history", file
			if mode == "success_path_reoccupied" {
				present, want, absent = file, "replacement", moved
			}
			if got, err := os.ReadFile(present); err != nil || string(got) != want {
				t.Fatalf("entry that should survive = %q, %v; want %q", got, err, want)
			}
			if _, err := os.Lstat(absent); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("entry expected absent: %v", err)
			}
		})
	}
}

func TestDeleteSessionReportsNativeClaimWhenTerminationFails(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "success")
	aliasDir := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(file), aliasDir); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(aliasDir, filepath.Base(file))
	missing := filepath.Join(filepath.Dir(file), "not-there.jsonl")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	checks := nativeDeletionChecks
	checks.terminate = func(client *Client) error {
		_ = client.TerminateNow()
		return errors.New("SECRET_DELETE_DIAGNOSTIC " + file)
	}
	deleted, aliases, unverified, err := deleteSession(ctx, cfg, "native-id", "", func(string) ([]string, error) {
		return []string{alias, missing}, nil
	}, checks, testRPCLogger())
	if deleted != "" || len(aliases) != 0 || unverified != 0 || ClassifyError(err) != "cleanup_failed" || !errors.Is(err, ErrNativeDeletionReported) || errors.Is(err, ErrSessionFileGone) {
		t.Fatalf("failed termination: delete = %q, aliases = %q, unverified = %d, err = %v", deleted, aliases, unverified, err)
	}
	if strings.Contains(err.Error(), file) || strings.Contains(err.Error(), "SECRET_DELETE_DIAGNOSTIC") {
		t.Fatalf("termination failure leaked diagnostics: %v", err)
	}
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture did not unlink the file reported deleted: %v", err)
	}
}

func TestDeleteSessionPreservesChildEnvironmentPolicy(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "policy")
	t.Setenv(botTokenName, "private-token")
	t.Setenv("OMP_TEST_DELETE_SHOULD_HIDE", "private")
	t.Setenv("OMP_TEST_DELETE_KEEP", "permitted")
	policy, err := NewEnvironment("denylist", nil, []string{"OMP_TEST_DELETE_SHOULD_HIDE", botTokenName})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Environment = policy
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, _, err = DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger()); err != nil {
		t.Fatalf("native deletion did not apply child environment policy: %v", err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("native deletion with restricted environment left the file")
	}
}

func TestDeleteSessionRejectsUncertainDeletion(t *testing.T) {
	for _, mode := range []string{"state_mismatch", "identity_mismatch", "info_mismatch", "cwd_mismatch", "missing_info", "agent_invoked", "missing_output", "wrong_output", "no_unlink", "reject", "unrelated_events"} {
		t.Run(mode, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, mode)
			reached := filepath.Join(t.TempDir(), "reached")
			t.Setenv("OMP_TEST_DELETE_REACHED", reached)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			deletedFile, _, _, err := DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger())
			mustReachDelete := mode != "state_mismatch" && mode != "identity_mismatch" && mode != "info_mismatch" && mode != "cwd_mismatch" && mode != "missing_info"
			_, reachErr := os.Stat(reached)
			if mustReachDelete && reachErr != nil || !mustReachDelete && !errors.Is(reachErr, os.ErrNotExist) {
				t.Fatalf("native deletion stage mismatch: %v", reachErr)
			}
			if deletedFile != "" || err == nil || strings.Contains(err.Error(), file) || strings.Contains(err.Error(), "SECRET_DELETE_DIAGNOSTIC") {
				t.Fatalf("unverified deletion accepted or sensitive error: path=%q, err=%v", deletedFile, err)
			}
			wantReason := "native_unconfirmed"
			switch mode {
			case "state_mismatch", "info_mismatch", "missing_info":
				wantReason = "identity_unconfirmed"
			case "identity_mismatch", "cwd_mismatch":
				wantReason = "identity_mismatch"
			case "missing_output":
				wantReason = "timeout"
			}
			if got := ClassifyError(err); got != wantReason {
				t.Fatalf("deletion reason = %q, want %q", got, wantReason)
			}
			if errors.Is(err, ErrSessionFileGone) {
				t.Fatal("native file remained but deletion was reported as missing")
			}
			if errors.Is(err, ErrNativeDeletionReported) != (mode == "no_unlink") {
				t.Fatalf("unexpected native deletion report for %s: %v", mode, err)
			}
			if _, err := os.Stat(file); err != nil {
				t.Fatalf("bridge deleted a file without native proof: %v", err)
			}
		})
	}
}

func TestDeleteSessionRejectsInvalidRequest(t *testing.T) {
	cfg, file, argv := deletionFixture(t, "success")
	cfg.Resume = "other-id"
	if _, _, _, err := DeleteSession(context.Background(), cfg, "native-id", nil, testRPCLogger()); err == nil || ClassifyError(err) != "invalid_request" {
		t.Fatalf("invalid request outcome = %v, reason = %q", err, ClassifyError(err))
	}
	if _, err := os.Stat(argv); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid request started a native process")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal("invalid request altered session file")
	}
}

func TestDeleteSessionCancellationAndDeadline(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, mode)
			reached := filepath.Join(t.TempDir(), "reached")
			t.Setenv("OMP_TEST_DELETE_REACHED", reached)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if mode == "cancel" {
				go func() {
					for {
						if _, err := os.Stat(reached); err == nil {
							cancel()
							return
						}
						select {
						case <-ctx.Done():
							return
						case <-time.After(time.Millisecond):
						}
					}
				}()
			} else {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, time.Second)
				defer stop()
			}
			_, _, _, err := DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger())
			if _, statErr := os.Stat(reached); statErr != nil {
				t.Fatalf("native delete command was not reached: %v", statErr)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) || mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("interrupted deletion returned %v", err)
			}
			wantReason := "timeout"
			if mode == "cancel" {
				wantReason = "cancelled"
			}
			if got := ClassifyError(err); got != wantReason {
				t.Fatalf("interrupted deletion reason = %q, want %q", got, wantReason)
			}
			if errors.Is(err, ErrSessionFileGone) || errors.Is(err, ErrNativeDeletionReported) {
				t.Fatalf("interrupted deletion reported an unobserved outcome: %v", err)
			}
			if _, err := os.Stat(file); err != nil {
				t.Fatalf("interrupted deletion removed session: %v", err)
			}
		})
	}
}

func TestDeleteSessionNeverResurrectsAfterUncertainMutation(t *testing.T) {
	for _, mode := range []string{"deleted_timeout", "deleted_cancel", "deleted_output_lost", "deleted_protocol", "deleted_missing_output", "deleted_wrong_output", "deleted_bad_ack"} {
		t.Run(mode, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, mode)
			artifacts := filepath.Join(t.TempDir(), "artifacts")
			if err := os.Mkdir(artifacts, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(artifacts, "transcript"), []byte("private"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OMP_TEST_DELETE_ARTIFACTS", artifacts)
			mutated := filepath.Join(t.TempDir(), "mutated")
			t.Setenv("OMP_TEST_DELETE_MUTATED", mutated)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if mode == "deleted_cancel" {
				go func() {
					for {
						if _, err := os.Stat(mutated); err == nil {
							cancel()
							return
						}
						select {
						case <-ctx.Done():
							return
						case <-time.After(time.Millisecond):
						}
					}
				}()
			} else if mode == "deleted_timeout" || mode == "deleted_missing_output" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, time.Second)
				defer stop()
			}
			_, _, _, err := DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger())
			if _, statErr := os.Stat(mutated); statErr != nil {
				t.Fatalf("child did not perform the deletion: %v", statErr)
			}
			if err == nil || strings.Contains(err.Error(), file) || strings.Contains(err.Error(), "SECRET_DELETE_DIAGNOSTIC") {
				t.Fatalf("uncertain native deletion returned %v", err)
			}
			if !errors.Is(err, ErrSessionFileGone) {
				t.Fatalf("missing native file was not reported after uncertain deletion: %v", err)
			}
			if errors.Is(err, ErrNativeDeletionReported) {
				t.Fatalf("native deletion report accepted without matching output and local ACK: %v", err)
			}
			if mode == "deleted_cancel" && !errors.Is(err, context.Canceled) || mode == "deleted_timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("interrupted deletion returned %v", err)
			}
			if _, statErr := os.Stat(file); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("deleted JSONL was resurrected: %v", statErr)
			}
			if _, statErr := os.Stat(artifacts); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("deleted artifacts remain: %v", statErr)
			}
		})
	}
}

func TestDeleteSessionNativeFailureOutput(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "native_failure")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	_, _, _, err := DeleteSession(ctx, cfg, "native-id", nil, testRPCLogger())
	if err == nil || strings.Contains(err.Error(), file) || strings.Contains(err.Error(), "SECRET_DELETE_DIAGNOSTIC") {
		t.Fatalf("native failure leaked diagnostics or succeeded: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("native failure output was not handled promptly: %v", elapsed)
	}
	contents, statErr := os.ReadFile(file)
	if statErr != nil || string(contents) != "native history" {
		t.Fatalf("failed native command changed session file: %v", statErr)
	}
}

func TestDeleteBoundSessionWorkspaceLifetime(t *testing.T) {
	for _, mode := range []string{"success", "native_failure", "file_mismatch", "preexisting", "success_nonempty", "success_replaced"} {
		t.Run(mode, func(t *testing.T) {
			nativeMode := mode
			if mode == "file_mismatch" || mode == "preexisting" {
				nativeMode = "success"
			}
			cfg, file, _ := deletionFixture(t, nativeMode)
			ancestor := t.TempDir()
			created := filepath.Join(ancestor, "missing")
			cfg.CWD = filepath.Join(created, "workspace")
			keep := filepath.Join(ancestor, "keep")
			if err := os.WriteFile(keep, []byte("existing data"), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "preexisting" {
				if err := os.MkdirAll(cfg.CWD, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cfg.CWD, "keep"), []byte("user data"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("OMP_TEST_DELETE_CWD", cfg.CWD)
			reached := filepath.Join(ancestor, "reached")
			t.Setenv("OMP_TEST_DELETE_REACHED", reached)
			expected := file
			if mode == "file_mismatch" {
				expected = filepath.Join(ancestor, "other.jsonl")
				if err := os.WriteFile(expected, []byte("other history"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := DeleteBoundSession(ctx, cfg, "native-id", expected, testRPCLogger())
			partial := mode == "success_nonempty" || mode == "success_replaced"
			failed := partial || mode == "native_failure" || mode == "file_mismatch"
			if (err != nil) != failed || errors.Is(err, ErrSessionFileGone) != partial || errors.Is(err, ErrNativeDeletionReported) != partial {
				t.Fatalf("unexpected deletion outcome: %v", err)
			}
			if failed {
				wantReason := "native_failed"
				if partial {
					wantReason = "cleanup_failed"
				} else if mode == "file_mismatch" {
					wantReason = "identity_mismatch"
				}
				if got := ClassifyError(err); got != wantReason {
					t.Fatalf("bound deletion reason = %q, want %q", got, wantReason)
				}
			}
			if err != nil && (strings.Contains(err.Error(), file) || strings.Contains(err.Error(), cfg.CWD) || strings.Contains(err.Error(), "SECRET_DELETE_DIAGNOSTIC")) {
				t.Fatalf("sensitive deletion error: %v", err)
			}
			_, reachErr := os.Stat(reached)
			if mode == "file_mismatch" {
				if !errors.Is(reachErr, os.ErrNotExist) {
					t.Fatal("mismatched persisted file reached destructive command")
				}
				if data, err := os.ReadFile(expected); err != nil || string(data) != "other history" {
					t.Fatalf("mismatched persisted file changed: %v", err)
				}
			} else if reachErr != nil {
				t.Fatalf("native deletion did not run in recreated workspace: %v", reachErr)
			}
			if mode == "native_failure" || mode == "file_mismatch" {
				if data, err := os.ReadFile(file); err != nil || string(data) != "native history" {
					t.Fatalf("failed deletion changed native history: %v", err)
				}
			} else if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("native history remained or was resurrected: %v", err)
			}
			if mode == "preexisting" || mode == "success_nonempty" {
				if data, err := os.ReadFile(filepath.Join(cfg.CWD, "keep")); err != nil || string(data) != "user data" {
					t.Fatalf("workspace data was removed: %v", err)
				}
			} else if mode == "success_replaced" {
				for _, path := range []string{cfg.CWD, cfg.CWD + "-moved"} {
					if info, err := os.Lstat(path); err != nil || !info.IsDir() {
						t.Fatalf("replacement or moved directory was removed: %v", err)
					}
				}
			} else if _, err := os.Stat(created); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("owned empty workspace was not cleaned: %v", err)
			}
			if data, err := os.ReadFile(keep); err != nil || string(data) != "existing data" {
				t.Fatalf("preexisting ancestor data changed: %v", err)
			}
		})
	}
}

func TestDeleteBoundSessionPinsEntryBeforeNativeStartup(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "success_parent_changed_on_start")
	// Keep the workspace independent from the session directory being replaced.
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.CWD = workspace
	t.Setenv("OMP_TEST_DELETE_CWD", cfg.CWD)
	reached := filepath.Join(t.TempDir(), "reached")
	t.Setenv("OMP_TEST_DELETE_REACHED", reached)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = DeleteBoundSession(ctx, cfg, "native-id", file, testRPCLogger())
	if ClassifyError(err) != "file_unavailable" || errors.Is(err, ErrBoundSessionMissing) || errors.Is(err, ErrSessionFileGone) {
		t.Fatalf("bound deletion with changed parent returned %v", err)
	}
	if _, err := os.Stat(reached); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native delete reached after bound parent changed: %v", err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "native history" {
		t.Fatalf("hard link did not survive: %q, %v", got, err)
	}
}

func TestDeleteBoundSessionRechecksWorkspaceAfterFinalFileProbe(t *testing.T) {
	cfg, file, _ := deletionFixture(t, "success")
	// Replacing a preexisting workspace should abort before deletion; cleanup
	// cannot detect the mistake since there are no owned directories to remove.
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.CWD = filepath.Join(workspace, "original")
	if err := os.Mkdir(cfg.CWD, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TEST_DELETE_CWD", cfg.CWD)
	reached := filepath.Join(workspace, "reached")
	t.Setenv("OMP_TEST_DELETE_REACHED", reached)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	checks := nativeDeletionChecks
	substitution := make(chan error, 1)
	checks.matches = func(identity deletionIdentity, path string) deletionMatch {
		result := identity.matches(path)
		err := os.Rename(cfg.CWD, cfg.CWD+"-moved")
		if err == nil {
			err = os.Mkdir(cfg.CWD, 0700)
		}
		substitution <- err
		return result
	}
	_, _, _, err = deleteSession(ctx, cfg, "native-id", file, nil, checks, testRPCLogger())
	select {
	case swapErr := <-substitution:
		if swapErr != nil {
			t.Fatalf("substituting workspace: %v", swapErr)
		}
	default:
		t.Fatalf("final file probe did not substitute workspace: %v", err)
	}
	if ClassifyError(err) != "workspace_unavailable" || errors.Is(err, ErrSessionFileGone) || errors.Is(err, ErrNativeDeletionReported) {
		t.Fatalf("substituted workspace returned %v", err)
	}
	if _, err := os.Lstat(reached); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("native delete reached after workspace substitution: %v", err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "native history" {
		t.Fatalf("workspace substitution changed native history: %q, %v", data, err)
	}
}

func TestDeleteBoundSessionRejectsInvalidPathsBeforeStart(t *testing.T) {
	for _, mode := range []string{"relative_file", "unclean_file", "missing_file", "symlink_file", "dangling_symlink_file", "symlink_workspace", "nondirectory_workspace"} {
		t.Run(mode, func(t *testing.T) {
			cfg, file, argv := deletionFixture(t, "success")
			ancestor := t.TempDir()
			created := filepath.Join(ancestor, "missing")
			cfg.CWD = filepath.Join(created, "workspace")
			expected := file
			switch mode {
			case "relative_file":
				expected = "session.jsonl"
			case "unclean_file":
				expected = filepath.Dir(file) + "/./session.jsonl"
			case "missing_file":
				expected = filepath.Join(ancestor, "absent.jsonl")
			case "symlink_file", "dangling_symlink_file":
				expected = filepath.Join(ancestor, "linked.jsonl")
				target := file
				if mode == "dangling_symlink_file" {
					target += "-absent"
				}
				if err := os.Symlink(target, expected); err != nil {
					t.Fatal(err)
				}
			case "symlink_workspace":
				if err := os.Symlink(t.TempDir(), created); err != nil {
					t.Fatal(err)
				}
			case "nondirectory_workspace":
				if err := os.WriteFile(created, []byte("user data"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := DeleteBoundSession(context.Background(), cfg, "native-id", expected, testRPCLogger())
			if err == nil || strings.Contains(err.Error(), file) || strings.Contains(err.Error(), cfg.CWD) {
				t.Fatalf("invalid path accepted or exposed: %v", err)
			}
			if errors.Is(err, ErrBoundSessionMissing) != (mode == "missing_file") {
				t.Fatalf("incorrect missing-file classification for %s: %v", mode, err)
			}
			wantReason := "workspace_unavailable"
			switch mode {
			case "relative_file", "unclean_file":
				wantReason = "invalid_request"
			case "missing_file":
				wantReason = "file_missing"
			case "symlink_file", "dangling_symlink_file":
				wantReason = "file_unavailable"
			}
			if got := ClassifyError(err); got != wantReason {
				t.Fatalf("invalid path reason = %q, want %q", got, wantReason)
			}
			if _, err := os.Stat(argv); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid path started native child")
			}
			if _, err := os.Lstat(created); mode != "symlink_workspace" && mode != "nondirectory_workspace" && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid expected file created workspace")
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "native history" {
				t.Fatalf("invalid request changed native history: %v", err)
			}
		})
	}
}

func TestDeleteSessionStartupFailureRetainsHistory(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "session.jsonl")
	if err := os.WriteFile(file, []byte("native history"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Binary: filepath.Join(root, "missing-omp"), CWD: root}
	_, _, _, err := DeleteSession(context.Background(), cfg, "native-id", nil, testRPCLogger())
	if err == nil || ClassifyError(err) != "startup_failed" {
		t.Fatalf("startup outcome = %v, reason = %q", err, ClassifyError(err))
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "native history" {
		t.Fatalf("failed startup changed history: %q, %v", data, err)
	}
}

func TestDeleteBoundSessionCancellationPrecedesMissingFile(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg := Config{Binary: filepath.Join(root, "must-not-start"), CWD: filepath.Join(root, "missing-workspace")}
	err := DeleteBoundSession(ctx, cfg, "native-id", filepath.Join(root, "missing.jsonl"), testRPCLogger())
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrBoundSessionMissing) || ClassifyError(err) != "cancelled" {
		t.Fatalf("cancelled request was treated as missing-file cleanup: %v", err)
	}
	if _, err := os.Stat(cfg.CWD); !os.IsNotExist(err) {
		t.Fatalf("cancelled request recreated workspace: %v", err)
	}
}

func TestDeleteBoundSessionMissingPinChecksReportedPath(t *testing.T) {
	for _, mode := range []string{"replacement_file", "dangling_symlink", "absent", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "sessions")
			if err := os.Mkdir(parent, 0700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(parent, "session.jsonl")
			// Simulate the initial pin opening the parent just before it was
			// replaced, then performing its relative leaf lookup afterwards.
			oldParent, err := openDeletionParent(file)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(oldParent)
			if _, err := replaceDeletionParent(file); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "replacement_file":
				if err := os.WriteFile(file, []byte("replacement"), 0600); err != nil {
					t.Fatal(err)
				}
			case "dangling_symlink":
				if err := os.Symlink(filepath.Join(root, "absent"), file); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			lookup := make(chan error, 1)
			checks := nativeDeletionChecks
			checks.open = func(_ *deletionEntry, path string) error {
				fd, err := openDeletionLeaf(oldParent, filepath.Base(path))
				if err == nil {
					_ = unix.Close(fd)
				}
				lookup <- err
				if mode == "cancelled" {
					cancel()
				}
				return err
			}
			cfg := Config{Binary: filepath.Join(root, "must-not-start"), CWD: filepath.Join(root, "missing-workspace")}
			_, _, _, err = deleteSession(ctx, cfg, "native-id", file, nil, checks, testRPCLogger())
			select {
			case leafErr := <-lookup:
				if !errors.Is(leafErr, unix.ENOENT) {
					t.Fatalf("old parent lookup returned %v", leafErr)
				}
			default:
				t.Fatal("pin did not look up the leaf in the old parent")
			}
			want := "file_unavailable"
			switch mode {
			case "absent":
				want = "file_missing"
			case "cancelled":
				want = "cancelled"
			}
			if got := ClassifyError(err); got != want || errors.Is(err, ErrBoundSessionMissing) != (mode == "absent") {
				t.Fatalf("bound deletion returned %v (reason %s), want reason %s", err, got, want)
			}
			if _, err := os.Lstat(cfg.CWD); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed bound pin created the workspace: %v", err)
			}
		})
	}
}

func TestDeleteBoundSessionSearchOnlyAncestor(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires Linux directory search permissions without root bypass")
	}
	for _, existing := range []bool{true, false} {
		name := "missing-workspace"
		if existing {
			name = "existing-workspace"
		}
		t.Run(name, func(t *testing.T) {
			cfg, file, _ := deletionFixture(t, "success")
			// Pinning the native entry should not require reading its parent or its contents.
			sessionDir := filepath.Dir(file)
			t.Cleanup(func() { _ = os.Chmod(sessionDir, 0700) })
			if err := os.Chmod(sessionDir, 0300); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(file, 0000); err != nil {
				t.Fatal(err)
			}
			gate := filepath.Join(t.TempDir(), "search-only")
			base := filepath.Join(gate, "owned")
			if err := os.MkdirAll(base, 0700); err != nil {
				t.Fatal(err)
			}
			cfg.CWD = filepath.Join(base, "workspace")
			if existing {
				if err := os.Mkdir(cfg.CWD, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cfg.CWD, "keep.txt"), []byte("user data"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = os.Chmod(gate, 0700) })
			if err := os.Chmod(gate, 0111); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OMP_TEST_DELETE_CWD", cfg.CWD)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := DeleteBoundSession(ctx, cfg, "native-id", file, testRPCLogger()); err != nil {
				t.Fatalf("search-only ancestor prevented native deletion: %v", err)
			}
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				t.Fatalf("native history remained after deletion: %v", err)
			}
			if existing {
				if data, err := os.ReadFile(filepath.Join(cfg.CWD, "keep.txt")); err != nil || string(data) != "user data" {
					t.Fatalf("existing workspace changed: %q, %v", data, err)
				}
			} else if _, err := os.Stat(cfg.CWD); !os.IsNotExist(err) {
				t.Fatalf("temporary workspace was not cleaned: %v", err)
			}
			for _, path := range []string{gate, base} {
				if info, err := os.Stat(path); err != nil || !info.IsDir() {
					t.Fatalf("preexisting ancestor removed: %s, %v", path, err)
				}
			}
		})
	}
}
