package omp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	btwSnowflake = "0ff02c50ae6d8b91"
	btwStart     = `{"id":"` + btwSnowflake + `","leafId":null,"question":"why?","answer":"","status":"running","createdAt":1,"updatedAt":1}`
	btwRoot      = `"id":"` + btwSnowflake + `","question":"why?","answer":"first","status":"complete"`
	btwFollow    = `{"question":"and?","answer":"","status":"running"}`
	btwFollowAck = `{` + btwRoot + `,"followUps":[` + btwFollow + `]}`
)

// Use the real RPC reader and request correlation with scripted native replies.
// An empty reply represents a rejection carrying private provider diagnostics.
func btwFixture(t *testing.T, replies ...string) (context.Context, *Client, <-chan map[string]any) {
	t.Helper()
	pipe := func() (*os.File, *os.File) {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close(); w.Close() })
		return r, w
	}
	requests, stdin := pipe()
	stdout, responses := pipe()
	c := &Client{
		log: testRPCLogger(), stdin: stdin, stdout: stdout,
		writeGate: make(chan struct{}, 1), pending: make(map[string]request),
		ready: make(chan struct{}), stop: make(chan struct{}), readDone: make(chan struct{}),
		queuedEvents: make(chan json.RawMessage, 1),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	go c.readLoop()
	seen := make(chan map[string]any, len(replies))
	go func() {
		defer close(seen)
		fmt.Fprintln(responses, `{"type":"ready","protocolVersion":1,"supportedProtocolVersions":[1,2],"maxFrameBytes":1048576,"maxReassembledFrameBytes":67108864}`)
		input, output := json.NewDecoder(requests), json.NewEncoder(responses)
		for _, data := range replies {
			var req map[string]any
			if input.Decode(&req) != nil {
				return
			}
			seen <- req
			reply := map[string]any{"type": "response", "id": req["id"], "command": req["type"], "success": data != ""}
			if data == "" {
				reply["code"], reply["error"] = rpcSensitiveCanary, rpcSensitiveCanary
			} else {
				reply["data"] = json.RawMessage(data)
			}
			if err := output.Encode(reply); err != nil {
				t.Errorf("fixture reply: %v", err)
				return
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		stdin.Close()
		for range seen {
		}
		responses.Close()
		<-c.readDone
	})
	select {
	case <-c.ready:
	case <-ctx.Done():
		t.Fatal("BTW fixture not ready")
	}
	return ctx, c, seen
}

func TestBtwNativeStartFollowUpAndTargetedCancellation(t *testing.T) {
	ctx, c, seen := btwFixture(t, `{"record":`+btwStart+`}`, `{"record":`+btwFollowAck+`}`, `{"cancelled":false}`, `{"cancelled":true}`)
	first, err := c.AskBtw(ctx, "  why?\n", "")
	if err != nil || first.ID != btwSnowflake || first.Latest().Question != "why?" || first.Latest().Status != "running" {
		t.Fatalf("new topic was not acknowledged: %v", err)
	}
	newTopic := <-seen
	if newTopic["type"] != "btw" || newTopic["question"] != "why?" || len(newTopic) != 3 {
		t.Fatal("new topic must omit recordId and leave inject to native settings")
	}
	next, err := c.AskBtw(ctx, "and?", first.ID)
	if err != nil || next.ID != first.ID || next.BtwTurn.Answer != "first" || next.Latest() != (BtwTurn{Question: "and?", Status: "running"}) {
		t.Fatalf("follow-up was confused with the completed root: %v", err)
	}
	if req := <-seen; req["recordId"] != first.ID || len(req) != 4 {
		t.Fatal("follow-up lost its topic or overrode inject")
	}
	if cancelled, err := c.CancelBtw(ctx, first.ID); err != nil || cancelled {
		t.Fatalf("explicit no-match was not preserved: %v", err)
	}
	if req := <-seen; req["type"] != "btw_cancel" || req["recordId"] != first.ID {
		t.Fatal("targeted cancellation must not cancel a different topic")
	}
	if cancelled, err := c.CancelBtw(ctx, ""); err != nil || !cancelled {
		t.Fatalf("starting topic cancellation failed: %v", err)
	}
	if req := <-seen; req["type"] != "btw_cancel" || len(req) != 2 {
		t.Fatal("cancel during startup must omit recordId")
	}
}

func TestBtwHistoryPreservesNativeOrderAndProjectsAllTurns(t *testing.T) {
	const history = `{"records":[{"id":"Z_a-2","question":"old?","answer":"","status":"interrupted"},{` + btwRoot + `,"followUps":[
		{"question":"failure?","answer":"partial","status":"error","error":"` + rpcSensitiveCanary + `"},
		{"question":"stop?","status":"cancelled"},
		{"question":"again?","answer":"live","status":"running"}]}]}`
	ctx, c, seen := btwFixture(t, history, `{"records":[]}`)
	records, err := c.BtwHistory(ctx)
	if err != nil || len(records) != 2 || records[0].ID != "Z_a-2" || records[1].ID != btwSnowflake || len(records[1].FollowUps) != 3 {
		t.Fatalf("native order or topic identity lost: %v", err)
	}
	if req := <-seen; req["type"] != "get_btw_history" {
		t.Fatal("history must use the native read-only command")
	}
	if records[1].Latest().Answer != "live" || records[1].FollowUps[0].Answer != "partial" || strings.Contains(fmt.Sprint(records), rpcSensitiveCanary) {
		t.Fatal("lost live answer, substituted a diagnostic, or retained private fields")
	}
	if empty, err := c.BtwHistory(ctx); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("explicit empty history is valid: %v", err)
	}
}

