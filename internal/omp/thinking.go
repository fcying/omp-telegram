package omp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const maxThinkingOutput = 4096

// ThinkingSnapshot projects get_state without retaining the list of choices.
// Only the picker needs to decode and validate individual levels.
type ThinkingSnapshot struct {
	Thinking ThinkingSelector    `json:"configuredThinkingLevel"`
	NoLevels emptyThinkingLevels `json:"thinkingLevels"`
}

type emptyThinkingLevels bool

func (e *emptyThinkingLevels) UnmarshalJSON(raw []byte) error {
	// encoding/json supplies a complete value. Neither null nor a missing
	// field establishes that the model has no adjustable level.
	*e = raw[0] == '[' && len(bytes.TrimSpace(raw[1:len(raw)-1])) == 0
	return nil
}

// ThinkingSelector ignores selectors retained across a switch to a model
// with no dial. This is a known empty setting, not a failed or legacy read.
func (s ThinkingSnapshot) ThinkingSelector() ThinkingSelector {
	if s.NoLevels {
		return ThinkingSelector{present: true}
	}
	return s.Thinking
}

// ThinkingSelector represents configured effort, never effective thinkingLevel.
// A malformed value must not leak through display state or trigger /effort.
type ThinkingSelector struct {
	present bool
	invalid bool
	level   string
}

func (s *ThinkingSelector) UnmarshalJSON(raw []byte) error {
	*s = ThinkingSelector{present: true}
	var level string
	if raw[0] == '"' && json.Unmarshal(raw, &level) == nil && ValidThinkingSelector(level) {
		s.level = level
	} else {
		s.invalid = true
	}
	return nil
}

func (s ThinkingSelector) Invalid() bool { return s.invalid }

// Or uses the actor's cached configuration on older runtimes. Status reads
// may run during a prompt and must never issue /effort themselves.
func (s ThinkingSelector) Or(fallback string) string {
	if s.present {
		return s.level
	}
	return fallback
}

// ResolveThinking is for startup and exclusive model/effort operations only.
func (c *Client) ResolveThinking(ctx context.Context, s ThinkingSelector) (string, error) {
	if !s.present {
		return c.ConfiguredThinking(ctx)
	}
	if s.Invalid() {
		return "", errors.New("omp: invalid configured thinking selector")
	}
	return s.level, nil
}

// ConfiguredThinking queries the native local /effort command, preserving auto
// rather than reporting its effective thinking level. Model defaults and models
// without an adjustable thinking level return an empty selector without error.
// Callers must exclude prompts and model/thinking mutations until it completes.
// Invalid or missing output after a confirmed local acknowledgment leaves later
// metadata queries usable. Uncertain submission or a missing local acknowledgment
// disables metadata queries and stops the client; explicit RPC rejection does neither.
func (c *Client) ConfiguredThinking(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.mu.Lock()
	if c.metadataBusy || c.metadataUnavailable {
		c.mu.Unlock()
		return "", errors.New("omp: configured thinking query unavailable")
	}
	query := &metadataQuery{thinking: true, output: make(chan string, 1)}
	c.metadataBusy = true
	c.metadata = query
	c.mu.Unlock()
	completed, local := false, false
	defer func() {
		c.mu.Lock()
		c.metadata = nil
		c.metadataBusy = false
		if !completed && !local {
			c.metadataUnavailable = true
		}
		c.mu.Unlock()
		if !completed && !local {
			c.fail(errors.New("omp: configured thinking command failed; execution state uncertain"))
		}
	}()
	raw, err := c.Call(ctx, "prompt", map[string]any{"message": "/effort"})
	if err != nil {
		// An explicit RPC rejection is not an uncertain submission.
		if ClassifyError(err) == "rejected" {
			completed = true
		}
		return "", err
	}
	var ack struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	if json.Unmarshal(raw, &ack) != nil || ack.AgentInvoked == nil || *ack.AgentInvoked {
		return "", errors.New("omp: configured thinking command was not local")
	}
	local = true
	// Native command_output precedes its acknowledgment. Waiting for a missing
	// output could consume an unrelated command's later response.
	var text string
	select {
	case text = <-query.output:
	default:
		return "", errors.New("omp: configured thinking output missing")
	}
	selector, ok := parseThinkingOutput(text)
	if !ok {
		return "", errors.New("omp: invalid configured thinking output")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	completed = true
	return selector, nil
}

// ValidThinkingSelector recognizes native effort selectors, not CLI aliases or
// the configuration-only "inherit". The active model may offer only a subset.
func ValidThinkingSelector(selector string) bool {
	switch selector {
	case "off", "minimal", "low", "medium", "high", "xhigh", "max", "persistent", "auto":
		return true
	default:
		return false
	}
}

// ValidThinkingSelectors checks a native selector list without reordering it.
// An empty list is valid for a model without an adjustable effort.
func ValidThinkingSelectors(choices []string) bool {
	for i, choice := range choices {
		if !ValidThinkingSelector(choice) || slices.Contains(choices[:i], choice) {
			return false
		}
	}
	return true
}

func noThinkingOutput(text string) bool {
	identity, ok := strings.CutSuffix(text, " has no adjustable thinking level.")
	if !ok {
		return false
	}
	if identity == "The current model" {
		return true
	}
	provider, id, ok := strings.Cut(identity, "/")
	return ok && validModelText(provider) && validModelText(id)
}

func parseThinkingOutput(text string) (string, bool) {
	if len(text) > maxThinkingOutput || strings.ContainsAny(text, "\r\x00") {
		return "", false
	}
	if noThinkingOutput(text) {
		return "", true
	}
	first, available, ok := strings.Cut(text, "\nAvailable: ")
	if !ok || !strings.HasPrefix(first, "Thinking: ") {
		return "", false
	}
	selector := strings.TrimPrefix(first, "Thinking: ")
	if selector != "model default" && !ValidThinkingSelector(selector) {
		return "", false
	}
	if !ValidThinkingSelectors(strings.Split(available, ", ")) {
		return "", false
	}
	if selector == "model default" {
		return "", true
	}
	return selector, true
}
