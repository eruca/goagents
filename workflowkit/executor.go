package workflowkit

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

type Step interface {
	Name() string
	Run(context.Context, WorkflowRun) (StepResult, error)
}

type StepResult struct {
	Status        Status
	OutputRef     string
	AgentRunID    string
	AuditRef      string
	Error         string
	ApprovalRef   string
	WaitingReason string
	Metadata      map[string]any
}

// Executor runs workflow steps in order and persists progress after each one.
// Every write is guarded: it only applies while the stored run is still
// running under the executor's lease owner, so a cancelled, failed, or
// reclaimed run returns ErrRunPreempted instead of being overwritten.
//
// With a RetryPolicy, a run claimed from a queue does not hold its worker
// during a backoff: Run returns it in StatusPending with NextAttemptAt set,
// the worker releases its lease as usual, and ClaimRunnable hands it out
// again once the retry is due.
//
// If ctx is cancelled, the executor stops without recording a terminal state;
// the caller owns finalization. Queued runs left running this way are failed
// by QueueRecoveryStore.FailExpiredRunning once their lease expires.
type Executor struct {
	store       Store
	steps       []executorStep
	stepErr     error
	retryPolicy RetryPolicy
}

type executorStep struct {
	name string
	Step
}

type Approval struct {
	// ApprovalRef, when set, must equal the run's ApprovalRef, so an approval
	// answers only the request it was issued for and cannot resolve a
	// different pending approval, such as a tool approval inside a step.
	ApprovalRef string
	AuditRef    string
	Metadata    map[string]any
}

type Option func(*Executor)

func WithRetryPolicy(policy RetryPolicy) Option {
	return func(e *Executor) {
		e.retryPolicy = policy
	}
}

func NewExecutor(store Store, steps []Step, options ...Option) *Executor {
	executor := &Executor{store: store}
	executor.steps, executor.stepErr = prepareSteps(steps)
	for _, option := range options {
		option(executor)
	}
	return executor
}

// Persisted step names identify completed steps across retries and approvals.
// Capture each name once so execution uses the same names we validated.
func prepareSteps(steps []Step) ([]executorStep, error) {
	seen := make(map[string]bool, len(steps))
	prepared := make([]executorStep, 0, len(steps))
	for i, step := range steps {
		value := reflect.ValueOf(step)
		switch value.Kind() {
		case reflect.Invalid, reflect.Ptr, reflect.Func, reflect.Map, reflect.Chan, reflect.Slice:
			if !value.IsValid() || value.IsNil() {
				return nil, fmt.Errorf("%w: step %d is nil", ErrInvalidStep, i)
			}
		}
		name := step.Name()
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("%w: step %d has no name", ErrInvalidStep, i)
		}
		if seen[name] {
			return nil, fmt.Errorf("%w: duplicate name %q", ErrInvalidStep, name)
		}
		seen[name] = true
		prepared = append(prepared, executorStep{name: name, Step: step})
	}
	return prepared, nil
}

// Run executes the stored pending run, or starts run if its ID does not exist.
func (e *Executor) Run(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	return e.run(ctx, run, false)
}

// RunNew atomically inserts a running workflow before executing any steps.
// It requires CreateStore and returns ErrRunExists even for a pending duplicate.
func (e *Executor) RunNew(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	return e.run(ctx, run, true)
}

func (e *Executor) run(ctx context.Context, run WorkflowRun, newOnly bool) (WorkflowRun, error) {
	if e.stepErr != nil {
		return run, e.stepErr
	}
	if run.Status == "" {
		run.Status = StatusPending
	}
	if run.Status != StatusPending {
		return run, InvalidTransitionError{From: run.Status, To: StatusRunning, Op: "run"}
	}
	if !newOnly && e.store != nil {
		started, err := e.start(ctx, run)
		if err == nil {
			return e.runFrom(ctx, started)
		}
		if !errors.Is(err, ErrRunNotFound) {
			return started, err
		}
	}
	creator, ok := e.store.(CreateStore)
	if newOnly && !ok {
		return run, ErrCreateStoreRequired
	}
	// A claim is valid only against an existing row. Never resurrect a
	// missing queue entry from a worker's copy.
	if run.LeaseOwner != "" && (e.store != nil || !run.LeaseUntil.After(e.now())) {
		return run, runPreemptedError(run)
	}
	if run.NextAttemptAt.After(e.now()) {
		return run, ErrNoRunnableWorkflow
	}
	run.Status = StatusRunning
	run.NextAttemptAt = time.Time{}
	if ok {
		if err := creator.Create(ctx, run); err != nil {
			return run, err
		}
	} else if e.store != nil {
		if err := e.store.Save(ctx, run); err != nil {
			return run, err
		}
	}
	return e.runFrom(ctx, run)
}