func TestBtwHistoryRejectsMalformedOrAmbiguousSnapshots(t *testing.T) {
	const good = `{` + btwRoot + `}`
	bad := []string{
		`null`, `{}`, `{"records":null}`, `{"records":{}}`, `{"records":[null]}`,
		`{"records":[` + good + `,` + good + `]}`,
		`{"records":[` + btwStart + `,` + strings.Replace(btwStart, btwSnowflake, "other", 1) + `]}`,
	}
	for _, record := range []string{
		`{"question":"why?","answer":"","status":"complete"}`,
		`{"id":"bad","question":"why?","status":"complete"}`,
		`{"id":"bad","question":" ","answer":"","status":"error"}`,
		`{"id":"bad","question":"q","answer":null,"status":"cancelled"}`,
		`{"id":"bad","question":"q","answer":"","status":"` + rpcSensitiveCanary + `"}`,
		`{` + btwRoot + `,"followUps":null}`,
		`{` + btwRoot + `,"followUps":[null]}`,
		`{` + btwRoot + `,"followUps":[{"question":"q","answer":false,"status":"complete"},` + btwFollow + `]}`,
		`{` + btwRoot + `,"followUps":[` + btwFollow + `,` + btwFollow + `]}`,
		strings.TrimSuffix(btwStart, "}") + `,"followUps":[` + btwFollow + `]}`,
	} {
		bad = append(bad, `{"records":[{"id":"valid","question":"q","answer":"ok","status":"complete"},`+record+`]}`)
	}
	ctx, c, _ := btwFixture(t, bad...)
	for i := range bad {
		if records, err := c.BtwHistory(ctx); records != nil || !errors.Is(err, errProtocol) || strings.Contains(err.Error(), rpcSensitiveCanary) {
			t.Fatalf("case %d: malformed history was exposed or not a protocol error", i)
		}
	}
}

func TestAskBtwRequiresMatchingStartingCheckpoint(t *testing.T) {
	for _, tc := range []struct{ name, question, id, data string }{
		{"missing", "why?", "", `{}`},
		{"null", "why?", "", `{"record":null}`},
		{"wrong question", "different", "", `{"record":` + btwStart + `}`},
		{"already finished", "why?", "", `{"record":{` + btwRoot + `}}`},
		{"stale partial", "why?", "", `{"record":` + strings.Replace(btwStart, `"answer":""`, `"answer":"stale"`, 1) + `}`},
		{"missing answer", "why?", "", `{"record":` + strings.Replace(btwStart, `"answer":"",`, ``, 1) + `}`},
		{"unexpected follow-up", "and?", "", `{"record":` + btwFollowAck + `}`},
		{"missing follow-up", "why?", btwSnowflake, `{"record":` + btwStart + `}`},
		{"wrong target", "and?", "other", `{"record":` + btwFollowAck + `}`},
		{"root matches instead", "why?", btwSnowflake, `{"record":` + btwFollowAck + `}`},
		{"broken root", "and?", btwSnowflake, `{"record":` + strings.Replace(btwFollowAck, `"first"`, `null`, 1) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, c, _ := btwFixture(t, tc.data)
			if record, err := c.AskBtw(ctx, tc.question, tc.id); record.ID != "" || !errors.Is(err, errProtocol) {
				t.Fatalf("accepted or misclassified invalid starting ACK: %v", err)
			}
		})
	}
}

