package bridge

import (
	"encoding/json"
	"fmt"
	"strings"

	"omp-telegram/internal/i18n"
)

// Only project native counts. Labels and any future entry content are not display data.
var contextLabels = map[string]i18n.Message{
	"system-prompt":      i18n.Msg.Context.System,
	"instruction-files":  i18n.Msg.Context.Instructions,
	"skills":             i18n.Msg.Context.Skills,
	"built-in-tools":     i18n.Msg.Context.Builtin,
	"custom-tools":       i18n.Msg.Context.Custom,
	"user-messages":      i18n.Msg.Context.User,
	"assistant-messages": i18n.Msg.Context.Assistant,
	"assistant-thinking": i18n.Msg.Context.Thinking,
	"tool-calls":         i18n.Msg.Context.Calls,
	"tool-output":        i18n.Msg.Context.Output,
}

func formatContextBreakdown(language i18n.Language, raw json.RawMessage, state statusState) string {
	var data struct {
		Window     *int64 `json:"contextWindow"`
		Used       *int64 `json:"usedTokens"`
		Buffer     *int64 `json:"autoCompactBufferTokens"`
		Free       *int64 `json:"freeTokens"`
		Categories []struct {
			ID     string `json:"id"`
			Tokens *int64 `json:"tokens"`
		} `json:"categories"`
	}
	msg := i18n.Msg.Context
	fallback := func() string {
		return i18n.Text(language, msg.Title, state.contextText(language)) + "\n" + i18n.Text(language, msg.Unavailable)
	}
	err := json.Unmarshal(raw, &data)
	if err != nil || data.Window == nil || *data.Window <= 0 || data.Used == nil || *data.Used < 0 ||
		data.Buffer == nil || *data.Buffer < 0 || data.Free == nil || *data.Free < 0 || len(data.Categories) == 0 {
		return fallback()
	}
	// The native window can already be overfull. It never reports negative free space.
	remaining := max(0, *data.Window-*data.Used)
	if *data.Buffer > remaining || *data.Free != remaining-*data.Buffer {
		return fallback()
	}
	var text strings.Builder
	usage := fmt.Sprintf("%.0f%% (%s / %s)", 100*float64(*data.Used)/float64(*data.Window), statusTokens(*data.Used), statusTokens(*data.Window))
	text.WriteString(i18n.Text(language, msg.Title, usage))
	row := func(label i18n.Message, tokens int64) {
		fmt.Fprintf(&text, "\n%s: %s", i18n.Text(language, label), statusTokens(tokens))
	}
	seen := make(map[string]bool, len(contextLabels))
	unassigned, other := *data.Used, int64(0)
	for _, category := range data.Categories {
		if category.ID == "" || category.Tokens == nil || *category.Tokens < 0 || *category.Tokens > unassigned || seen[category.ID] {
			return fallback()
		}
		seen[category.ID] = true
		tokens := *category.Tokens
		unassigned -= tokens
		label, known := contextLabels[category.ID]
		if !known {
			other += tokens
			continue
		}
		if tokens > 0 {
			row(label, tokens)
		}
	}
	if unassigned != 0 {
		return fallback()
	}
	if other > 0 {
		row(msg.Other, other)
	}
	text.WriteByte('\n')
	row(msg.Buffer, *data.Buffer)
	row(msg.Free, *data.Free)
	return text.String()
}
