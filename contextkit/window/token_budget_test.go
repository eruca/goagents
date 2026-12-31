package window

import (
	"testing"

	"github.com/eruca/goagents/contextkit"
)

// Some callers supply a table of metered messages and generate their
// summaries outside that budget. Preserve the whole tail they paid for.
func TestUnmeteredSummaryDoesNotConsumeTailBudget(t *testing.T) {
	var messages []contextkit.Message
	for _, id := range []string{"old", "middle", "latest"} {
		messages = append(messages,
			contextkit.Message{Role: contextkit.RoleUser, ID: id},
			contextkit.Message{Role: contextkit.RoleAssistant, ID: id + "-reply"},
		)
	}
	for _, tc := range []struct {
		name    string
		reserve int
		target  float64
		want    int
	}{
		{"full tail", 0, 0, 4},
		{"explicit reserve", 2, 0, 2},
		{"explicit target", 0, .5, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakeSummarizer{}
			c := New(Config{
				Profile: contextkit.ProfileDeep, MinRecent: 2, Summarizer: s,
				Budget:         contextkit.Budget{MaxTokens: 8},
				SummaryReserve: contextkit.Budget{MaxTokens: tc.reserve},
				CompactTarget:  tc.target,
				CountTokens: func(m contextkit.Message) int {
					if m.ID == "" {
						return 0
					}
					return 2
				},
			})
			got, err := c.Compress(t.Context(), contextkit.Request{Messages: messages})
			if err != nil {
				t.Fatal(err)
			}
			if len(s.requests) != 1 || len(s.requests[0].Recent) != tc.want || got.OverBudget || got.Dropped != len(messages)-tc.want {
				t.Fatalf("dropped %d, over budget %v, requests %+v", got.Dropped, got.OverBudget, s.requests)
			}
		})
	}
}
