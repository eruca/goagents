package workflowkit

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type storeWithoutCreate struct{ Store }

func TestExecutorRunNewRequiresAtomicCreate(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	var calls int
	step := stepFunc{name: "effect", run: func(ctx context.Context, run WorkflowRun) (StepResult, error) {
		calls++
		stored, err := store.Get(ctx, run.ID)
		if err != nil || stored.Status != StatusRunning || stored.InputRef != "accepted" {
			t.Fatalf("step ran before create: %+v, %v", stored, err)
		}
		return StepResult{}, nil
	}}
	for _, unavailable := range []Store{nil, storeWithoutCreate{store}} {
		_, err := NewExecutor(unavailable, []Step{step}).RunNew(ctx, WorkflowRun{ID: "new"})
		if !errors.Is(err, ErrCreateStoreRequired) || calls != 0 {
			t.Fatalf("RunNew without CreateStore: err=%v calls=%d", err, calls)
		}
	}
	executor := NewExecutor(store, []Step{step})
	if _, err := executor.RunNew(ctx, WorkflowRun{ID: "new", InputRef: "accepted"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, WorkflowRun{ID: "queued", Status: StatusPending, InputRef: "original"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"queued", "new"} {
		before, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := executor.RunNew(ctx, WorkflowRun{ID: id, InputRef: "replacement"}); !errors.Is(err, ErrRunExists) {
			t.Fatalf("second create %s: %v", id, err)
		}
		after, err := store.Get(ctx, id)
		if err != nil || !reflect.DeepEqual(before, after) || calls != 1 {
			t.Fatalf("existing %s changed or executed: %+v, %v, calls=%d", id, after, err, calls)
		}
	}
}

func TestExecutorValidatesStepsBeforeAnyTransition(t *testing.T) {
	ctx := t.Context()
	for name, steps := range map[string][]Step{
		"nil":       {nil},
		"typed nil": {(*stepFunc)(nil)},
		"empty":     {stepFunc{}},
		"blank":     {stepFunc{name: " \t"}},
		"duplicate": {stepFunc{name: "x"}, stepFunc{name: "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewMemoryStore()
			executor := NewExecutor(store, steps)
			for _, start := range []func(context.Context, WorkflowRun) (WorkflowRun, error){executor.Run, executor.RunNew} {
				if _, err := start(ctx, WorkflowRun{ID: "new"}); !errors.Is(err, ErrInvalidStep) {
					t.Fatalf("invalid steps: %v", err)
				}
				if _, err := store.Get(ctx, "new"); !errors.Is(err, ErrRunNotFound) {
					t.Fatalf("invalid definition created a run: %v", err)
				}
			}
			if err := store.Create(ctx, WorkflowRun{ID: "waiting", Status: StatusWaitingApproval}); err != nil {
				t.Fatal(err)
			}
			before, err := store.Get(ctx, "waiting")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := executor.Continue(ctx, before.ID); !errors.Is(err, ErrInvalidStep) {
				t.Fatalf("Continue: %v", err)
			}
			if _, err := executor.Approve(ctx, before.ID, Approval{AuditRef: "new"}); !errors.Is(err, ErrInvalidStep) {
				t.Fatalf("Approve: %v", err)
			}
			after, err := store.Get(ctx, before.ID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("invalid definition changed a waiting run: %+v, %v", after, err)
			}
		})
	}
}

func TestExecutorStartsFromStoredProgressOnlyWhenDue(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	now := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	saved := WorkflowRun{
		ID:             "scheduled",
		Status:         StatusPending,
		InputRef:       "accepted",
		CompletedSteps: []string{"prepare"},
		StepRecords:    []StepRecord{{Name: "prepare", Status: StatusSucceeded}},
		StepAttempts:   map[string]int{"send": 2},
		NextAttemptAt:  now.Add(time.Minute),
		StepRetries:    2,
		Metadata:       map[string]any{"tenant": "original"},
	}
	if err := store.Create(ctx, saved); err != nil {
		t.Fatal(err)
	}
	executor := NewExecutor(store, []Step{
		stepFunc{name: "prepare", run: func(context.Context, WorkflowRun) (StepResult, error) {
			t.Fatal("completed step ran again")
			return StepResult{}, nil
		}},
		stepFunc{name: "send", run: func(_ context.Context, run WorkflowRun) (StepResult, error) {
			if run.InputRef != "accepted" || run.Metadata["tenant"] != "original" || len(run.StepRecords) != 1 ||
				run.StepRetries != 2 || run.StepAttempts["send"] != 3 || !run.NextAttemptAt.IsZero() {
				t.Fatalf("lost stored progress: %+v", run)
			}
			return StepResult{}, nil
		}},
	})
	stale := WorkflowRun{ID: saved.ID, InputRef: "stale"}
	before, err := store.Get(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Run(ctx, stale); !errors.Is(err, ErrNoRunnableWorkflow) {
		t.Fatalf("early Run: %v", err)
	}
	after, err := store.Get(ctx, saved.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("early Run changed progress: %+v, %v", after, err)
	}
	now = saved.NextAttemptAt
	if run, err := executor.Run(ctx, stale); err != nil || run.Status != StatusSucceeded || len(run.StepRecords) != 2 {
		t.Fatalf("due Run: %+v, %v", run, err)
	}
}

func TestExecutorRejectsExpiredLeaseAtStartAndCommit(t *testing.T) {
	for phase, atStart := range map[string]bool{"start": true, "commit": false} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			store := NewMemoryStore()
			now := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
			store.now = func() time.Time { return now }
			claimed := claimedRun(t, store, "lease")
			if atStart {
				now = claimed.LeaseUntil
			}
			step := stepFunc{name: "work", run: func(ctx context.Context, run WorkflowRun) (StepResult, error) {
				if atStart {
					t.Fatal("expired lease ran a step")
				}
				now = claimed.LeaseUntil
				return StepResult{OutputRef: "too late"}, nil
			}}
			if _, err := NewExecutor(store, []Step{step}).Run(ctx, claimed); !errors.Is(err, ErrRunPreempted) {
				t.Fatalf("Run: %v", err)
			}
			stored, err := store.Get(ctx, claimed.ID)
			if err != nil || stored.OutputRef != "" || len(stored.CompletedSteps) != 0 || len(stored.StepRecords) != 0 {
				t.Fatalf("expired write: %+v, %v", stored, err)
			}
			if atStart {
				if !reflect.DeepEqual(stored, claimed) {
					t.Fatalf("start changed pending run: %+v", stored)
				}
			} else if failed, err := store.FailExpiredRunning(ctx, "expired"); err != nil || len(failed) != 1 {
				t.Fatalf("recovery: %+v, %v", failed, err)
			}
		})
	}
}

