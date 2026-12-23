package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
)

const updateReleaseURL = "https://github.com/fcying/omp-telegram/releases/"

func updateRedirect(req *http.Request, location string) (*http.Response, error) {
	return &http.Response{
		Request: req, StatusCode: http.StatusFound, Body: http.NoBody,
		Header: http.Header{"Location": {location}},
	}, nil
}

func TestTelegramUpdateVersions(t *testing.T) {
	for _, tc := range []struct {
		current string
		lang    i18n.Language
		want    string
	}{
		{"v0.18.9 (abc123-dirty)", i18n.English, "Update available. Run <code>omp-telegram update</code>"},
		{"v0.18.10 (abc123)", i18n.Chinese, "当前已是最新稳定版."},
		{"v0.19.0", i18n.English, "newer than the latest stable release"},
		{testAppVersion, i18n.Chinese, "当前为开发构建"},
	} {
		t.Run(tc.current, func(t *testing.T) {
			w, fake, command := setupWorkspaceWorker(t)
			w.b.version = tc.current
			w.b.bot.Username = "TestBot"
			w.b.setLanguage(tc.lang)
			var calls atomic.Int32
			http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "api.telegram.org" {
					return fake.RoundTrip(req)
				}
				calls.Add(1)
				if req.Method != http.MethodGet || req.URL.String() != updateReleaseURL+"latest" {
					return nil, errors.New("unexpected download")
				}
				return updateRedirect(req, updateReleaseURL+"tag/v0.18.10")
			})
			command("/update@TestBot")
			select {
			case latest := <-w.updateResult:
				w.finishUpdateCheck(latest)
			case <-time.After(3 * time.Second):
				t.Fatal("version check did not complete")
			}
			deliverReplies(t, w)
			if calls.Load() != 1 || !fake.has(11, tc.current) || !fake.has(11, "v0.18.10") || !fake.has(11, tc.want) {
				t.Fatalf("unexpected version report or asset download: %q", nativeOutputs(t, w))
			}
			if w.client != nil || w.taskActive() || len(w.queue) != 0 || queueState(t, w, 1) != "done" {
				t.Fatal("version check started model work or left its command unsettled")
			}
		})
	}
}

func TestTelegramUpdateBlockedLookupKeepsWorkerResponsive(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	w.b.version = "v0.18.0"
	started := make(chan struct{})
	unblock := make(chan struct{})
	var calls atomic.Int32
	http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-unblock:
			return updateRedirect(req, updateReleaseURL+"tag/v0.19.0")
		}
	})
	w.input = make(chan incoming, 4)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		w.run()
	}()
	t.Cleanup(func() {
		w.cancel()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not stop")
		}
	})
	send := func(id int64, text string) {
		u := update(id, 11, text)
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		requireStoreOK(t, w.b.db.Accept(id, raw))
		w.input <- incoming{id: id, msg: u.Message}
	}
	send(1, "/update")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("version check did not start")
	}
	send(2, "/update")
	send(3, "/help update")
	waitFor(t, func() bool { return queueState(t, w, 3) == "done" })
	out := nativeOutputs(t, w)
	if !strings.Contains(out, "already running") || !strings.Contains(out, "never installs updates") {
		t.Fatalf("controls did not complete during the check: %q", out)
	}
	close(unblock)
	waitFor(t, func() bool { return strings.Contains(nativeOutputs(t, w), "Update available") })
	if calls.Load() != 1 {
		t.Fatal("duplicate request started a second check")
	}
}

func TestTelegramUpdateRejectsArgumentsAndUntrustedResultsDuringTask(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.version = "v0.18.0"
	w.busy = true
	w.queue = []queued{{id: 900, text: "unchanged"}}
	defer func() {
		w.busy = false
		w.queue = nil
	}()
	var calls atomic.Int32
	http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
		switch calls.Add(1) {
		case 1:
			return updateRedirect(req, "https://example.org/PRIVATE/tag/v1.0.0")
		case 2:
			return updateRedirect(req, updateReleaseURL+"tag/v0.19.0-PRIVATE")
		case 3:
			return nil, errors.New("PRIVATE network failure")
		default:
			return updateRedirect(req, updateReleaseURL+"tag/v0.18.0")
		}
	})
	command("/update v0.17.0")
	if w.updateResult != nil || latestLanguageOutput(t, w) != w.commandUsage("update") {
		t.Fatal("Telegram accepted an installation argument")
	}
	for i := range 4 {
		command("/update")
		select {
		case latest := <-w.updateResult:
			w.finishUpdateCheck(latest)
		case <-time.After(3 * time.Second):
			t.Fatal("version check did not finish")
		}
		out := latestLanguageOutput(t, w)
		if i < 3 && (!strings.Contains(out, "Try /update again later") || strings.Contains(out, "PRIVATE")) {
			t.Fatalf("unsafe or misleading lookup failure: %q", out)
		}
		if i == 3 && !strings.Contains(out, "running the latest stable version") {
			t.Fatalf("failed lookup prevented retry: %q", out)
		}
	}
	if calls.Load() != 4 || !w.busy || w.client != nil || len(w.queue) != 1 || w.queue[0].id != 900 {
		t.Fatal("read-only lookup followed a redirect or changed active work")
	}
}

func TestTelegramUpdateCancelledOnWorkerExit(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	started := make(chan context.Context, 1)
	http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
		started <- req.Context()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	command("/update")
	select {
	case ctx := <-started:
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 10*time.Second || w.canEvict() {
			t.Fatal("unbounded or evictable pending check")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("version check never started")
	}
	w.cancel()
	select {
	case latest := <-w.updateResult:
		w.finishUpdateCheck(latest)
	case <-time.After(3 * time.Second):
		t.Fatal("worker cancellation did not interrupt the HTTP request")
	}
	if nativeOutputs(t, w) != "" {
		t.Fatal("cancelled check produced a late reply")
	}
}
