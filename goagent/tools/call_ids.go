package tools

import (
	"context"
	"errors"
	"fmt"
)

// ErrDuplicateToolCallID reports ambiguous tool results within one batch.
var ErrDuplicateToolCallID = errors.New("duplicate tool call ID")

// ValidateCallIDs rejects the entire batch if a non-empty ID occurs twice.
// Providers that omit IDs still identify calls by their position.
func ValidateCallIDs(calls []Call) error {
	if len(calls) < 2 {
		return nil
	}
	seen := make(map[string]int, len(calls))
	for index, call := range calls {
		if call.ID == "" {
			continue
		}
		if first, ok := seen[call.ID]; ok {
			return fmt.Errorf("%w at indices %d and %d", ErrDuplicateToolCallID, first, index)
		}
		seen[call.ID] = index
	}
	return nil
}

type callIDKey struct{}

// CallIDFromContext returns the provider's ID for the current tool invocation,
// or "" when absent. IDs correlate one model turn. For writes that can span
// retries or model turns, use a stable business operation ID as well.
func CallIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(callIDKey{}).(string)
	return id
}