func (e *Executor) now() time.Time {
	if clock, ok := e.store.(interface{ workflowNow() time.Time }); ok {
		return clock.workflowNow()
	}
	return time.Now()
}

func (e *Executor) ownsClaim(current, expected WorkflowRun) bool {
	if current.LeaseOwner != expected.LeaseOwner {
		return false
	}
	return current.LeaseOwner == "" ||
		(current.LeaseUntil.After(e.now()) && current.UpdatedAt.Equal(expected.UpdatedAt))
}

// The caller only identifies a run and its claim. Input, progress and retry
// state come from the row locked by Update, never from the caller's snapshot.
func (e *Executor) start(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	observed := run
	started, err := e.store.Update(ctx, run.ID, func(current WorkflowRun) (WorkflowRun, error) {
		observed = current
		if current.Status != StatusPending {
			return current, InvalidTransitionError{From: current.Status, To: StatusRunning, Op: "run"}
		}
		if !e.ownsClaim(current, run) {
			return current, runPreemptedError(current)
		}
		if current.NextAttemptAt.After(e.now()) {
			return current, ErrNoRunnableWorkflow
		}
		current.Status = StatusRunning
		current.NextAttemptAt = time.Time{}
		return current, nil
	})
	if err != nil {
		return observed, err
	}
	return started, nil
}

func (e *Executor) Continue(ctx context.Context, id string) (WorkflowRun, error) {
	return e.resumeWaiting(ctx, id, "continue", func(*WorkflowRun) error { return nil })
}

func (e *Executor) Approve(ctx context.Context, id string, approval Approval) (WorkflowRun, error) {
	return e.approve(ctx, id, approval, nil)
}

// ApproveOutput binds the decision to the output the host reviewed. The
// reference and approval are checked together under the same store update.
func (e *Executor) ApproveOutput(ctx context.Context, id, outputRef string, approval Approval) (WorkflowRun, error) {
	return e.approve(ctx, id, approval, &outputRef)
}

func (e *Executor) approve(ctx context.Context, id string, approval Approval, outputRef *string) (WorkflowRun, error) {
	return e.resumeWaiting(ctx, id, "approve", func(run *WorkflowRun) error {
		if outputRef != nil && *outputRef != run.OutputRef {
			return ErrApprovalMismatch
		}
		if approval.ApprovalRef != "" && approval.ApprovalRef != run.ApprovalRef {
			return fmt.Errorf("%w: workflow %s waits on %q, approval names %q", ErrApprovalMismatch, run.ID, run.ApprovalRef, approval.ApprovalRef)
		}
		if approval.AuditRef != "" {
			run.AuditRef = approval.AuditRef
		}
		if len(approval.Metadata) > 0 {
			if run.Metadata == nil {
				run.Metadata = make(map[string]any, len(approval.Metadata))
			}
			for key, value := range approval.Metadata {
				run.Metadata[key] = value
			}
		}
		return nil
	})
}

// resumeWaiting checks and leaves waiting_approval in one store update, so
// concurrent approvals cannot both run the remaining steps. The resumed run
// executes in this call, not under the queue lease that paused it: that lease
// belongs to a worker that may be gone, and keeping it would let
// FailExpiredRunning fail the run in the middle of a step.
func (e *Executor) resumeWaiting(ctx context.Context, id string, op string, apply func(*WorkflowRun) error) (WorkflowRun, error) {
	if e.stepErr != nil {
		return WorkflowRun{}, e.stepErr
	}
	if e.store == nil {
		return WorkflowRun{}, ErrRunNotFound
	}
	var observed WorkflowRun
	run, err := e.store.Update(ctx, id, func(current WorkflowRun) (WorkflowRun, error) {
		observed = current
		if current.Status != StatusWaitingApproval {
			return current, InvalidTransitionError{From: current.Status, To: StatusRunning, Op: op}
		}
		if err := apply(&current); err != nil {
			return current, err
		}
		current.Status = StatusRunning
		current.LeaseOwner = ""
		current.LeaseUntil = time.Time{}
		return current, nil
	})
	if err != nil {
		return observed, err
	}
	return e.runFrom(ctx, run)
}

