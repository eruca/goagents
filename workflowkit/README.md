# WorkflowKit

`workflowkit` is a host-side orchestration module for long-running application
flows with workflow state, approval waits, audit references, artifacts, and
external capabilities.

It is not an agent runtime. `goagent` owns a single ReAct-style agent run;
`workflowkit` owns the application lifecycle around one or more runs.

## Install

```bash
go get github.com/eruca/goagents@latest
```

Then import `github.com/eruca/goagents/workflowkit`.

## Boundary

Keep the dependency direction at the application boundary:

```text
application
  imports github.com/eruca/goagents/workflowkit
  imports github.com/eruca/goagents/goagent
  imports github.com/eruca/goagents/workflowkit/agentstep when needed
  imports capability modules such as github.com/eruca/goagents/ocrs

github.com/eruca/goagents/goagent does not import github.com/eruca/goagents/workflowkit
github.com/eruca/goagents/workflowkit does not import github.com/eruca/goagents/goagent
```

`workflowkit` currently provides:

- `WorkflowRun` and stable workflow statuses
- `Store` and `MemoryStore`
- ordered `Step` execution through `Executor`
- step progress through `CurrentStep` and `CompletedSteps`
- step history through `StepRecords`
- `Continue` for resuming a persisted run after `waiting_approval`
- `AuditRef`, `InputRef`, `OutputRef`, `AgentRunID`, and `ApprovalRef` for host-owned references
- `WorkflowQueryStore` for host-owned workflow list/query views
- `QueueStore` for worker claim proofs and `QueueLeaseStore` for host-owned lease lifecycle proofs
- lifecycle guards for `Run`, `Continue`, and `Cancel`
- explicit retry policy for transient step errors
- `sqlitestore` for SQLite-backed persistence
- `pgstore` for PostgreSQL-backed persistence shared by several replicas
- `storetest` conformance suite for Store implementations

It intentionally does not provide DAG execution, distributed worker loops, cron,
durable databases, UI, or multi-agent team orchestration.

## Creation, restart and approval

Use `Executor.RunNew` for a caller-chosen ID. It requires `CreateStore`,
returns `ErrCreateStoreRequired` for an upsert-only store and rejects an
existing ID with `ErrRunExists` before running any step. `Run` also accepts
an existing pending workflow. It uses the stored input, completed steps,
retry budget and schedule, even if the caller holds an older snapshot.
For a missing ID, `Run` retains its `Save` fallback on custom stores without
`CreateStore`. Do not use that fallback to arbitrate concurrent creation.

Use distinct, stable, nonblank step names. Invalid definitions return
`ErrInvalidStep` before execution. A successful record, result, completed
step and new status commit together. For an external write, reuse one
business operation ID across retries and reconcile its receipt before
replaying an interrupted attempt. A store transaction cannot cover that write.

Use `ApproveOutput` to check both the reviewed output reference and the
pending `ApprovalRef` in the same transaction. An output mismatch returns
`ErrApprovalMismatch` and leaves the pause intact. `Approve` remains available
when the host only needs to bind the approval request.

## Basic Workflow

```go
store := workflowkit.NewMemoryStore()
executor := workflowkit.NewExecutor(store, []workflowkit.Step{
	prepareStep{},
	finalizeStep{},
})

run, err := executor.Run(ctx, workflowkit.WorkflowRun{
	ID:       "wf-1",
	Status:   workflowkit.StatusPending,
	InputRef: "artifact:input",
})
```

Steps return `StepResult` values. An empty status continues to the next step.
Returning `waiting_approval`, `succeeded`, `failed`, or `cancelled` stops the
executor and persists the current run; `succeeded` ends the whole workflow as
succeeded, skipping the remaining steps. Returning a Go error marks the
workflow failed.

When a step returns `waiting_approval`, include host-owned references instead of
raw payloads:

```go
return workflowkit.StepResult{
	Status:        workflowkit.StatusWaitingApproval,
	ApprovalRef:   "approval:req-1",
	WaitingReason: "operator approval required",
}
```

After the host records approval, call:

```go
run, err = executor.Approve(ctx, "wf-1", workflowkit.Approval{
	AuditRef: "audit:approval-recorded",
	Metadata: map[string]any{
		"approved_by": "operator-1",
	},
})
```

`Approve` stores host-owned audit refs and bounded metadata, then continues the
workflow from the next step. Use `Continue` directly only when the host has
already updated the run itself.

## Lifecycle

Workflow status transitions are guarded:

```text
pending -> running
running -> pending          (a queued run yielding until a retry is due)
running -> waiting_approval
running -> succeeded
running -> failed
running -> cancelled
waiting_approval -> running
waiting_approval -> cancelled
```

`Run` accepts only `pending` or an empty status. `Continue` and `Approve` accept
only `waiting_approval`. `Cancel` accepts `pending`, `running`, or
`waiting_approval`. `succeeded`, `failed`, and `cancelled` are terminal.

