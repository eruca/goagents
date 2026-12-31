package window

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/eruca/goagents/contextkit"
)

const (
	clearedKey   = "contextkit.tool_cleared"
	truncatedKey = "contextkit.truncated"
	// minTruncatedRunes is the shortest a field is cut to by the last-resort
	// step.
	minTruncatedRunes = 64
)

// clearReasoning clears the reasoning of all but the newest keep assistant
// messages that have any, and returns the originals of those it cleared.
func clearReasoning(conversation []contextkit.Message, keep int, offload offloadFunc) ([]contextkit.Message, error) {
	var withReasoning []int
	for index, msg := range conversation {
		if msg.Role == contextkit.RoleAssistant && msg.Reasoning != "" {
			withReasoning = append(withReasoning, index)
		}
	}
	var cleared []contextkit.Message
	for _, index := range withReasoning[:max(len(withReasoning)-keep, 0)] {
		ref, err := offload(index)
		if err != nil {
			return nil, err
		}
		cleared = append(cleared, cloneMessage(conversation[index]))
		conversation[index].Reasoning = ""
		conversation[index].Ref = ref
	}
	return cleared, nil
}

// clearToolResults clears tool results oldest first, all but the newest
// KeepRecentToolResults, until the conversation fits. A cleared result
// keeps its tool call ID and its reference to the full result.
func (c *Compressor) clearToolResults(conversation []contextkit.Message, offload offloadFunc, fits func(before, after contextkit.Message) bool) ([]contextkit.Message, error) {
	var results []int
	for index, msg := range conversation {
		if msg.Role == contextkit.RoleTool && msg.Metadata[clearedKey] != true && !isReadBack(msg) {
			results = append(results, index)
		}
	}
	var cleared []contextkit.Message
	for _, index := range results[:max(len(results)-c.cfg.KeepRecentToolResults, 0)] {
		ref, err := offload(index)
		if err != nil {
			return nil, err
		}
		original := conversation[index]
		cleared = append(cleared, original)
		conversation[index] = clearedToolResult(original, ref)
		if fits(original, conversation[index]) {
			break
		}
	}
	return cleared, nil
}

func clearedToolResult(msg contextkit.Message, ref string) contextkit.Message {
	chars := len([]rune(msg.Content))
	switch n := msg.Metadata["contextkit.tool_original_chars"].(type) {
	case int:
		chars = n
	case float64:
		chars = int(n)
	}
	toolName, status := msg.ToolName, msg.Status
	if toolName == "" {
		toolName = "unknown"
	}
	if status == "" {
		status = "success"
	}
	lines := []string{"tool=" + toolName, "status=" + status}
	if msg.ToolCallID != "" {
		lines = append(lines, "tool_call_id="+msg.ToolCallID)
	}
	note := fmt.Sprintf("[older result cleared: %d chars]", chars)
	if ref != "" {
		lines = append(lines, "ref="+ref)
		note = fmt.Sprintf("[older result cleared: %d chars; read ref %s to see it again]", chars, ref)
	}
	lines = append(lines, "result="+note)
	cleared := cloneMessage(msg)
	cleared.Content = strings.Join(lines, "\n")
	cleared.Ref = ref
	if cleared.Metadata == nil {
		cleared.Metadata = map[string]any{}
	}
	cleared.Metadata["contextkit.tool_projected"] = true
	cleared.Metadata[clearedKey] = true
	return cleared
}

// truncateToFit is the last resort when the kept messages alone do not fit:
// it halves the longest tool result or reasoning among them until they fit
// or nothing long is left, and returns the originals of those it shortened.
// User messages and assistant answers are never cut.
func truncateToFit(ctx context.Context, messages []contextkit.Message, offload offloadFunc, fits func(before, after contextkit.Message) bool) ([]contextkit.Message, error) {
	sizes := make([]int, len(messages))
	for i, msg := range messages {
		switch msg.Role {
		case contextkit.RoleTool:
			if !isReadBack(msg) {
				sizes[i] = utf8.RuneCountInString(msg.Content)
			}
		case contextkit.RoleAssistant:
			sizes[i] = utf8.RuneCountInString(msg.Reasoning)
		}
	}
	var originals []contextkit.Message
	touched := make([]bool, len(messages))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		index, longest := -1, minTruncatedRunes
		for i, size := range sizes {
			if size > longest {
				index, longest = i, size
			}
		}
		if index < 0 {
			break
		}
		before := messages[index]
		after := cloneMessage(before)
		if !touched[index] {
			ref, err := offload(index)
			if err != nil {
				return nil, err
			}
			after.Ref = ref
		}
		var shortened string
		if before.Role == contextkit.RoleTool {
			shortened = halve(before.Content, after.Ref)
			after.Content = shortened
		} else {
			shortened = halve(before.Reasoning, "")
			after.Reasoning = shortened
		}
		// The marker itself costs characters. Every iteration must either
		// shorten a field strictly or remove it from further consideration.
		size := utf8.RuneCountInString(shortened)
		if size >= longest {
			sizes[index] = 0
			continue
		}
		sizes[index] = size
		if !touched[index] {
			touched[index] = true
			originals = append(originals, before)
		}
		if after.Metadata == nil {
			after.Metadata = map[string]any{}
		}
		after.Metadata[truncatedKey] = true
		messages[index] = after
		if fits(before, after) {
			break
		}
	}
	return originals, nil
}

// halve keeps a tool reference visible even when repeated cuts would
// otherwise split the header. Callers check the complete rendered length.
func halve(text, ref string) string {
	minimum := minTruncatedRunes
	if ref != "" {
		header, body, ok := strings.Cut(text, "\nresult=")
		if !ok {
			header, body = "", text
		}
		if !strings.Contains(header+"\n", "\nref="+ref+"\n") {
			header += "\nref=" + ref
		}
		header += "\nresult="
		text = header + body
		minimum = max(minimum, utf8.RuneCountInString(header))
	}
	runes := []rune(text)
	keep := max(len(runes)/2, minimum)
	return string(runes[:keep]) + fmt.Sprintf("\n[truncated %d chars]", len(runes)-keep)
}

// summarizerReady reports whether this compression may call the
// Summarizer: deep mode, one is set, and it is not paused after failures.
func (c *Compressor) summarizerReady(profile contextkit.Profile) bool {
	if profile != contextkit.ProfileDeep || c.cfg.Summarizer == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.cfg.Now().Before(c.pausedUntil)
}

// recordSummarizer counts consecutive failures and pauses the Summarizer
// for SummarizerCooldown after SummarizerFailureLimit of them.
func (c *Compressor) recordSummarizer(ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.failures = 0
		return
	}
	c.failures++
	if c.failures >= c.cfg.SummarizerFailureLimit {
		c.failures = 0
		c.pausedUntil = c.cfg.Now().Add(c.cfg.SummarizerCooldown)
	}
}

// dependencyContextError preserves cancellation and deadline errors even
// when the dependency otherwise permits a fallback.
func dependencyContextError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// scale is the budget with each limit multiplied by factor, at least 1.
func (b limits) scale(factor float64) limits {
	scaled := b
	if b.MaxChars > 0 {
		scaled.MaxChars = max(int(float64(b.MaxChars)*factor), 1)
	}
	if b.MaxTokens > 0 {
		scaled.MaxTokens = max(int(float64(b.MaxTokens)*factor), 1)
	}
	return scaled
}