func TestExecutorOldWorkerCannotCommitAfterSameOwnerReclaims(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	// Every update happens in the same clock tick. Even the replacement's
	// lease deadline is identical to the first worker's.
	store.now = func() time.Time { return time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC) }
	claim := claimedRun(t, store, "reclaimed")
	step := stepFunc{name: "work", run: func(ctx context.Context, run WorkflowRun) (StepResult, error) {
		if _, err := store.ReleaseLease(ctx, run.ID, run.LeaseOwner); err != nil {
			t.Fatal(err)
		}
		if failed, err := store.FailExpiredRunning(ctx, "expired"); err != nil || len(failed) != 1 {
			t.Fatalf("recovery: %+v, %v", failed, err)
		}
		if _, err := store.Update(ctx, run.ID, func(current WorkflowRun) (WorkflowRun, error) {
			current.Status = StatusPending
			return current, nil
		}); err != nil {
			t.Fatal(err)
		}
		fresh, err := store.ClaimRunnable(ctx, run.LeaseOwner, time.Minute)
		if err != nil || !fresh.LeaseUntil.Equal(run.LeaseUntil) {
			t.Fatalf("replacement claim: %+v, %v", fresh, err)
		}
		if _, err := NewExecutor(store, nil).start(ctx, fresh); err != nil {
			t.Fatal(err)
		}
		return StepResult{OutputRef: "obsolete"}, nil
	}}
	if _, err := NewExecutor(store, []Step{step}).Run(ctx, claim); !errors.Is(err, ErrRunPreempted) {
		t.Fatalf("old worker: %v", err)
	}
	stored, err := store.Get(ctx, claim.ID)
	if err != nil || stored.Status != StatusRunning || len(stored.StepRecords) != 0 || stored.OutputRef != "" {
		t.Fatalf("old worker changed replacement: %+v, %v", stored, err)
	}
}