Invalid transitions return `InvalidTransitionError` and match
`ErrInvalidTransition` with `errors.Is`.

Step results may use only `running`, `waiting_approval`, `succeeded`, `failed`,
or `cancelled`; an empty status means the step succeeded and the workflow should
continue. `pending` is only an initial workflow status. Unknown step result
statuses return `InvalidStatusError`, match `ErrInvalidStatus` with `errors.Is`,
mark the workflow failed, and record the attempt as failed.

Steps that return `failed` or `cancelled` stop the workflow but are not added to
`CompletedSteps`. Steps that return `waiting_approval` are added to
`CompletedSteps` so `Continue` and `Approve` resume from the next step.

## Retry

Retries are opt-in. By default, even transient errors are attempted once.

Configure retry policy on the executor:

```go
executor := workflowkit.NewExecutor(store, steps,
	workflowkit.WithRetryPolicy(workflowkit.RetryPolicy{
		MaxAttempts: 3,               // attempts per step, counting the first
		BaseDelay:   time.Second,     // retry n waits rand[0, BaseDelay*2^(n-1)]
		MaxDelay:    time.Minute,     // backoff cap (default 32 x BaseDelay)
	}),
)
```

Only errors marked as transient are retried:

```go
return workflowkit.StepResult{}, workflowkit.TransientError{Err: err}
```

Plain Go errors fail the workflow immediately.

Backoff uses full jitter, so many runs failing together do not retry in
lockstep. A run claimed from a queue (it has a lease owner) does not hold its
worker during the wait: `Run` returns it as `pending` with `NextAttemptAt` set,
the worker releases its lease, and `ClaimRunnable` skips it until the retry is
due. The retry budget travels with the run in `StepRetries`, so it holds across
claims; it resets when the step succeeds or the run fails, so requeueing a
failed run starts a fresh budget. Runs without a lease wait in-process.

## Step History

`StepRecords` is the workflow observability trail. Each step attempt appends one
record with the step name, attempt number, status, refs, bounded metadata, error,
and timestamps. Retry leaves multiple records for the same step.

`StepRecords` should carry refs such as `OutputRef`, `AuditRef`, `AgentRunID`, and
small metadata. It should not store raw prompts, raw tool inputs, full model
messages, or full tool output.

## SQLite Store

Use `sqlitestore` when a host needs workflow state to survive process restarts:

```go
store, err := sqlitestore.Open("workflow.db")
if err != nil {
	panic(err)
}
defer store.Close()
```

The SQLite store implements the same `Store` contract as `MemoryStore`. It keeps
queryable scalar fields in columns, step history as one row per step record,
and metadata, attempts, and completed steps as JSON fields. It still stores refs and bounded metadata,
not raw prompts or full tool payloads. The current SQLite schema is versioned as
`sqlitestore.SchemaVersion`.

## PostgreSQL Store

Use `pgstore` when several host replicas share one workflow store:

```go
store, err := pgstore.Open(ctx, "postgres://user:pass@host:5432/app?sslmode=require")
if err != nil {
	panic(err)
}
defer store.Close()
```

`pgstore.OpenDB(ctx, db)` uses a caller-owned `*sql.DB` and leaves it open on
`Close`. Both migrate the schema under a PostgreSQL advisory lock and refuse a
database migrated by a newer `pgstore.SchemaVersion`.

The store implements `CreateStore`, `WorkflowQueryStore`, and
`QueueRecoveryStore` with the same semantics as `sqlitestore`. `Update` locks
the run row for its whole read-mutate-write, and `ClaimRunnable` and
`FailExpiredRunning` use `FOR UPDATE SKIP LOCKED`, so replicas never claim or
recover the same run twice.

Known limits:

- Times are stored as `TIMESTAMPTZ`, which keeps microseconds; the store
  truncates every time it writes to microsecond precision and reads times
  back in UTC.
- `ListWorkflows` filters `MetadataEquals` in Go after reading every run with
  the requested status, so a metadata query scans those rows.
- Lease times come from each replica's own clock. Keep replica clocks in sync
  (NTP) to well within the lease duration; a replica whose clock runs ahead
  sees other replicas' leases expire early and can fail or reclaim a run that
  is still being worked.

## Queue Lease

Use `QueueStore` when a host needs to claim a pending workflow for background
execution. Use `QueueLeaseStore` when the host also needs to extend or release
the claimed lease:

```go
queue := store.(workflowkit.QueueLeaseStore)
run, err := queue.ClaimRunnable(ctx, "worker-1", 30*time.Second)
run, err = queue.ExtendLease(ctx, run.ID, "worker-1", 30*time.Second)
run, err = queue.ReleaseLease(ctx, run.ID, "worker-1")
```

