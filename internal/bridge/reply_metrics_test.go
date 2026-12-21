package bridge

import (
	"encoding/json"
	"html"
	"math"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"omp-telegram/internal/config"
	"omp-telegram/internal/telegram"
)

func replyMetricsMessage(output int64, duration float64) message {
	return message{
		Role:     "assistant",
		ModelID:  "answer-model",
		Provider: "private-provider",
		Duration: &duration,
		Usage:    &messageUsage{Output: &output},
	}
}

func replyMetricsState(t *testing.T, raw string) statusState {
	t.Helper()
	var state statusState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestReplyMetricsWeightsCallsAndResetsBetweenReplies(t *testing.T) {
	var metrics replyMetrics
	metrics.observe(replyMetricsMessage(100, 1000))
	metrics.observe(replyMetricsMessage(100, 3000))
	if got := metrics.speedText(); got != "50 t/s" {
		t.Fatalf("weighted speed = %q, want 50 t/s", got)
	}
	tool := replyMetricsMessage(math.MaxInt64, math.NaN())
	tool.Role, tool.ModelID = "toolResult", "tool-model"
	metrics.observe(tool)
	metrics.observe(message{Role: "user"})
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", statusState{}, &metrics, false, true)); !strings.Contains(got, "answer-model") || strings.Contains(got, "tool-model") || !strings.Contains(got, "50 t/s") {
		t.Fatalf("non-assistant changed reply metadata: %s", got)
	}
	metrics = replyMetrics{}
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", statusState{}, &metrics, true, false)); got != "" {
		t.Fatalf("new reply inherited metadata: %q", got)
	}
	metrics.observe(replyMetricsMessage(30, 2000))
	if got := metrics.speedText(); got != "15 t/s" {
		t.Fatalf("new reply speed = %q, want 15 t/s", got)
	}
}

