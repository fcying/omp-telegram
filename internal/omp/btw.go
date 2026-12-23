package omp

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// BtwTurn projects only conversation text and state, never provider diagnostics.
type BtwTurn struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Status   string `json:"status"`
}

// BtwRecord keeps the original question at the root, even during a follow-up.
type BtwRecord struct {
	BtwTurn
	ID        string    `json:"id"`
	FollowUps []BtwTurn `json:"followUps,omitempty"`
}

func (r BtwRecord) Latest() BtwTurn {
	if n := len(r.FollowUps); n != 0 {
		return r.FollowUps[n-1]
	}
	return r.BtwTurn
}

// Match the native history store, including zero-padded hexadecimal snowflakes.
var btwRecordID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

// A cancellation may omit the answer. Distinguish it from explicit null
// without keeping a second copy of a potentially large answer.
type btwAnswer struct {
	text    string
	present bool
}

func (a *btwAnswer) UnmarshalJSON(raw []byte) error {
	if raw[0] != '"' || json.Unmarshal(raw, &a.text) != nil {
		return errProtocol
	}
	a.present = true
	return nil
}

type btwWireTurn struct {
	Question string    `json:"question"`
	Answer   btwAnswer `json:"answer"`
	Status   string    `json:"status"`
}

func (w btwWireTurn) turn(latest bool) (BtwTurn, error) {
	if strings.TrimSpace(w.Question) == "" || (!w.Answer.present && w.Status != "cancelled") {
		return BtwTurn{}, errProtocol
	}
	switch w.Status {
	case "running":
		if !latest {
			return BtwTurn{}, errProtocol
		}
	case "complete", "cancelled", "error", "interrupted":
	default:
		return BtwTurn{}, errProtocol
	}
	return BtwTurn{Question: w.Question, Answer: w.Answer.text, Status: w.Status}, nil
}

// UnmarshalJSON applies the same validation to history, ACKs and live snapshots.
func (r *BtwRecord) UnmarshalJSON(raw []byte) error {
	var wire struct {
		btwWireTurn
		ID        string        `json:"id"`
		FollowUps []btwWireTurn `json:"followUps"`
	}
	wire.FollowUps = []btwWireTurn{} // omitted is valid, explicit null is not
	if json.Unmarshal(raw, &wire) != nil || !btwRecordID.MatchString(wire.ID) || wire.FollowUps == nil {
		return errProtocol
	}
	n := len(wire.FollowUps)
	root, err := wire.turn(n == 0)
	if err != nil {
		return err
	}
	record := BtwRecord{ID: wire.ID, BtwTurn: root}
	if n > 0 {
		record.FollowUps = make([]BtwTurn, n)
		for i, followUp := range wire.FollowUps {
			record.FollowUps[i], err = followUp.turn(i == n-1)
			if err != nil {
				return err
			}
		}
	}
	*r = record
	return nil
}

// BtwFrame is decoded by the sole Events consumer, not by the RPC caller.
type BtwFrame struct {
	Record   BtwRecord `json:"record"`
	RecordID string    `json:"recordId"`
	Delta    string    `json:"delta"`
	Inject   string    `json:"inject"`
}

func (f *BtwFrame) UnmarshalJSON(raw []byte) error {
	type frame BtwFrame
	var wire struct {
		frame
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return errProtocol
	}
	switch wire.Type {
	case "btw_delta":
		if !btwRecordID.MatchString(wire.RecordID) || wire.Delta == "" || wire.Record.ID != "" || wire.Inject != "" {
			return errProtocol
		}
	case "btw_record":
		if wire.Record.ID == "" || wire.RecordID != "" || wire.Delta != "" || (wire.Inject != "" && wire.Record.Latest().Status != "complete") {
			return errProtocol
		}
	default:
		return errProtocol
	}
	*f = BtwFrame(wire.frame)
	return nil
}

func (c *Client) callBtw(ctx context.Context, command, recordID string, fields map[string]any, response any) error {
	if recordID != "" {
		if !btwRecordID.MatchString(recordID) {
			return errProtocol
		}
		if fields == nil {
			fields = make(map[string]any)
		}
		fields["recordId"] = recordID
	}
	raw, err := c.Call(ctx, command, fields)
	if err != nil {
		// Retain explicit rejection, not arbitrary provider messages or codes.
		if ClassifyError(err) == "rejected" {
			return &classifiedError{kind: "rejected", err: &CommandRejection{Command: command}}
		}
		return err
	}
	if json.Unmarshal(raw, response) != nil {
		return errProtocol
	}
	return nil
}

// AskBtw returns only the starting checkpoint. Native settings control inject;
// the answer and any proposed steering prompt arrive separately on Events.
func (c *Client) AskBtw(ctx context.Context, question, recordID string) (BtwRecord, error) {
	question = strings.TrimSpace(question)
	if question == "" || !utf8.ValidString(question) {
		return BtwRecord{}, errProtocol
	}
	var ack struct {
		Record BtwRecord `json:"record"`
	}
	if err := c.callBtw(ctx, "btw", recordID, map[string]any{"question": question}, &ack); err != nil {
		return BtwRecord{}, err
	}
	record := ack.Record
	latest := record.Latest()
	if latest.Status != "running" || latest.Question != question || latest.Answer != "" {
		return BtwRecord{}, errProtocol
	}
	if recordID == "" {
		if len(record.FollowUps) != 0 {
			return BtwRecord{}, errProtocol
		}
	} else if record.ID != recordID || len(record.FollowUps) == 0 {
		return BtwRecord{}, errProtocol
	}
	return record, nil
}

// CancelBtw with an empty ID targets the current running or starting question.
func (c *Client) CancelBtw(ctx context.Context, recordID string) (bool, error) {
	var ack struct {
		Cancelled *bool `json:"cancelled"`
	}
	if err := c.callBtw(ctx, "btw_cancel", recordID, nil, &ack); err != nil {
		return false, err
	}
	if ack.Cancelled == nil {
		return false, errProtocol
	}
	return *ack.Cancelled, nil
}

// BtwHistory preserves native order and never returns a partial or ambiguous list.
func (c *Client) BtwHistory(ctx context.Context) ([]BtwRecord, error) {
	var data struct {
		Records []BtwRecord `json:"records"`
	}
	if err := c.callBtw(ctx, "get_btw_history", "", nil, &data); err != nil {
		return nil, err
	}
	if data.Records == nil {
		return nil, errProtocol
	}
	seen := make(map[string]bool, len(data.Records))
	running := false
	for _, record := range data.Records {
		if seen[record.ID] {
			return nil, errProtocol
		}
		seen[record.ID] = true
		if record.Latest().Status == "running" {
			if running {
				return nil, errProtocol
			}
			running = true
		}
	}
	return data.Records, nil
}