type stepCommitStore struct {
	Store
	failure error
	before  bool
}

func (s stepCommitStore) Update(ctx context.Context, id string, mutate func(WorkflowRun) (WorkflowRun, error)) (WorkflowRun, error) {
	updated, err := s.Store.Update(ctx, id, func(run WorkflowRun) (WorkflowRun, error) {
		next, err := mutate(run)
		if err == nil && s.before && len(next.StepRecords) > 0 {
			return run, s.failure
		}
		return next, err
	})
	if err == nil && len(updated.StepRecords) > 0 {
		return WorkflowRun{}, s.failure
	}
	return updated, err
}

func TestExecutorStepCommitIsAtomic(t *testing.T) {
	for _, tc := range []struct {
		name         string
		before       bool
		result, want Status
	}{
		{"before commit", true, "", StatusRunning},
		{"lost success response", false, "", StatusSucceeded},
		{"lost waiting response", false, StatusWaitingApproval, StatusWaitingApproval},
		{"lost intermediate response", false, StatusRunning, StatusRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := NewMemoryStore()
			claim := claimedRun(t, store, "commit")
			failure := errors.New("injected failure")
			calls := 0
			steps := []Step{stepFunc{name: "effect", run: func(context.Context, WorkflowRun) (StepResult, error) {
				calls++
				return StepResult{Status: tc.result, OutputRef: "receipt", ApprovalRef: "review", Metadata: map[string]any{"sent": true}}, nil
			}}}
			if tc.result == StatusRunning {
				steps = append(steps, stepFunc{name: "next", run: func(context.Context, WorkflowRun) (StepResult, error) { return StepResult{}, nil }})
			}
			_, err := NewExecutor(stepCommitStore{store, failure, tc.before}, steps).Run(ctx, claim)
			if !errors.Is(err, failure) || calls != 1 {
				t.Fatalf("Run: %v calls=%d", err, calls)
			}
			stored, err := store.Get(ctx, claim.ID)
			if err != nil || stored.Status != tc.want || stored.StepAttempts["effect"] != 1 {
				t.Fatalf("stored: %+v, %v", stored, err)
			}
			if tc.before {
				if len(stored.StepRecords) != 0 || len(stored.CompletedSteps) != 0 || stored.OutputRef != "" {
					t.Fatalf("partial commit: %+v", stored)
				}
				return
			}
			if len(stored.StepRecords) != 1 || !stepCompleted(stored, "effect") || stored.OutputRef != "receipt" || stored.ApprovalRef != "review" || stored.Metadata["sent"] != true {
				t.Fatalf("incomplete commit: %+v", stored)
			}
			if tc.result == StatusRunning {
				if _, err := store.ReleaseLease(ctx, claim.ID, claim.LeaseOwner); err != nil {
					t.Fatal(err)
				}
				if failed, err := store.FailExpiredRunning(ctx, "interrupted"); err != nil || len(failed) != 1 {
					t.Fatalf("recovery: %+v, %v", failed, err)
				}
				requeued, err := store.Update(ctx, claim.ID, func(run WorkflowRun) (WorkflowRun, error) {
					run.Status = StatusPending
					return run, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if run, err := NewExecutor(store, steps).Run(ctx, requeued); err != nil || calls != 1 || run.Status != StatusSucceeded {
					t.Fatalf("resume: %+v, %v calls=%d", run, err, calls)
				}
			}
		})
	}
}