func TestReplyMetricsRejectsIncompleteAndInvalidCalls(t *testing.T) {
	cases := []struct {
		name   string
		change func(*message)
	}{
		{"missing usage", func(m *message) { m.Usage = nil }},
		{"missing output", func(m *message) { m.Usage.Output = nil }},
		{"missing duration", func(m *message) { m.Duration = nil }},
		{"negative output", func(m *message) { *m.Usage.Output = -1 }},
		{"negative duration", func(m *message) { *m.Duration = -100 }},
		{"zero duration", func(m *message) { *m.Duration = 0 }},
		{"nan duration", func(m *message) { *m.Duration = math.NaN() }},
		{"positive infinity", func(m *message) { *m.Duration = math.Inf(1) }},
		{"negative infinity", func(m *message) { *m.Duration = math.Inf(-1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var metrics replyMetrics
			metrics.observe(replyMetricsMessage(100, 1000))
			bad := replyMetricsMessage(20, 1000)
			bad.ModelID = "last-model"
			tc.change(&bad)
			metrics.observe(bad)
			metrics.observe(replyMetricsMessage(100, 1000))
			if got := metrics.speedText(); got != "" {
				t.Fatalf("incomplete aggregate invented speed: %q", got)
			}
			metrics.observe(bad)
			header := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", statusState{}, &metrics, false, true))
			if !strings.Contains(header, "last-model") || strings.Contains(header, "t/s") || strings.Contains(header, "% (") {
				t.Fatalf("invalid metrics lost model fallback or invented fields: %s", header)
			}
		})
	}
}

func TestReplyMetricsThresholdZeroOutputAndOverflow(t *testing.T) {
	var metrics replyMetrics
	metrics.observe(replyMetricsMessage(0, 1000))
	if got := metrics.speedText(); got != "" {
		t.Fatalf("zero-output call displayed speed: %q", got)
	}
	metrics.observe(replyMetricsMessage(200, 1000))
	if got := metrics.speedText(); got != "100 t/s" {
		t.Fatalf("valid zero-output duration was excluded: %q", got)
	}
	metrics = replyMetrics{}
	metrics.observe(replyMetricsMessage(50, 50))
	if got := metrics.speedText(); got != "" {
		t.Fatalf("sub-100ms aggregate displayed speed: %q", got)
	}
	metrics.observe(replyMetricsMessage(50, 50))
	if got := metrics.speedText(); got != "1000 t/s" {
		t.Fatalf("100ms aggregate speed = %q", got)
	}
	metrics = replyMetrics{}
	metrics.observe(replyMetricsMessage(math.MaxInt64, 1000))
	metrics.observe(replyMetricsMessage(1, 1000))
	if got := metrics.speedText(); got != "" {
		t.Fatalf("token overflow displayed speed: %q", got)
	}
	metrics = replyMetrics{}
	metrics.observe(replyMetricsMessage(1, math.MaxFloat64))
	metrics.observe(replyMetricsMessage(1, math.MaxFloat64))
	if got := metrics.speedText(); got != "" {
		t.Fatalf("duration overflow displayed speed: %q", got)
	}
}

func TestReplyHeaderShowsLiteralModelAndConfiguredSettings(t *testing.T) {
	state := replyMetricsState(t, `{
		"model":{"id":"**answer**`+"`"+`<model>","provider":"private-provider"},
		"thinkingLevel":"**high**`+"`"+`<level>",
		"fastModeActive":false,"fastModeEnabled":true,
		"isStreaming":false,"isCompacting":false,
		"contextUsage":{"tokens":64000,"contextWindow":128000},
		"tokensPerSecond":99999
	}`)
	state.ConfiguredThinking = "**configured**`<level>"
	var metrics replyMetrics
	msg := replyMetricsMessage(120, 1000)
	msg.ModelID = state.Model.ID
	contextTokens := int64(64000)
	msg.Usage.ContextTokens = &contextTokens
	metrics.observe(msg)
	header := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true))
	rendered := telegram.ConvertMarkdown(header)
	for _, want := range []string{
		"<code>" + html.EscapeString(state.Model.ID) + "</code>",
		"<code>" + html.EscapeString(state.ConfiguredThinking) + "</code>",
		"fast off (setting: on)", "50% (128k)", "120 t/s",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("header missing %q: %s", want, rendered)
		}
	}
	if strings.Contains(header, "private-provider") || strings.Contains(header, "99999") || strings.Contains(header, "n/a") {
		t.Fatalf("header leaked provider, sampled speed, or placeholders: %s", header)
	}
}

func TestReplyHeaderDoesNotAttachOtherModelSettings(t *testing.T) {
	for _, raw := range []string{
		`{"model":{"id":"other-model","provider":"private-provider"},"thinkingLevel":"high","fastModeActive":true}`,
		`{"model":{"id":"answer-model","provider":"other-provider"},"thinkingLevel":"high","fastModeActive":true}`,
		`{"thinkingLevel":"high","fastModeActive":true}`,
	} {
		var metrics replyMetrics
		metrics.observe(replyMetricsMessage(10, 1000))
		state := replyMetricsState(t, raw)
		state.ConfiguredThinking = "high"
		header := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true))
		if !strings.Contains(header, "answer-model") || !strings.Contains(header, "10 t/s") || strings.Contains(header, "◒") || strings.Contains(header, "⚡") || strings.Contains(header, "other-") {
			t.Fatalf("queried model settings crossed model identity: %s", header)
		}
	}
	state := replyMetricsState(t, `{"model":{"id":"answer-model"},"fastModeEnabled":true}`)
	if header := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &replyMetrics{}, false, true)); strings.Contains(header, "⚡") || strings.Contains(header, "fast ") || strings.Contains(header, "n/a") || !strings.Contains(header, "answer-model") {
		t.Fatalf("configured-only fast state became actual activity: %s", header)
	}
	var metrics replyMetrics
	metrics.observe(replyMetricsMessage(10, 1000))
	metrics.observe(message{Role: "assistant"})
	if header := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", statusState{}, &metrics, false, true)); strings.Contains(header, "answer-model") || strings.Contains(header, "t/s") || strings.Contains(header, "% (") {
		t.Fatalf("missing latest identity reused earlier assistant: %s", header)
	}
}

