package bridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"omp-telegram/internal/i18n"
)

const fixtureContextBreakdown = `{
	"contextWindow":10000,"usedTokens":3200,"freeTokens":5800,"autoCompactBufferTokens":1000,
	"categories":[
		{"id":"system-prompt","label":"PRIVATE","tokens":1200,"entries":[{"text":"SECRET"}]},
		{"id":"assistant-thinking","tokens":0},
		{"id":"tool-output","tokens":1700},
		{"id":"PRIVATE-new-kind","tokens":300}
	]
}`

func TestContextCommandShowsOnlyCounts(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/context extra")
	if latestLanguageOutput(t, w) != w.commandUsage("context") || w.client != nil {
		t.Fatal("invalid arguments started a session or did not report usage")
	}
	command("/new " + t.TempDir())
	client := w.client
	command("/context")
	want := "Context: 32% (3.2k / 10k)\nSystem prompt: 1.2k\nTool output: 1.7k\nOther: 300\n\nCompaction reserve: 1k\nFree: 5.8k"
	text := latestLanguageOutput(t, w)
	if text != want || w.client != client || w.taskActive() || len(w.queue) != 0 {
		t.Fatalf("unexpected /context result: %q", text)
	}
	w.b.setLanguage(i18n.Chinese)
	command("/context")
	text = latestLanguageOutput(t, w)
	if !strings.Contains(text, "工具输出: 1.7k") || !strings.Contains(text, "剩余可用: 5.8k") || strings.Contains(text, "PRIVATE") {
		t.Fatalf("localized breakdown: %q", text)
	}
}

func TestContextUnavailableKeepsSession(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "get_context_breakdown")
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	client := w.client
	command("/status")
	total := statusFields(latestLanguageOutput(t, w))["Context"]
	command("/context")
	text := latestLanguageOutput(t, w)
	if total == "" || statusFields(text)["Context"] != total || !strings.Contains(text, "Category details unavailable") || strings.Contains(text, "PRIVATE") || w.client != client || w.controlInProgress() {
		t.Fatalf("unsupported RPC lost status or exposed diagnostics: %q", text)
	}
}

func TestContextBreakdownWithoutReserve(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		used, free                        int
		wantContext, wantOutput, wantFree string
	}{
		{"overfull", 12000, 0, "120% (12k / 10k)", "12k", "0"},
		{"full", 10000, 0, "100% (10k / 10k)", "10k", "0"},
		{"space-left", 8000, 2000, "80% (8k / 10k)", "8k", "2k"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"contextWindow":10000,"usedTokens":%d,"autoCompactBufferTokens":0,
				"freeTokens":%d,"categories":[{"id":"tool-output","tokens":%d}]}`, tc.used, tc.free, tc.used)
			text := formatContextBreakdown(i18n.English, []byte(raw), statusState{})
			fields := statusFields(text)
			if fields["Context"] != tc.wantContext || fields["Tool output"] != tc.wantOutput ||
				fields["Compaction reserve"] != "0" || fields["Free"] != tc.wantFree {
				t.Fatalf("unexpected context breakdown: %q", text)
			}
		})
	}
}

func TestContextInconsistentCountsFallBack(t *testing.T) {
	var state statusState
	requireStoreOK(t, json.Unmarshal([]byte(`{"contextUsage":{"tokens":50,"contextWindow":100}}`), &state))
	for _, raw := range []string{
		strings.Replace(fixtureContextBreakdown, `"freeTokens":5800`, `"freeTokens":0`, 1),
		strings.Replace(fixtureContextBreakdown, `"tokens":1700`, `"tokens":null`, 1),
		strings.Replace(fixtureContextBreakdown, `"tokens":1700`, `"tokens":1701`, 1),
		strings.Replace(fixtureContextBreakdown, `"tool-output"`, `"system-prompt"`, 1),
	} {
		text := formatContextBreakdown(i18n.English, []byte(raw), state)
		if !strings.HasPrefix(text, "Context: 50% (50 / 100)\nCategory details unavailable") || strings.Contains(text, "System prompt") {
			t.Fatalf("partial or misleading context details: %q", text)
		}
	}
}

func TestReleasedContextRequiresIdleEvidence(t *testing.T) {
	for _, state := range []string{"idle", "pending"} {
		t.Run(state, func(t *testing.T) {
			w, _, _, before := releasedIdleWorker(t)
			if state == "pending" {
				t.Setenv("OMP_TELEGRAM_FIXTURE_ABORT_STATE", state)
			}
			nativeInput(t, w, 100, "/context", false)
			result := waitOperation(t, w)
			drainStatusOutput(t, w)
			w.operationReturned(result)
			if (w.client == nil) != (state == "idle") || !sameBindingIdentity(w.binding, before) || !strings.Contains(latestLanguageOutput(t, w), "Tool output: 1.7k") {
				t.Fatal("context inspection released pending work, retained an idle runtime or lost the saved session")
			}
		})
	}
}

func TestContextRejectsUnrelatedSessionState(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	nativeInput(t, w, 100, "/context", false)
	result := waitOperation(t, w)
	result.data = json.RawMessage(`{"sessionId":"another-session"}`)
	w.operationReturned(result)
	if latestLanguageOutput(t, w) != w.tr(i18n.Msg.FailedReadSessionState) || w.controlInProgress() {
		t.Fatal("displayed a breakdown without a matching session or left controls blocked")
	}
}
