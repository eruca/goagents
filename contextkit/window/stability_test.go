package window

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/eruca/goagents/contextkit"
	"github.com/eruca/goagents/contextkit/archive"
)

func TestTruncationStopsWhenTheMarkerCannotShrink(t *testing.T) {
	messages := agentRun(1, 200)
	// These fields will reach the marker's minimum size at different times.
	messages[1].Reasoning = strings.Repeat("中", 86)
	calls := 0
	c := New(Config{Budget: contextkit.Budget{MaxChars: 80, MaxTokens: 1000}, CountTokens: func(contextkit.Message) int {
		calls++
		if calls > 100 {
			t.Fatal("truncation did not make progress")
		}
		return 1
	}})
	res, err := c.Compress(t.Context(), contextkit.Request{Messages: messages})
	if err != nil || !res.OverBudget || len(res.Cleared) != 2 {
		t.Fatalf("unreachable budget: result=%+v err=%v", res, err)
	}
	if res.Messages[0].Content != messages[0].Content || res.Messages[1].Reasoning == messages[1].Reasoning {
		t.Fatal("should exhaust each reducible field, preserving the user message")
	}
}

func TestCancellationDuringTruncation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := New(Config{Budget: contextkit.Budget{MaxChars: 500, MaxTokens: 1000}, CountTokens: func(msg contextkit.Message) int {
		if msg.Metadata[truncatedKey] == true {
			cancel()
		}
		return 1
	}})
	got, err := c.Compress(ctx, contextkit.Request{Messages: agentRun(1, 2000)})
	if got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got result=%v error=%v, want cancellation", got != nil, err)
	}
}

func TestCancellationStopsTokenCounting(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	c := New(Config{Budget: contextkit.Budget{MaxTokens: 10}, CountTokens: func(contextkit.Message) int {
		calls++
		cancel()
		return 1
	}})
	got, err := c.Compress(ctx, contextkit.Request{Messages: turns(100)})
	if got != nil || !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("result=%v error=%v calls=%d, want cancellation on the first count", got != nil, err, calls)
	}
}

func TestLastResortArchivesToolAndReasoning(t *testing.T) {
	ctx := contextkit.WithArchiveScope(t.Context(), "last-resort")
	store := archive.New(archive.Config{})
	messages := agentRun(1, 2400)
	messages[2].Content += " sentinel"
	c := New(Config{Budget: contextkit.Budget{MaxChars: 280}, Offload: store})
	got, err := c.Compress(ctx, contextkit.Request{Messages: messages})
	if err != nil || got.OverBudget || len(got.Cleared) != 2 {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	for _, index := range []int{1, 2} {
		msg := got.Messages[index]
		full, err := store.Read(ctx, msg.Ref)
		if err != nil || full.Content != messages[index].Content || full.Reasoning != messages[index].Reasoning {
			t.Fatalf("message %d: original not archived under %q, err=%v", index, msg.Ref, err)
		}
		if msg.Role == contextkit.RoleTool && !strings.Contains(msg.Content, "ref="+msg.Ref+"\n") {
			t.Fatalf("reference not visible: %q", msg.Content)
		}
		if messages[index].Ref != "" {
			t.Fatal("compression modified the source")
		}
	}
	hits, err := store.Search(ctx, "sentinel", 3)
	if err != nil || len(hits) != 1 || hits[0].Message.Content != messages[2].Content {
		t.Fatalf("search for omitted text: hits=%d err=%v", len(hits), err)
	}
}

type failingOffload struct{ err error }

func (f failingOffload) Offload(context.Context, contextkit.Message) (string, error) {
	return "", f.err
}

func TestOffloadFailureIsVisibleAndCancellationPropagates(t *testing.T) {
	for _, test := range []struct {
		name     string
		cfg      Config
		messages []contextkit.Message
	}{
		{"tool budget", Config{MaxToolChars: 50}, agentRun(1, 1000)},
		{"reasoning", Config{Budget: contextkit.Budget{MaxChars: charCost(agentRun(2, 100)) - 100}}, agentRun(2, 100)},
		{"clear tool", Config{Budget: contextkit.Budget{MaxChars: 2000}, KeepRecentReasoning: -1, KeepRecentToolResults: 1}, agentRun(2, 1000)},
		{"window", Config{Budget: contextkit.Budget{MaxChars: 200}}, turns(4)},
		{"truncate", Config{Budget: contextkit.Budget{MaxChars: 500}}, agentRun(1, 1000)},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.cfg.Offload = failingOffload{errors.New("private storage detail")}
			got, err := New(test.cfg).Compress(t.Context(), contextkit.Request{Messages: test.messages})
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := got.Metadata["contextkit.offload_failures"].(int); n <= 0 {
				t.Fatalf("offload fallback not reported: metadata=%v steps=%v", got.Metadata, got.Applied)
			}
			test.cfg.Offload = failingOffload{context.Canceled}
			if _, err := New(test.cfg).Compress(t.Context(), contextkit.Request{Messages: test.messages}); !errors.Is(err, context.Canceled) {
				t.Fatalf("got error %v, want cancellation", err)
			}
		})
	}
}