func TestReplyHeaderUsesLastAfterOutputContextAndQueriedCapacity(t *testing.T) {
	for _, stateTokens := range []string{"9000", "9233"} {
		state := replyMetricsState(t, `{"model":{"id":"answer-model","provider":"private-provider"},"isStreaming":false,"isCompacting":false,"contextUsage":{"tokens":`+stateTokens+`,"contextWindow":10000,"percent":90}}`)
		msg := replyMetricsMessage(233, 1000)
		total := int64(9233)
		msg.Usage.TotalTokens = &total
		var metrics replyMetrics
		metrics.observe(msg)
		if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); !strings.Contains(got, "92% (10k)") {
			t.Fatalf("after-output usage was omitted or counted twice (state tokens %s): %s", stateTokens, got)
		}
	}
}

func TestReplyHeaderAccountsForContextUsageAndOrchestration(t *testing.T) {
	state := replyMetricsState(t, `{"model":{"id":"answer-model","provider":"private-provider"},"isStreaming":false,"isCompacting":false,"contextUsage":{"tokens":9000,"contextWindow":10000,"percent":90}}`)
	cases := []struct {
		name  string
		usage string
		want  string
	}{
		{"explicit context first", `{"contextTokens":9233,"totalTokens":9000,"output":233,"orchestration":{"input":100}}`, "92% (10k)"},
		{"explicit zero", `{"contextTokens":0,"totalTokens":9233}`, "0% (10k)"},
		{"total without components", `{"totalTokens":9233}`, "92% (10k)"},
		{"complete components", `{"input":8000,"output":233,"cacheRead":500,"cacheWrite":500}`, "92% (10k)"},
		{"zero total uses components", `{"totalTokens":0,"input":8000,"output":233,"cacheRead":500,"cacheWrite":500}`, "92% (10k)"},
		{"empty orchestration", `{"totalTokens":9233,"orchestration":{}}`, "92% (10k)"},
		{"orchestration partial defaults", `{"totalTokens":9233,"orchestration":{"output":233}}`, "90% (10k)"},
		{"orchestration all components", `{"totalTokens":9233,"orchestration":{"input":100,"output":20,"cacheRead":30}}`, "91% (10k)"},
		{"orchestration clamps at zero", `{"totalTokens":9233,"orchestration":{"input":10000}}`, "0% (10k)"},
		{"all components zero", `{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}`, "0% (10k)"},
		{"missing usage", `null`, ""},
		{"missing input", `{"output":233,"cacheRead":0,"cacheWrite":0}`, ""},
		{"missing output", `{"input":9000,"cacheRead":0,"cacheWrite":0}`, ""},
		{"missing cache read", `{"input":9000,"output":233,"cacheWrite":0}`, ""},
		{"missing cache write", `{"input":9000,"output":233,"cacheRead":0}`, ""},
		{"negative explicit context", `{"contextTokens":-1,"totalTokens":9233}`, ""},
		{"negative total", `{"totalTokens":-1,"input":9000,"output":233,"cacheRead":0,"cacheWrite":0}`, ""},
		{"negative component", `{"input":9000,"output":233,"cacheRead":-1,"cacheWrite":0}`, ""},
		{"component overflow", `{"input":9223372036854775807,"output":1,"cacheRead":0,"cacheWrite":0}`, ""},
		{"negative orchestration", `{"totalTokens":9233,"orchestration":{"output":-1}}`, ""},
		{"orchestration overflow", `{"totalTokens":9233,"orchestration":{"input":9223372036854775807,"output":1}}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := replyMetricsMessage(233, 1000)
			msg.Usage = nil
			if err := json.Unmarshal([]byte(tc.usage), &msg.Usage); err != nil {
				t.Fatal(err)
			}
			var metrics replyMetrics
			metrics.observe(msg)
			header := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true))
			if tc.want == "" {
				if strings.Contains(header, "% (") {
					t.Fatalf("incomplete context fabricated: %s", header)
				}
			} else if !strings.Contains(header, tc.want) {
				t.Fatalf("context accounting missing %q: %s", tc.want, header)
			}
		})
	}
}

func TestReplyHeaderRequiresConfirmedIdleAndMatchingContextIdentity(t *testing.T) {
	msg := replyMetricsMessage(233, 1000)
	total := int64(9233)
	msg.Usage.TotalTokens = &total
	var metrics replyMetrics
	metrics.observe(msg)
	for _, flags := range []string{
		``, `"isStreaming":false,`, `"isCompacting":false,`,
		`"isStreaming":true,"isCompacting":false,`,
		`"isStreaming":false,"isCompacting":true,`,
	} {
		state := replyMetricsState(t, `{`+flags+`"model":{"id":"answer-model","provider":"private-provider"},"contextUsage":{"tokens":9000,"contextWindow":10000}}`)
		if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); strings.Contains(got, "% (") {
			t.Fatalf("unconfirmed final context displayed: %s", got)
		}
	}
	for _, model := range []string{`{}`, `{"id":"other-model","provider":"private-provider"}`, `{"id":"answer-model","provider":"other-provider"}`, `{"id":"answer-model"}`} {
		state := replyMetricsState(t, `{"model":`+model+`,"isStreaming":false,"isCompacting":false,"contextUsage":{"tokens":9000,"contextWindow":10000}}`)
		if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); strings.Contains(got, "% (") {
			t.Fatalf("context crossed model identity: %s", got)
		}
	}
	for _, usage := range []string{`null`, `{}`, `{"tokens":9233}`, `{"contextWindow":0}`, `{"contextWindow":-1}`} {
		state := replyMetricsState(t, `{"model":{"id":"answer-model","provider":"private-provider"},"isStreaming":false,"isCompacting":false,"contextUsage":`+usage+`}`)
		if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); strings.Contains(got, "% (") {
			t.Fatalf("missing context capacity fabricated: %s", got)
		}
	}
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", statusState{}, &metrics, false, true)); strings.Contains(got, "% (") || !strings.Contains(got, "233 t/s") || !strings.Contains(got, "answer-model") {
		t.Fatalf("failed state query lost confirmed metrics or fabricated context: %s", got)
	}
}

func TestReplyHeaderContextIsIndependentOfSpeedAndDoesNotCarryForward(t *testing.T) {
	state := replyMetricsState(t, `{"model":{"id":"answer-model","provider":"private-provider"},"isStreaming":false,"isCompacting":false,"contextUsage":{"contextWindow":10000}}`)
	msg := replyMetricsMessage(233, 1000)
	total := int64(9233)
	msg.Usage.TotalTokens = &total
	msg.Duration = nil
	var metrics replyMetrics
	metrics.observe(msg)
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); !strings.Contains(got, "92% (10k)") || strings.Contains(got, "t/s") {
		t.Fatalf("valid context was coupled to unknown speed: %s", got)
	}
	metrics.observe(message{Role: "toolResult"})
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); !strings.Contains(got, "% (") {
		t.Fatalf("non-assistant discarded last assistant context: %s", got)
	}
	metrics.observe(replyMetricsMessage(233, 1000))
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); strings.Contains(got, "% (") {
		t.Fatalf("missing latest usage inherited earlier context: %s", got)
	}
	for _, missingIdentity := range []message{
		{Role: "assistant", Usage: msg.Usage},
		{Role: "assistant", ModelID: msg.ModelID, Usage: msg.Usage},
		{Role: "assistant", Provider: msg.Provider, Usage: msg.Usage},
	} {
		metrics.observe(missingIdentity)
		if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); strings.Contains(got, "% (") {
			t.Fatalf("missing assistant identity fabricated matching context: %s", got)
		}
	}
	metrics = replyMetrics{}
	if got := renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &metrics, false, true)); strings.Contains(got, "% (") {
		t.Fatalf("new reply reused state prompt usage: %s", got)
	}
}

var replyMetricsHTMLTags = regexp.MustCompile(`<[^>]*>`)

func replyMetricsPlain(text string) string {
	return html.UnescapeString(replyMetricsHTMLTags.ReplaceAllString(telegram.ConvertMarkdown(text), ""))
}

func assertReplyMetricsBudget(t *testing.T, parts []string) {
	t.Helper()
	if len(parts) == 0 || len(parts) > maxFinalReplyMessages {
		t.Fatalf("reply message count = %d", len(parts))
	}
	bytes := 0
	for i, part := range parts {
		bytes += len(part)
		if !utf8.ValidString(part) || utf16Length(replyMetricsPlain(part)) > telegram.MaxMessageUTF16 {
			t.Fatalf("invalid Unicode or oversized Telegram page %d", i)
		}
	}
	if bytes > maxFinalReplyBytes {
		t.Fatalf("reply byte overflow: bytes=%d", bytes)
	}
}

func TestSequentialReplyPreservesMarkdownAndUnicode(t *testing.T) {
	w, _, _, _ := replyStatusWorker(t)
	body := "## 中文 😀\n\n**bold** and `literal <&>`\n\n```go\nfmt.Println(\"😀\")\n```\n\n| A | B |\n|---|---|\n| 一 | 二 |"
	assistantMessage(t, w, body)
	stoppedAssistantMessage(t, w, strings.Repeat("😀", 5000))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messageCount":2,"messages":[]}`))
	awaitReplyStatus(t, w)
	parts := researchReplies(t, w, 2)
	assertReplyMetricsBudget(t, parts)
	if len(parts) < 4 || replyBody(t, w, 2, 0) != body || !strings.Contains(parts[1], "`safe`") {
		t.Fatalf("Markdown intermediate body or attached final status changed: %q", parts)
	}
	visible := replyBody(t, w, 2, 1) + strings.Join(parts[2:], "")
	if strings.Count(visible, "😀") != 5000 || strings.Contains(visible, replyTruncatedNotice) || strings.Count(strings.Join(parts[1:], ""), "`safe`") != 1 {
		t.Fatal("Unicode pagination lost or duplicated body text")
	}
}

func TestTruncatedRepliesDoNotSuppressLaterBodies(t *testing.T) {
	w, _, _, _ := replyStatusWorker(t)
	start := 0
	for _, text := range []string{
		strings.Repeat("x", maxFinalReplyBytes+1),
		strings.Repeat("y", telegram.MaxMessageUTF16*maxFinalReplyMessages),
	} {
		assistantMessage(t, w, text)
		rows := researchReplies(t, w, 2)
		parts := rows[start:]
		assertReplyMetricsBudget(t, parts)
		if len(parts) < 2 || parts[len(parts)-1] != replyTruncatedNotice || strings.Count(strings.Join(parts, "\n"), replyTruncatedNotice) != 1 {
			t.Fatalf("oversized reply did not retain a body and one trailing notice: %d parts", len(parts))
		}
		if !strings.HasPrefix(replyBody(t, w, 2, start), text[:1]) || queueState(t, w, 2) != "submitted" {
			t.Fatal("truncation lost the current reply or settled the task")
		}
		start = len(rows)
	}
	stoppedAssistantMessage(t, w, "Final summary")
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	awaitReplyStatus(t, w)
	rows := researchReplies(t, w, 2)
	if len(rows) != start+1 || queueState(t, w, 2) != "done" {
		t.Fatalf("missing or duplicated final reply after truncation: %d rows", len(rows))
	}
	_, body := attachedReplyBody(t, rows[start])
	if body != "Final summary" {
		t.Fatalf("wrong final body after truncation: %q", body)
	}
}

func TestSequentialReplyCountsMarkdownBytesAndFenceRepair(t *testing.T) {
	for _, markerSize := range []int{maxFinalReplyBytes / 4, maxFinalReplyBytes/2 + 1} {
		w, _, _, _ := replyStatusWorker(t)
		marker := strings.Repeat("`", markerSize)
		body := marker + "\nbody\n" + marker + "\n\n" + marker + "\n" + strings.Repeat("x", telegram.MaxMessageUTF16+1) + "\n" + marker
		stoppedAssistantMessage(t, w, body)
		w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
		awaitReplyStatus(t, w)
		parts := researchReplies(t, w, 2)
		assertReplyMetricsBudget(t, parts)
		if strings.Count(strings.Join(parts, "\n"), replyTruncatedNotice) != 1 {
			t.Fatal("Markdown byte/fence overflow lost its single truncation notice")
		}
		if len(parts) == 1 {
			if parts[0] != replyTruncatedNotice {
				t.Fatal("fully truncated body produced an orphan status")
			}
		} else if !strings.Contains(parts[0], "`safe`") {
			t.Fatal("retained Markdown body lost its attached status")
		}
	}
}

func TestFinalHeaderBoundaryPreservesMarkdownAndUTF16(t *testing.T) {
	w, f, _, _ := replyStatusWorker(t)
	code := strings.Repeat("😀", 1900)
	body := "```text\n" + code + "\n```\n\n**End** [link](https://example.com/a?b=c&d=e)\n\n" + strings.Repeat("尾", 600)
	stoppedAssistantMessage(t, w, body)
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messageCount":1,"messages":[]}`))
	awaitReplyStatus(t, w)
	parts := researchReplies(t, w, 2)
	assertReplyMetricsBudget(t, parts)
	if len(parts) < 2 || strings.Count(strings.Join(parts, ""), "`safe`") != 1 || !strings.Contains(parts[0], "`safe`") {
		t.Fatalf("boundary header repeated, orphaned, or absent: %q", parts)
	}
	deliverReplies(t, w)
	f.mu.Lock()
	defer f.mu.Unlock()
	var visible strings.Builder
	for i, request := range f.messages {
		text, _ := request["text"].(string)
		plain := html.UnescapeString(replyMetricsHTMLTags.ReplaceAllString(text, ""))
		var replyTo any
		if i == 0 {
			replyTo = float64(2)
		}
		if utf16Length(plain) > telegram.MaxMessageUTF16 || request["message_id"] != nil || sentReplyTarget(request) != replyTo || request["parse_mode"] != "HTML" {
			t.Fatalf("invalid rendered boundary page: %+v", request)
		}
		header, _, _ := strings.Cut(text, "\n")
		if (i == 0) != strings.Contains(header, "<code>safe</code>") {
			t.Fatalf("header must appear on first body page only: %q", text)
		}
		visible.WriteString(plain)
	}
	joined := visible.String()
	if strings.Count(joined, "😀") != 1900 || strings.Count(joined, "尾") != 600 || strings.Count(joined, "End") != 1 || strings.Count(joined, "link") != 1 {
		t.Fatalf("header pagination lost or duplicated Markdown/Unicode body: %q", joined)
	}
	if first, _ := f.messages[0]["text"].(string); !strings.Contains(first, "<pre>") || !strings.Contains(first, "</pre>") {
		t.Fatal("header detached from fitting code block or lost code semantics")
	}
	var linkPage string
	for _, request := range f.messages {
		text, _ := request["text"].(string)
		if strings.Contains(text, ">link</a>") {
			linkPage = text
		}
	}
	if !strings.Contains(linkPage, `<a href="https://example.com/a?b=c&amp;d=e">link</a>`) || !strings.Contains(linkPage, "<b>End</b>") {
		t.Fatal("header pagination damaged bold/link semantics")
	}
}