// Cancel marks a non-terminal run cancelled. An executor still running it
// stops at its next state write instead of overwriting the cancellation.
func (e *Executor) Cancel(ctx context.Context, id string, reason string) (WorkflowRun, error) {
	if e.store == nil {
		return WorkflowRun{}, ErrRunNotFound
	}
	var observed WorkflowRun
	run, err := e.store.Update(ctx, id, func(current WorkflowRun) (WorkflowRun, error) {
		observed = current
		if isTerminal(current.Status) {
			return current, InvalidTransitionError{From: current.Status, To: StatusCancelled, Op: "cancel"}
		}
		current.Status = StatusCancelled
		current.Error = reason
		current.StepRetries = 0
		current.NextAttemptAt = time.Time{}
		return current, nil
	})
	if err != nil {
		return observed, err
	}
	return run, nil
}

func (e *Executor) runFrom(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	last := len(e.steps) - 1
	for last >= 0 && stepCompleted(run, e.steps[last].name) {
		last--
	}
	for i, step := range e.steps {
		if stepCompleted(run, step.name) {
			continue
		}
		run.CurrentStep = step.name
		if err := e.save(ctx, &run); err != nil {
			return run, err
		}
		result, yielded, err := e.runStepWithRetry(ctx, step, &run)
		if yielded {
			return run, nil
		}
		if err != nil {
			if errors.Is(err, ErrRunPreempted) {
				return run, err
			}
			// Failed steps may still return diagnostic references such as an
			// AgentRunID. Preserve them before persisting the terminal failure.
			applyStepResult(&run, result)
			run.Status = StatusFailed
			run.Error = err.Error()
			// After cancellation the caller owns finalization, so a save
			// rejected by the cancelled context is expected and not reported.
			if saveErr := e.save(ctx, &run); saveErr != nil && ctx.Err() == nil {
				return run, errors.Join(err, saveErr)
			}
			return run, err
		}
		applyStepResult(&run, result)
		if !isFailedOrCancelled(run.Status) {
			markStepCompleted(&run, step.name)
		}
		if i == last && run.Status == StatusRunning {
			run.Status = StatusSucceeded
		}
		if err := e.save(ctx, &run); err != nil {
			return run, err
		}
		if isTerminalOrWaiting(run.Status) {
			return run, nil
		}
	}

	run.Status = StatusSucceeded
	if err := e.save(ctx, &run); err != nil {
		return run, err
	}
	return run, nil
}

// runStepWithRetry runs step until it succeeds, fails permanently, or uses up
// the retry budget. Before a backed-off retry, a run claimed from a queue (it
// has a lease owner) yields instead of sleeping: it goes back to pending with
// NextAttemptAt set and yielded is true, so the worker can release its lease
// and serve other runs until the retry is due. Unleased runs wait in-process.
func (e *Executor) runStepWithRetry(ctx context.Context, step executorStep, run *WorkflowRun) (result StepResult, yielded bool, err error) {
	maxAttempts := max(e.retryPolicy.MaxAttempts, 1)
	for {
		recordStepAttempt(run, step.name)
		run.NextAttemptAt = time.Time{}
		record := StepRecord{
			Name:      step.name,
			Status:    StatusRunning,
			Attempt:   run.StepAttempts[step.name],
			StartedAt: time.Now(),
		}
		if err := e.save(ctx, run); err != nil {
			return StepResult{}, false, err
		}
		result, err := step.Run(ctx, cloneRun(*run))
		if err == nil {
			err = validateStepResult(result)
		}
		if err == nil {
			finishStepRecord(&record, result, "")
			run.StepRecords = append(run.StepRecords, record)
			run.StepRetries = 0
			// runFrom commits this record together with the output, completion
			// marker and next state, including a wait for approval.
			return result, false, nil
		}
		failedResult := result
		failedResult.Status = StatusFailed
		failedResult.Error = err.Error()
		finishStepRecord(&record, failedResult, err.Error())
		run.StepRecords = append(run.StepRecords, record)

		retryable := IsTransient(err) && !errors.Is(err, ErrInvalidStatus) && run.StepRetries+1 < maxAttempts
		if !retryable {
			run.StepRetries = 0
			if err := e.save(ctx, run); err != nil {
				return StepResult{}, false, err
			}
			return failedResult, false, err
		}
		run.StepRetries++
		delay := e.retryPolicy.Backoff(run.StepRetries)
		if run.LeaseOwner != "" && delay > 0 {
			run.Status = StatusPending
			run.NextAttemptAt = e.now().Add(delay)
			if err := e.save(ctx, run); err != nil {
				return StepResult{}, false, err
			}
			return StepResult{}, true, nil
		}
		if err := e.save(ctx, run); err != nil {
			return StepResult{}, false, err
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return StepResult{}, false, ctx.Err()
			case <-timer.C:
			}
		}
	}
}