func TestBtwInvalidTargetsNeverBroadenRequest(t *testing.T) {
	last := "A" + strings.Repeat("_", 127)
	ctx, c, seen := btwFixture(t, `{"cancelled":true}`)
	for _, id := range []string{" ", " foo", "foo\n", "-topic", "_topic", "foo/bar", "foo.bar", "你好", last + "a"} {
		if _, err := c.AskBtw(ctx, "q", id); !errors.Is(err, errProtocol) {
			t.Fatal("invalid follow-up must not start a new question")
		}
		if ok, err := c.CancelBtw(ctx, id); ok || !errors.Is(err, errProtocol) {
			t.Fatal("invalid target must not cancel the current question")
		}
		var record BtwRecord
		if json.Unmarshal(fmt.Appendf(nil, `{"id":%q,"question":"q","answer":"","status":"running"}`, id), &record) == nil {
			t.Fatal("invalid returned ID accepted")
		}
	}
	if _, err := c.AskBtw(ctx, " \t\n", ""); !errors.Is(err, errProtocol) {
		t.Fatal("blank question admitted")
	}
	if ok, err := c.CancelBtw(ctx, last); err != nil || !ok || (<-seen)["recordId"] != last {
		t.Fatal("invalid request reached RPC or maximum-length ID was altered")
	}
}

func TestBtwCancelRequiresBooleanAndPreservesRejections(t *testing.T) {
	ctx, c, _ := btwFixture(t, `{}`, `{"cancelled":null}`, `{"cancelled":"false"}`, "", "", "")
	for range 3 {
		if ok, err := c.CancelBtw(ctx, ""); ok || !errors.Is(err, errProtocol) {
			t.Fatal("missing or malformed cancelled flag treated as no match")
		}
	}
	_, ask := c.AskBtw(ctx, "why?", "")
	_, cancel := c.CancelBtw(ctx, "")
	_, history := c.BtwHistory(ctx)
	for _, err := range []error{ask, cancel, history} {
		var rejection *CommandRejection
		if ClassifyError(err) != "rejected" || strings.Contains(err.Error(), rpcSensitiveCanary) || !errors.As(err, &rejection) || rejection.Code != "" || rejection.Message != "" {
			t.Fatal("native refusal was misclassified or leaked private diagnostics")
		}
	}
}

func TestBtwFrameTerminalFollowUpAndDeltaAreDistinct(t *testing.T) {
	var frame BtwFrame
	if err := json.Unmarshal([]byte(`{"type":"btw_delta","recordId":"`+btwSnowflake+`","delta":"partial"}`), &frame); err != nil || frame.RecordID != btwSnowflake || frame.Delta != "partial" {
		t.Fatal("missing live delta")
	}
	terminal := `{"type":"btw_record","record":{` + btwRoot + `,"followUps":[{"question":"and?","answer":"final","status":"complete"}]},"inject":"steer"}`
	if err := json.Unmarshal([]byte(terminal), &frame); err != nil || frame.Record.ID != btwSnowflake || frame.Record.Latest().Answer != "final" || frame.Inject != "steer" || frame.Delta != "" {
		t.Fatal("terminal follow-up lost or mixed with a stale delta")
	}
	cancelled := `{"type":"btw_record","record":{"id":"other","question":"q","status":"cancelled"}}`
	if err := json.Unmarshal([]byte(cancelled), &frame); err != nil || frame.Record.Latest().Status != "cancelled" || frame.Inject != "" {
		t.Fatal("cancellation without text lost or retained a stale injection")
	}
	for _, raw := range []string{
		`{"type":"btw_delta","recordId":"../bad","delta":"x"}`,
		`{"type":"btw_delta","recordId":"ok"}`,
		`{"type":"btw_record","record":null}`,
		`{"type":"btw_record","record":` + btwStart + `,"inject":"unsafe"}`,
		`{"type":"btw_record","record":` + btwStart + `,"recordId":"other"}`,
	} {
		if err := json.Unmarshal([]byte(raw), &frame); !errors.Is(err, errProtocol) {
			t.Fatal("malformed event accepted")
		}
	}
}
