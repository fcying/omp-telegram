package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func TestRealOMPWorkspaceMoveCompatibility(t *testing.T) {
	binary := realOMPBinary(t)
	root, err := filepath.Abs(t.TempDir())
	requireStoreOK(t, err)
	dirs := map[string]string{
		"home": filepath.Join(root, "home"), "agent": filepath.Join(root, "agent"),
		"workspace": filepath.Join(root, "workspace"), "sessions": filepath.Join(root, "sessions"),
		"data": filepath.Join(root, "data"), "config": filepath.Join(root, "config"),
		"tmp": filepath.Join(root, "tmp"),
	}
	for _, dir := range dirs {
		requireStoreOK(t, os.MkdirAll(dir, 0700))
	}
	for name, dir := range map[string]string{
		"HOME": dirs["home"], "PI_CODING_AGENT_DIR": dirs["agent"], "TMPDIR": dirs["tmp"],
		"XDG_CONFIG_HOME": dirs["config"], "XDG_DATA_HOME": dirs["data"], "PATH": "/usr/local/bin:/usr/bin:/bin",
	} {
		t.Setenv(name, dir)
	}
	environment, err := omp.NewEnvironment("allowlist", []string{
		"HOME", "PI_CODING_AGENT_DIR", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "PATH",
	}, nil)
	requireStoreOK(t, err)
	// Keep background discovery and cross-instance agents out of this isolated move.
	nativeConfig := filepath.Join(root, "native.yml")
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"prewalk":{"enabled":false},"task":{"crossInstance":false}}`), 0600))
	args := []string{
		"--session-dir", dirs["sessions"], "--model", "openai/gpt-4o", "--no-title",
		"--config", nativeConfig, "--no-tools", "--no-extensions", "--no-skills", "--no-rules", "--no-lsp", "--no-ui",
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	db, err := store.Open(dirs["data"])
	requireStoreOK(t, err)
	w := testWorker(t, &worker{
		b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{
			OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment,
			DataDir: dirs["data"], WorkspaceRoot: dirs["workspace"], QueueCapacity: 4, ProgressMode: "off",
		}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}, slots: make(chan struct{}, 1)}),
		key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation),
	})
	t.Cleanup(func() {
		w.teardownWorker(true)
		cancel()
		w.background.Wait()
		requireStoreOK(t, db.Close())
	})

	oldWorkspace := filepath.Join(dirs["workspace"], "old")
	newWorkspace := filepath.Join(dirs["workspace"], "renamed with spaces")
	requireStoreOK(t, os.MkdirAll(oldWorkspace, 0700))
	nativeInput(t, w, 1, "/new "+oldWorkspace, false)
	if w.client == nil {
		t.Fatal("real OMP session failed to start")
	}
	nativeCatalogReady(t, w)
	before := w.binding
	marker := confirmedModelRole{name: "default", model: omp.Model{Provider: "openai", ID: "gpt-4o"}}
	savedMarker := w.saveModelRole(marker)
	if !savedMarker {
		t.Fatal("failed to record the original session role")
	}
	requireStoreOK(t, os.Rename(oldWorkspace, newWorkspace))

	nativeInput(t, w, 2, "/move "+newWorkspace, false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 2) == "done" && !w.controlInProgress() })
	saved, err := db.Binding(before.Bot, before.Chat, before.Thread)
	requireStoreOK(t, err)
	nativeInfo, err := w.client.SessionInfo(ctx)
	if err != nil || !sameBindingIdentityExceptGeneration(w.binding, saved) ||
		!strings.EqualFold(saved.SessionID, before.SessionID) || saved.Generation != before.Generation+1 ||
		saved.Workspace != newWorkspace || nativeInfo.ID != before.SessionID || nativeInfo.CWD != newWorkspace || nativeInfo.File != saved.Session {
		t.Fatalf("real OMP move did not reconcile the topic binding: saved=%+v runtime=%+v err=%v", saved, nativeInfo, err)
	}
	if w.selectedRole != marker {
		t.Fatal("/move lost the live role marker")
	}
	w.selectedRole = confirmedModelRole{}
	w.restoreModelRole()
	if w.selectedRole != marker {
		t.Fatal("/move lost the session's saved role marker")
	}
	t.Logf("native /move kept session ID and role marker; file path changed: %t", before.Session != saved.Session)
}

func sameBindingIdentityExceptGeneration(left, right store.Binding) bool {
	left.Generation = right.Generation
	left.LastUsedAt = right.LastUsedAt
	return left == right
}