func finishStepRecord(record *StepRecord, result StepResult, err string) {
	status := result.Status
	if status == "" {
		status = StatusSucceeded
	}
	record.Status = status
	record.OutputRef = result.OutputRef
	record.AgentRunID = result.AgentRunID
	record.AuditRef = result.AuditRef
	record.ApprovalRef = result.ApprovalRef
	record.WaitingReason = result.WaitingReason
	record.Metadata = cloneMetadata(result.Metadata)
	record.Error = result.Error
	if err != "" {
		record.Status = StatusFailed
		record.Error = err
	}
	record.EndedAt = time.Now()
}

func validateStepResult(result StepResult) error {
	if result.Status == "" {
		return nil
	}
	if !result.Status.IsValid() || result.Status == StatusPending {
		return InvalidStatusError{Status: result.Status, Field: "step result"}
	}
	return nil
}

// save checks the current claim while holding the row lock. Keep the latest
// heartbeat and use this write's revision for the next guarded update.
func (e *Executor) save(ctx context.Context, run *WorkflowRun) error {
	if e.store == nil {
		return nil
	}
	updated, err := e.store.Update(ctx, run.ID, func(current WorkflowRun) (WorkflowRun, error) {
		if current.Status != StatusRunning || !e.ownsClaim(current, *run) {
			return current, runPreemptedError(current)
		}
		next := *run
		next.LeaseUntil = current.LeaseUntil
		next.CreatedAt = current.CreatedAt
		return next, nil
	})
	if err != nil {
		return err
	}
	run.CreatedAt = updated.CreatedAt
	run.UpdatedAt = updated.UpdatedAt
	run.LeaseUntil = updated.LeaseUntil
	return nil
}

func applyStepResult(run *WorkflowRun, result StepResult) {
	if result.Status != "" {
		run.Status = result.Status
	}
	if result.OutputRef != "" {
		run.OutputRef = result.OutputRef
	}
	if result.AgentRunID != "" {
		run.AgentRunID = result.AgentRunID
	}
	if result.AuditRef != "" {
		run.AuditRef = result.AuditRef
	}
	if result.Error != "" {
		run.Error = result.Error
	}
	if result.ApprovalRef != "" {
		run.ApprovalRef = result.ApprovalRef
	}
	if result.WaitingReason != "" {
		run.WaitingReason = result.WaitingReason
	}
	if len(result.Metadata) > 0 {
		if run.Metadata == nil {
			run.Metadata = make(map[string]any, len(result.Metadata))
		}
		for key, value := range result.Metadata {
			run.Metadata[key] = value
		}
	}
}

func isTerminalOrWaiting(status Status) bool {
	switch status {
	case StatusWaitingApproval, StatusSucceeded, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

func isTerminal(status Status) bool {
	switch status {
	case StatusSucceeded, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

func isFailedOrCancelled(status Status) bool {
	return status == StatusFailed || status == StatusCancelled
}

func stepCompleted(run WorkflowRun, name string) bool {
	for _, completed := range run.CompletedSteps {
		if completed == name {
			return true
		}
	}
	return false
}

func markStepCompleted(run *WorkflowRun, name string) {
	if stepCompleted(*run, name) {
		return
	}
	run.CompletedSteps = append(run.CompletedSteps, name)
}

func recordStepAttempt(run *WorkflowRun, name string) {
	if run.StepAttempts == nil {
		run.StepAttempts = make(map[string]int)
	}
	run.StepAttempts[name]++
}
