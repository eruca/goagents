package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/eruca/goagents/goagent/ports"
	"github.com/eruca/goagents/internal/metacopy"
)

type Executor struct {
	registry interface {
		MustGet(name string) (Tool, error)
	}
}

func NewExecutor(registry interface {
	MustGet(name string) (Tool, error)
}) *Executor {
	return &Executor{registry: registry}
}

// Execute runs calls in order, grouping adjacent parallel calls. It stops at
// the first group with a failed call, so no later call runs after a failure:
// a write must not follow a step the model never saw fail. On error it
// returns the executions that completed, in call order, with the error.
func (e *Executor) Execute(ctx context.Context, calls []Call, env Env) ([]Execution, error) {
	if err := ValidateCallIDs(calls); err != nil {
		return nil, err
	}
	results := make([]Execution, len(calls))
	errs := make([]error, len(calls))
	resolved := make([]Tool, len(calls))
	for i, call := range calls {
		tool, err := e.registry.MustGet(call.Name)
		if err != nil {
			return nil, err
		}
		resolved[i] = tool
	}
	for start := 0; start < len(calls); {
		end := start + 1
		mode := executionMode(resolved[start])
		if mode == ports.ExecutionModeParallel {
			for end < len(calls) && executionMode(resolved[end]) == ports.ExecutionModeParallel {
				end++
			}
			executeParallel(ctx, calls[start:end], resolved[start:end], env, results[start:end], errs[start:end], start)
		} else {
			executeOne(ctx, calls[start], resolved[start], env, results, errs, start)
		}
		for _, err := range errs[start:end] {
			if err != nil {
				return completedExecutions(results[:end]), err
			}
		}
		start = end
	}
	return results, nil
}

func completedExecutions(results []Execution) []Execution {
	completed := make([]Execution, 0, len(results))
	for _, execution := range results {
		if execution.Result != nil {
			completed = append(completed, execution)
		}
	}
	return completed
}

func executeParallel(ctx context.Context, calls []Call, resolved []Tool, env Env, results []Execution, errs []error, offset int) {
	// Each parallel call writes to its own metadata copy; the writes are merged
	// back afterwards so tools can still report through Env.Metadata.
	original := metacopy.Clone(env.Metadata)
	copies := make([]map[string]any, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		tool := resolved[i]
		callEnv := env
		callEnv.Metadata = metacopy.Clone(env.Metadata)
		copies[i] = callEnv.Metadata
		wg.Add(1)
		go func(i int, call Call, tool Tool) {
			defer wg.Done()
			result, err := runTool(ctx, tool, call, callEnv)
			if err != nil {
				errs[i] = classifyToolError(err)
				return
			}
			results[i] = Execution{Index: offset + i, Call: call, Result: result}
		}(i, call, tool)
	}
	wg.Wait()
	mergeMetadataWrites(env.Metadata, original, copies)
}

// mergeMetadataWrites applies each copy's changes relative to original to
// shared, in call order, so a later call wins on conflicting keys.
func mergeMetadataWrites(shared, original map[string]any, copies []map[string]any) {
	if shared == nil {
		return
	}
	for _, copied := range copies {
		for key := range original {
			if _, kept := copied[key]; !kept {
				delete(shared, key)
			}
		}
		for key, value := range copied {
			if previous, existed := original[key]; !existed || !reflect.DeepEqual(previous, value) {
				shared[key] = value
			}
		}
	}
}

func executeOne(ctx context.Context, call Call, tool Tool, env Env, results []Execution, errs []error, index int) {
	result, err := runTool(ctx, tool, call, env)
	if err != nil {
		errs[index] = classifyToolError(err)
		return
	}
	results[index] = Execution{Index: index, Call: call, Result: result}
}

func runTool(ctx context.Context, tool Tool, call Call, env Env) (result *Result, err error) {
	toolCtx, cancel := toolContext(context.WithValue(ctx, callIDKey{}, call.ID), tool)
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			result = nil
			err = fmt.Errorf("%w: tool %q panicked: %v", ErrToolExecutionFailed, call.Name, recovered)
		}
	}()
	result, err = toolHandler(tool)(toolCtx, call.Input, env)
	// Only the tool's own Spec.Timeout is a tool timeout; when the run's
	// context ended, the error stays the run's.
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && errors.Is(toolCtx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", ErrToolTimeout, err)
	}
	return result, err
}

func executionMode(tool Tool) ports.ExecutionMode {
	spec := tool.Spec()
	switch spec.ExecutionMode {
	case ports.ExecutionModeParallel, ports.ExecutionModeSequential, ports.ExecutionModeExclusive:
		return spec.ExecutionMode
	}
	if spec.Permission == ports.PermissionRead {
		return ports.ExecutionModeParallel
	}
	return ports.ExecutionModeSequential
}

func toolHandler(tool Tool) Handler {
	handler := func(ctx context.Context, input json.RawMessage, env Env) (*Result, error) {
		return tool.Execute(ctx, input, env)
	}
	middlewares := []Middleware{SchemaValidator(tool.Spec().Schema)}
	if provider, ok := tool.(MiddlewareProvider); ok {
		middlewares = append(middlewares, provider.Middleware()...)
	}
	return Chain(middlewares...)(handler)
}

func toolContext(ctx context.Context, tool Tool) (context.Context, context.CancelFunc) {
	timeout := tool.Spec().Timeout
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}