`ClaimRunnable` selects the oldest pending workflow whose lease is empty or
expired, writes `LeaseOwner` and `LeaseUntil`, and returns the claimed run. It
does not run the workflow. `ExtendLease` refreshes only the current active owner;
an expired owner cannot revive its lease. `ReleaseLease` clears the current
owner's lease after execution stops at `waiting_approval` or terminal. A run
still `running` (the executor stopped without recording an outcome, for example
on cancellation) keeps its owner and its lease expires at once, so
`FailExpiredRunning` fails it instead of leaving it running forever. Failing or
cancelling a run resets `StepRetries` and `NextAttemptAt`.

`QueueLeaseStore` still does not start worker goroutines, run heartbeat loops,
recover stuck workers, or define multi-worker scheduling policy. Those remain
host-owned execution concerns.

Pass the exact claimed run to `Executor.Run`. The executor checks the
owner, expiry and `UpdatedAt` revision at start and each progress write.
Custom queue stores must advance this revision on every claim and state
write, preserving it for `ExtendLease`. The heartbeat and release APIs
identify a claim by run ID and worker ID. Give concurrent workers distinct
IDs and finish outstanding heartbeats and releases before reusing an ID.

## Workflow Query

Use `WorkflowQueryStore` when a host needs an operational list view over stored
workflow runs:

```go
query := store.(workflowkit.WorkflowQueryStore)
runs, err := query.ListWorkflows(ctx, workflowkit.WorkflowQuery{
	Status:         workflowkit.StatusPending,
	MetadataEquals: map[string]string{"run_mode": "queued"},
	Order:          workflowkit.WorkflowOrderDesc,
	Limit:          50,
})
```

`ListWorkflows` returns copies ordered by `CreatedAt` then workflow id. `Status`
and `MetadataEquals` are optional filters. `Order` defaults to ascending and can
be set to `WorkflowOrderDesc`. `Limit` is optional and means no store-level limit
when zero.

## Store Conformance

Use `storetest` when adding a new `Store` implementation:

```go
func TestStoreConformance(t *testing.T) {
	storetest.RunStoreConformance(t, func(t *testing.T) workflowkit.Store {
		return newStoreForTest(t)
	})
}
```

The suite verifies copy-on-read/write behavior, `Update`, and not-found errors so
store implementations keep the same semantics.

## Agent Step

Use the optional `github.com/eruca/goagents/workflowkit/agentstep` module when a workflow
step should run a `goagent` agent:

```go
step := agentstep.New("agent", agent, func(run workflowkit.WorkflowRun) agentcore.RunRequest {
	return agentcore.RunRequest{Input: run.InputRef}
})
```

By default (`agentstep.DefaultResult`) a successful agent run completes the step
with no status, so the workflow continues to its next step, and records the
agent run ID, an `agent:` output ref, and a bounded content preview. A failed
run fails the step and keeps the agent run ID. `WithResultMapper` receives the
run's error as well as its result, so a mapper can turn
`agentcore.ErrApprovalPending` into `waiting_approval`. Host applications
decide how to persist audit events and full artifacts.

## Verify

```bash
go test -race ./workflowkit/...
```

The repository's `scripts/verify-all.sh` also runs the workflow examples. The
core `workflowkit` packages must not import `goagent`; only `agentstep` does,
which `internal/boundary` enforces.

See `docs/contracts.md` for API and persistence contracts.

## Examples

- `examples/basic` shows retry, approval wait, `Approve`, and resume.
- `examples/agent-approval` shows `agentstep` wrapping a mock `goagent` run, mapping the agent result to `waiting_approval`, recording an audit ref, and continuing to finalization.
- `examples/sqlite-resume` shows waiting approval, closing the process-owned store, reopening SQLite, updating audit refs, and continuing from persisted state.
- `examples/ocr-review` is an example that shows a host-owned composition across `ocrs`, `contextkit`, `goagent`, and `workflowkit`. OCR output is stored behind artifact refs, `contextkit` builds a bounded model-facing projection, `agentstep` maps the review to `waiting_approval`, and the workflow resumes after the host records an audit ref.

## API Stability

The intended stable surface is:

- `WorkflowRun`, `Status`, `Step`, `StepResult`, and `StepRecord`
- `Executor` methods: `Run`, `Continue`, `Approve`, and `Cancel`
- `Store`, `WorkflowQueryStore`, `QueueStore`, `QueueLeaseStore`, `MemoryStore`, `RetryPolicy`, `TransientError`
- lifecycle errors: `ErrRunNotFound`, `ErrInvalidTransition`, and `InvalidTransitionError`
- queue errors: `ErrNoRunnableWorkflow` and `ErrWorkflowLeaseNotOwned`
- status errors: `ErrInvalidStatus` and `InvalidStatusError`

Extension packages are useful but still early:

- `agentstep` is an optional adapter package. It depends on `goagent`; the core
  `workflowkit` packages do not.
- `sqlitestore` is suitable for local persistence and prototypes; schema
  compatibility should be treated as experimental until versioned migrations are
  introduced.
- `pgstore` is the multi-replica PostgreSQL store; its schema is versioned
  and migrated under an advisory lock, but should still be treated as early.
- `storetest` is intended for future store implementations.