func TestRestorePinnedRequestAcrossCollapses(t *testing.T) {
	c := New(Config{Budget: contextkit.Budget{MaxChars: 250}, Profile: contextkit.ProfileDeep})
	first := agentRun(1, 500)
	first[0].Images = []contextkit.Image{{ID: "request-image"}}
	next := agentRun(2, 500)[3:]
	rounds := [][]contextkit.Message{
		append(first, contextkit.Message{ID: "out", Role: contextkit.RoleAssistant, Content: "ok"}),
		append(next, contextkit.Message{ID: "done", Role: contextkit.RoleAssistant, Content: "done"}),
		{{ID: "next", Role: contextkit.RoleUser, Content: strings.Repeat("新", 210)}},
	}
	var all []contextkit.Collapse
	var messages, history []contextkit.Message
	for i, added := range rounds {
		history = append(history, added...)
		messages = append(messages, added...)
		got, err := c.Compress(t.Context(), contextkit.Request{Messages: messages})
		if err != nil || len(got.Collapses) != 1 {
			t.Fatalf("round %d: result=%+v err=%v", i, got, err)
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		var stored contextkit.Result
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		messages = stored.Messages
		all = append(all, stored.Collapses...)
		// Compare the complete projected messages, including the request's
		// images, the call IDs, and the corresponding tool results.
		want, err := New(Config{}).Compress(t.Context(), contextkit.Request{Messages: history})
		if err != nil {
			t.Fatal(err)
		}
		restored := contextkit.RestoreProjection(messages, all)
		actual, err := json.Marshal(restored)
		if err != nil {
			t.Fatal(err)
		}
		expected, err := json.Marshal(want.Messages)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(actual, expected) {
			t.Fatalf("round %d: restored %s, want %s with original contents", i, ids(restored), ids(want.Messages))
		}
	}
}

func TestReadBackIsNotShortenedOrOffloadedAgain(t *testing.T) {
	messages := agentRun(1, 600)
	messages[1].Reasoning = ""
	messages[2].Metadata = map[string]any{ReadBackKey: true}
	store := &recordingOffload{}
	got, err := New(Config{MaxToolChars: 20, Budget: contextkit.Budget{MaxChars: 100}, Offload: store}).Compress(t.Context(), contextkit.Request{Messages: messages})
	if err != nil || !got.OverBudget || len(store.stored) != 0 || !strings.HasSuffix(got.Messages[2].Content, messages[2].Content) {
		t.Fatalf("read back: result=%+v err=%v", got, err)
	}
}

func TestWindowTokenCountingScalesWithMessages(t *testing.T) {
	for _, messages := range [][]contextkit.Message{turns(256), agentRun(256, 200)} {
		calls := 0
		c := New(Config{Budget: contextkit.Budget{MaxTokens: len(messages) / 2}, CountTokens: func(contextkit.Message) int { calls++; return 1 }})
		got, err := c.Compress(t.Context(), contextkit.Request{Messages: messages})
		if err != nil || got.OverBudget || got.Dropped == 0 || len(got.Messages) > len(messages)/2 {
			t.Fatalf("invalid window: result=%+v err=%v", got, err)
		}
		if calls > 10*len(messages) {
			t.Fatalf("%d token counter calls for %d messages", calls, len(messages))
		}
	}
}

func TestCatalogAttachesReusedIDToEachCall(t *testing.T) {
	index := newCatalogIndex(nil, []contextkit.Message{
		{Role: contextkit.RoleAssistant, ToolCalls: []contextkit.ToolCall{{ID: "1", Name: "first"}}},
		{Role: contextkit.RoleTool, ToolCallID: "1", Content: "a", Ref: "refA"},
		{Role: contextkit.RoleAssistant, ToolCalls: []contextkit.ToolCall{{ID: "1", Name: "second"}}},
		{Role: contextkit.RoleTool, ToolCallID: "1", Content: "bb", Ref: "refB"},
	}, false)
	for _, n := range []int{3, 4} {
		got := index.render(n, 12, func(string) bool { return true })
		if !strings.Contains(got, "first → 1 chars ref=refA") || strings.Contains(got, "second → 2 chars ref=refB") != (n == 4) || strings.Count(got, "ref=refA") != 1 {
			t.Fatalf("prefix %d mismatched tool results: %s", n, got)
		}
	}
}
