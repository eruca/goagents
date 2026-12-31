package agentadapter

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/eruca/goagents/contextkit"
	"github.com/eruca/goagents/contextkit/window"
	"github.com/eruca/goagents/goagent/agentcore"
	"github.com/eruca/goagents/goagent/ports"
)

// contextWindowLLM rejects requests over its window, as a provider rejects a
// prompt that does not fit the model's context, and answers otherwise.
type contextWindowLLM struct {
	window int
	sizes  []int
}

func (m *contextWindowLLM) Chat(_ context.Context, req ports.ChatRequest) (*ports.ChatResponse, error) {
	size := requestChars(req)
	m.sizes = append(m.sizes, size)
	if size > m.window {
		return nil, fmt.Errorf("provider: %w", ports.ErrContextTooLong)
	}
	return &ports.ChatResponse{Content: "ok"}, nil
}

type sessionMemory struct {
	messages map[string][]ports.MemoryMessage
}

func (m *sessionMemory) Load(_ context.Context, session string) ([]ports.MemoryMessage, error) {
	return m.messages[session], nil
}

func (m *sessionMemory) Append(_ context.Context, session string, messages []ports.MemoryMessage) error {
	m.messages[session] = append(m.messages[session], messages...)
	return nil
}

func sessionScope(metadata map[string]any) string {
	session, _ := metadata["session"].(string)
	return session
}

// TestOverflowShrinksAndIsRemembered runs a session whose compressor budget
// is larger than the model's real window. The first overflow shrinks the
// projection and retries; later calls in the session keep under the learned
// limit instead of overflowing again.
func TestOverflowShrinksAndIsRemembered(t *testing.T) {
	llm := &contextWindowLLM{window: 1500}
	projector, err := NewProjector(Config{
		Compressor: window.New(window.Config{Budget: contextkit.Budget{MaxChars: 100000}}),
		Scope:      sessionScope,
	})
	if err != nil {
		t.Fatal(err)
	}
	memory := &sessionMemory{messages: map[string][]ports.MemoryMessage{}}
	agent, err := agentcore.NewAgent(agentcore.WithLLM(llm), agentcore.WithContextProjector(projector), agentcore.WithMemoryProvider(memory))
	if err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 12; turn++ {
		_, err := agent.Run(context.Background(), agentcore.RunRequest{
			SessionID: "a", Input: fmt.Sprintf("turn %d %s", turn, strings.Repeat("x", 200)),
			Metadata: map[string]any{"session": "a"},
		})
		if err != nil {
			t.Fatalf("turn %d: %v (sizes %v)", turn, err, llm.sizes)
		}
	}
	overflows := 0
	for _, size := range llm.sizes {
		if size > llm.window {
			overflows++
		}
	}
	if overflows == 0 || overflows > 2 {
		t.Fatalf("overflows = %d, sizes %v", overflows, llm.sizes)
	}
	if limit := projector.limit("a"); limit <= 0 || limit > llm.window {
		t.Fatalf("learned limit = %d", limit)
	}
	if projector.limit("b") != 0 {
		t.Fatal("a limit leaked to another scope")
	}

	// A projection for the session reports the limit it used.
	result, err := projector.Project(context.Background(), agentcore.ContextProjectionRequest{
		Messages: []agentcore.Message{{Role: "user", Content: "hi"}}, Metadata: map[string]any{"session": "a"},
	})
	if err != nil || result.Metadata["contextkit.overflow_limit"] != projector.limit("a") {
		t.Fatalf("metadata = %+v, %v", result.Metadata, err)
	}
}

func TestLearnedLimitsOnlyGoDownAndAreBounded(t *testing.T) {
	projector, _ := NewProjector(Config{Compressor: window.New(window.Config{})})
	projector.learnLimit("s", 1000)
	projector.learnLimit("s", 2000)
	if projector.limit("s") != 1000 {
		t.Fatalf("limit = %d", projector.limit("s"))
	}
	for i := 0; i < maxOverflowLimits+5; i++ {
		projector.learnLimit(fmt.Sprint("scope-", i), 500)
	}
	if len(projector.limits) != maxOverflowLimits || projector.limit("s") != 0 {
		t.Fatalf("limits = %d, s = %d", len(projector.limits), projector.limit("s"))
	}
}

func TestUnscopedOverflowShrinksOnlyTheRejectedRequest(t *testing.T) {
	for _, scope := range []func(map[string]any) string{nil, sessionScope} {
		projector, err := NewProjector(Config{
			Compressor: window.New(window.Config{Budget: contextkit.Budget{MaxChars: 2000}}),
			Scope:      scope,
		})
		if err != nil {
			t.Fatal(err)
		}
		state := agentcore.NewRunState(agentcore.NewRunID(), agentcore.RunRequest{})
		for range 5 {
			state.Messages = append(state.Messages,
				agentcore.Message{Role: "user", Content: strings.Repeat("中🧪", 50)},
				agentcore.Message{Role: "assistant", Content: strings.Repeat("文A", 50)})
		}
		projection := agentcore.ContextProjectionStage{Projector: projector}
		if _, err := projection.Run(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		llm := &contextWindowLLM{window: 750}
		think := agentcore.ThinkStage{LLM: llm, Projection: projection}
		if _, err := think.Run(t.Context(), state); err != nil {
			t.Fatalf("retry failed: %v, sizes %v", err, llm.sizes)
		}
		if len(llm.sizes) != 2 || llm.sizes[0] != 1000 || llm.sizes[1] > 700 || state.ContextProjection.Metadata["contextkit.overflow_limit"] != 700 {
			t.Fatalf("sizes=%v metadata=%v", llm.sizes, state.ContextProjection.Metadata)
		}
		// Reuse the exact prefix and stale metadata, as another caller might.
		other, err := projector.Project(t.Context(), agentcore.ContextProjectionRequest{
			Messages: state.Messages, Metadata: state.ContextProjection.Metadata,
		})
		if err != nil {
			t.Fatal(err)
		}
		if projector.limit("") != 0 || other.Metadata["contextkit.dropped"] != 0 || other.Metadata["contextkit.overflow_limit"] != nil || len(other.Messages) != len(state.Messages) {
			t.Fatalf("unscoped limit leaked: %+v", other.Metadata)
		}
	}
}

func TestOverflowRetainsStricterConfiguredLimits(t *testing.T) {
	for _, tc := range []struct{ chars, tokens int }{{200, 1000}, {1000, 200}} {
		projector, err := NewProjector(Config{
			Compressor: window.New(window.Config{
				Budget:      contextkit.Budget{MaxChars: tc.chars, MaxTokens: tc.tokens},
				CountTokens: func(m contextkit.Message) int { return m.CharLen() },
			}),
			UseAgentBudget: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		projection, err := projector.Project(t.Context(), agentcore.ContextProjectionRequest{
			Budget:   agentcore.Budget{MaxInputTokens: 2000},
			Overflow: &agentcore.ContextOverflow{Attempt: 1, RejectedChars: 1000},
			Messages: []agentcore.Message{
				{Role: "user", Content: strings.Repeat("x", 120)},
				{Role: "assistant", Content: strings.Repeat("y", 120)},
				{Role: "user", Content: "keep"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if projection.Metadata["contextkit.dropped"] != 2 {
			t.Fatalf("config=%+v, metadata=%v", tc, projection.Metadata)
		}
	}
}
