package omp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// SessionInfo contains only stable identity fields used for recovery and migration.
type SessionInfo struct {
	ID, File, CWD string
}

// OptionalBool accepts only JSON booleans. A present but unreadable flag is
// not evidence that the feature is disabled or unsupported.
type OptionalBool struct {
	Present bool
	Value   *bool
}

func (b *OptionalBool) UnmarshalJSON(raw []byte) error {
	*b = OptionalBool{Present: true}
	// The JSON decoder supplies one complete, validated value.
	if raw[0] == 't' || raw[0] == 'f' {
		value := raw[0] == 't'
		b.Value = &value
	}
	return nil
}

// PlanSnapshot preserves capability separately from a confirmed mode.
type PlanSnapshot struct {
	PlanModePresent bool
	PlanModeEnabled *bool
}

// StartupInfo samples mutable settings alongside the native identity.
type StartupInfo struct {
	SessionInfo
	PlanSnapshot
	Thinking ThinkingSelector
}

type metadataQuery struct {
	id        string
	modelRole bool
	thinking  bool
	output    chan string
	usage     *usageQuery
}

// SessionInfo queries the local /session command without starting an agent turn.
// Startup callers must not submit other prompts until this query completes.
// An interrupted prompt makes further metadata queries unsafe: native command
// output has no correlation ID, so late output must remain an ordinary event.
func (c *Client) SessionInfo(ctx context.Context) (SessionInfo, error) {
	startup, err := c.sessionInfo(ctx, false)
	return startup.SessionInfo, err
}

func (c *Client) StartupInfo(ctx context.Context) (StartupInfo, error) {
	return c.sessionInfo(ctx, true)
}

func (c *Client) sessionInfo(ctx context.Context, withSettings bool) (StartupInfo, error) {
	var info StartupInfo
	if err := ctx.Err(); err != nil {
		return info, err
	}
	c.mu.Lock()
	if c.metadataBusy || c.metadataUnavailable {
		c.mu.Unlock()
		return info, errors.New("omp: session metadata query unavailable")
	}
	c.metadataBusy = true
	c.mu.Unlock()
	promptStarted, completed := false, false
	defer func() {
		c.mu.Lock()
		c.metadata = nil
		c.metadataBusy = false
		if promptStarted && !completed {
			c.metadataUnavailable = true
		}
		c.mu.Unlock()
	}()
	raw, err := c.Call(ctx, "get_state", nil)
	if err != nil {
		return info, err
	}
	type identity struct {
		ID   string `json:"sessionId"`
		File string `json:"sessionFile"`
	}
	var state struct {
		identity
		ThinkingSnapshot
		PlanModeEnabled OptionalBool `json:"planModeEnabled"`
	}
	// Identity-only callers skip all settings. Startup projects only tolerant
	// setting decoders alongside the required fields in the same pass.
	var target any = &state.identity
	if withSettings {
		target = &state
	}
	err = json.Unmarshal(raw, target)
	if err != nil || state.ID == "" || strings.ContainsAny(state.ID, "\r\n\x00") || !filepath.IsAbs(state.File) {
		return info, errors.New("omp: invalid session metadata")
	}
	// New native sessions may not have a history file until their first persisted entry.
	query := &metadataQuery{id: state.ID, output: make(chan string, 1)}
	c.mu.Lock()
	c.metadata = query
	c.mu.Unlock()
	promptStarted = true
	raw, err = c.Call(ctx, "prompt", map[string]any{"message": "/session info"})
	if err != nil {
		return info, err
	}
	var ack struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	if json.Unmarshal(raw, &ack) != nil || (ack.AgentInvoked != nil && *ack.AgentInvoked) {
		return info, errors.New("omp: session metadata command was not local")
	}
	// Native command_output precedes its acknowledgment. Do not wait for or
	// drain subsequent events when that required output is missing.
	var text string
	select {
	case text = <-query.output:
	default:
		return info, errors.New("omp: session metadata output missing")
	}
	header, rest, _ := strings.Cut(text, "\n")
	// OMP 19.8.8 omits Title for unnamed sessions. Do not scan arbitrary
	// output for a later CWD: it must immediately follow the identity lines.
	if strings.HasPrefix(rest, "Title: ") {
		_, rest, _ = strings.Cut(rest, "\n")
	}
	line, _, _ := strings.Cut(rest, "\n")
	cwd, found := strings.CutPrefix(line, "CWD: ")
	if header != "Session: "+state.ID || !found || strings.ContainsAny(text, "\r\x00") {
		return info, errors.New("omp: invalid session metadata output")
	}
	if !filepath.IsAbs(cwd) {
		return info, errors.New("omp: invalid session working directory")
	}
	dir, err := os.Stat(cwd)
	if err != nil || !dir.IsDir() {
		return info, errors.New("omp: session working directory unavailable")
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	completed = true
	return StartupInfo{
		SessionInfo: SessionInfo{ID: state.ID, File: state.File, CWD: cwd},
		Thinking:    state.ThinkingSelector(),
		PlanSnapshot: PlanSnapshot{
			PlanModePresent: state.PlanModeEnabled.Present,
			PlanModeEnabled: state.PlanModeEnabled.Value,
		},
	}, nil
}

func (c *Client) captureMetadata(frame json.RawMessage) bool {
	c.mu.Lock()
	lateUsage := false
	defer func() {
		c.mu.Unlock()
		if lateUsage {
			c.fail(errors.New("omp: late private usage output; execution state uncertain"))
		}
	}()
	query := c.metadata
	if query == nil && c.usageFence == nil {
		return false
	}
	var event struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(frame, &event) != nil {
		return false
	}
	if c.usageFence != nil && matchingUsageOutput(event.Text) {
		usage := c.usageFence
		if !usage.open {
			lateUsage = true
			c.metadataUnavailable = true
		} else if usage.seen || len(event.Text) > maxUsageOutput {
			usage.invalid = true
			usage.seen = true
			usage.text = ""
		} else {
			usage.seen = true
			usage.text = event.Text
		}
		return true
	}
	if query == nil || query.usage != nil {
		return false
	}
	if query.thinking {
		if !strings.HasPrefix(event.Text, "Thinking: ") && !noThinkingOutput(event.Text) {
			return false
		}
		// Keep private query output out of the event stream, including malformed
		// or duplicate replies. Never retain an unbounded metadata payload.
		if len(event.Text) > maxThinkingOutput {
			event.Text = ""
		}
		select {
		case query.output <- event.Text:
		default:
		}
		return true
	}
	if query.modelRole {
		if _, ok := parseModelOutput(event.Text); !ok {
			return false
		}
	} else if !strings.HasPrefix(event.Text, "Session: "+query.id+"\n") {
		return false
	}
	select {
	case query.output <- event.Text:
		return true
	default:
		return false
	}
}
