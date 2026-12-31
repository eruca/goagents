package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eruca/goagents/artifactkit"
	"github.com/eruca/goagents/runkit"
	"github.com/eruca/goagents/workflowkit"
)

// Pause immediately after the first host checks the ID. The second host
// accepts a queued request before the first reaches its write.
type afterLookupStore struct {
	workflowkit.Store
	accept func()
}

func (s *afterLookupStore) Get(ctx context.Context, id string) (workflowkit.WorkflowRun, error) {
	run, err := s.Store.Get(ctx, id)
	if s.accept != nil {
		accept := s.accept
		s.accept = nil
		accept()
	}
	return run, err
}

func (s *afterLookupStore) Create(ctx context.Context, run workflowkit.WorkflowRun) error {
	return s.Store.(workflowkit.CreateStore).Create(ctx, run)
}

type capturedInputStore struct {
	artifactkit.DiscardStore
	ref string
}

func (s *capturedInputStore) Put(ctx context.Context, a artifactkit.Artifact) error {
	s.ref = a.Ref
	return s.DiscardStore.Put(ctx, a)
}

func TestMixedWorkflowCreationPostgres(t *testing.T) {
	dsn := hostPostgresDSN(t)
	server := func() *Server {
		host, err := NewServer(Config{RuntimeHome: t.TempDir(), WorkflowPostgresDSN: dsn, ArtifactPostgresDSN: dsn, AgentRunPostgresDSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := host.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		return host
	}
	first, second := server(), server()
	workflows := first.workflows
	inputs := &capturedInputStore{DiscardStore: first.artifacts.(artifactkit.DiscardStore)}
	first.artifacts = inputs
	for _, winner := range []string{"sync", "queued"} {
		for _, other := range []string{"sync", "queued"} {
			t.Run(winner+"-then-"+other, func(t *testing.T) {
				id := "mixed-create-" + winner + "-" + other
				inputs.ref = ""
				var accepted workflowResponse
				first.workflows = &afterLookupStore{Store: workflows, accept: func() {
					accepted = doJSON[workflowResponse](t, second.Handler(), http.MethodPost, "/workflows", map[string]string{"id": id, "input": "original", "run_mode": winner})
				}}
				rr := workflowRequestForTest(t, first.Handler(), http.MethodPost, "/workflows", map[string]string{"id": id, "input": "later", "run_mode": other})
				stored, err := second.workflows.Get(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				input, err := second.artifacts.Get(t.Context(), stored.InputRef)
				if err != nil {
					t.Fatal(err)
				}
				if rr.Code != http.StatusConflict || string(stored.Status) != accepted.Status || stored.InputRef != accepted.InputRef || string(input.Content) != "original" {
					t.Fatalf("loser returned %d, accepted workflow changed: %+v", rr.Code, stored)
				}
				if inputs.ref == "" || inputs.ref == accepted.InputRef {
					t.Fatal("race did not create independent input references")
				}
				if _, err := second.artifacts.Get(t.Context(), inputs.ref); !errors.Is(err, artifactkit.ErrArtifactNotFound) {
					t.Fatalf("conflicting input was retained: %v", err)
				}
			})
		}
	}

}

type disconnectStep struct{ cancel context.CancelFunc }

func (disconnectStep) Name() string { return "disconnect" }
func (s disconnectStep) Run(ctx context.Context, _ workflowkit.WorkflowRun) (workflowkit.StepResult, error) {
	s.cancel()
	return workflowkit.StepResult{}, ctx.Err()
}

func TestDisconnectedSyncRequestLeavesNoUnleasedRunningWorkflow(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.executor = workflowkit.NewExecutor(s.workflows, []workflowkit.Step{disconnectStep{cancel}})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/workflows", strings.NewReader(`{"id":"disconnect","input":"demo"}`))
	req.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	run, err := s.workflows.Get(t.Context(), "disconnect")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != workflowkit.StatusFailed || run.Error != "sync_request_interrupted" {
		t.Fatalf("after disconnect: %+v", run)
	}
}

type lostResponseStore struct {
	workflowkit.Store
	lost bool
}

var errLostResponse = errors.New("step result committed but response lost")

func (s *lostResponseStore) Update(ctx context.Context, id string, mutate func(workflowkit.WorkflowRun) (workflowkit.WorkflowRun, error)) (workflowkit.WorkflowRun, error) {
	run, err := s.Store.Update(ctx, id, mutate)
	if err == nil && !s.lost && len(run.StepRecords) > 0 && run.StepRecords[0].Status == workflowkit.StatusSucceeded {
		s.lost = true
		return workflowkit.WorkflowRun{}, errLostResponse
	}
	return run, err
}

type effectStep struct {
	name  string
	calls int
}

func (s *effectStep) Name() string { return s.name }
func (s *effectStep) Run(context.Context, workflowkit.WorkflowRun) (workflowkit.StepResult, error) {
	s.calls++
	return workflowkit.StepResult{OutputRef: "receipt"}, nil
}

func TestRequeueAfterLostCommitResponseKeepsCompletedEffect(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	ctx := t.Context()
	// Leave a second step pending. A one-step workflow already reaches its
	// terminal state in the same commit, and must not be requeued.
	step, next := &effectStep{name: "effect"}, &effectStep{name: "confirm"}
	s.executor = workflowkit.NewExecutor(&lostResponseStore{Store: s.workflows}, []workflowkit.Step{step, next})
	const id = "lost-response"
	doJSON[workflowResponse](t, s.Handler(), http.MethodPost, "/workflows", map[string]string{"id": id, "run_mode": "queued", "input": "once"})
	if _, _, err := s.runOneQueuedWorkflow(ctx, ctx); !errors.Is(err, errLostResponse) {
		t.Fatalf("expected lost commit response, got %v", err)
	}
	s.failExpiredQueuedWorkflows(ctx)
	run, err := s.workflows.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != workflowkit.StatusFailed || len(run.CompletedSteps) != 1 || run.CompletedSteps[0] != step.name || run.OutputRef != "receipt" || next.calls != 0 {
		t.Fatalf("incomplete committed step: %+v", run)
	}
	doJSON[workflowResponse](t, s.Handler(), http.MethodPost, "/workflows/"+id+"/requeue", nil)
	if _, _, err := s.runOneQueuedWorkflow(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	run, err = s.workflows.Get(ctx, id)
	if err != nil || run.Status != workflowkit.StatusSucceeded || len(run.StepRecords) != 2 || step.calls != 1 || next.calls != 1 {
		t.Fatalf("replayed effect: calls=%d run=%+v err=%v", step.calls, run, err)
	}
}

func TestRequeueRefusesLegacyIncompleteStepCommit(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	for _, status := range []workflowkit.Status{workflowkit.StatusSucceeded, workflowkit.StatusWaitingApproval, workflowkit.StatusRunning} {
		run := workflowkit.WorkflowRun{ID: "partial", Status: workflowkit.StatusFailed, StepRecords: []workflowkit.StepRecord{{Name: "write", Attempt: 1, Status: status, EndedAt: time.Now()}}}
		if err := s.workflows.Save(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		rr := workflowRequestForTest(t, s.Handler(), http.MethodPost, "/workflows/partial/requeue", nil)
		if rr.Code != http.StatusConflict {
			t.Fatalf("requeue with ambiguous side effect returned %d", rr.Code)
		}
		stored, err := s.workflows.Get(t.Context(), run.ID)
		if err != nil || stored.Status != workflowkit.StatusFailed {
			t.Fatalf("ambiguous run changed: %+v, %v", stored, err)
		}
	}
}

func TestDisconnectedRequestCannotFailAnotherHostsWorkflow(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	run := workflowkit.WorkflowRun{ID: "another", Status: workflowkit.StatusRunning, InputRef: "original", Metadata: map[string]any{"run_mode": "sync", "approval_attempt": "first"}}
	if err := s.workflows.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tracker := range []*pendingShutdownTracker{{inputRef: "other"}, {inputRef: "original"}, {approvalAttempt: "second"}} {
		s.finishDisconnectedRequest(ctx, run.ID, tracker)
		got, err := s.workflows.Get(t.Context(), run.ID)
		if err != nil || got.Status != workflowkit.StatusRunning {
			t.Fatalf("other owner was interrupted: %+v %v", got, err)
		}
	}
}

func TestQueuedCleanupCannotInterruptNewOwner(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	run := workflowkit.WorkflowRun{ID: "reclaimed", Status: workflowkit.StatusRunning, LeaseOwner: "worker-a"}
	store := s.workflows
	if err := store.Save(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	s.workflows = &afterLookupStore{Store: store, accept: func() {
		run.LeaseOwner = "worker-b"
		if err := store.Save(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}}
	if err := s.finalizeWorkflowShutdownTracked(t.Context(), run.ID, &pendingShutdownTracker{workerID: "worker-a"}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(t.Context(), run.ID)
	if err != nil || got.Status != workflowkit.StatusRunning || got.LeaseOwner != "worker-b" {
		t.Fatalf("obsolete cleanup interrupted successor: %+v %v", got, err)
	}
}

func TestApprovalCannotClaimAChangedResult(t *testing.T) {
	for _, phase := range []string{"running", "tool", "older-output"} {
		t.Run(phase, func(t *testing.T) {
			s, err := NewServer(Config{RuntimeHome: t.TempDir(), ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "reviewer"}}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close(context.Background())
			const id = "changed"
			createWaitingWorkflow(t, s, id)
			store := s.workflows
			ready, err := store.Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			before := ready
			switch phase {
			case "running":
				before.Status, before.ApprovalRef = workflowkit.StatusRunning, ""
			case "tool":
				before.ApprovalRef = "agent-approval:tool"
			case "older-output":
				before.OutputRef = "artifact:earlier:agent-output"
			}
			if err := store.Save(t.Context(), before); err != nil {
				t.Fatal(err)
			}
			s.workflows = &afterLookupStore{Store: store, accept: func() {
				if err := store.Save(t.Context(), ready); err != nil {
					t.Fatal(err)
				}
			}}
			rr := approveWorkflowRequestForTest(t, s.Handler(), id, map[string]string{"note": "approve"}, "Bearer test")
			got, err := store.Get(t.Context(), id)
			if err != nil || rr.Code != http.StatusConflict || got.Status != workflowkit.StatusWaitingApproval || got.AuditRef != ready.AuditRef || got.Metadata["approved_by"] != nil {
				t.Fatalf("stale approval returned %d, stored status=%s audit=%q err=%v", rr.Code, got.Status, got.AuditRef, err)
			}
		})
	}
}

func TestShutdownBeforeFirstAgentEvent(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	for _, linked := range []bool{false, true} {
		run := workflowkit.WorkflowRun{ID: "early", Status: workflowkit.StatusRunning, LeaseOwner: "worker"}
		if linked {
			run.AgentRunID = "missing"
		}
		if err := s.workflows.Save(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		tracker := &pendingShutdownTracker{workerID: "worker", runID: "missing"}
		err := s.finalizeWorkflowShutdownTracked(t.Context(), run.ID, tracker)
		if (err != nil) != linked {
			t.Fatalf("linked=%v: cleanup error=%v", linked, err)
		}
	}
}

func TestQueuedShutdownRetriesOnlyTheActiveAgent(t *testing.T) {
	s := newBareLifecycleServer()
	workflows, runs := workflowkit.NewMemoryStore(), runkit.NewMemoryStore()
	s.workflows = workflows
	transient := errors.New("transient agent failure")
	s.runs = &failOnceLifecycleRunStore{Store: runs, err: transient}
	saveLifecycleTestRun(t, workflows, workflowkit.WorkflowRun{ID: "queued", Status: workflowkit.StatusRunning, AgentRunID: "earlier", LeaseOwner: "worker"})
	for _, id := range []string{"earlier", "current"} {
		saveLifecycleTestAgentRun(t, runs, runkit.RunRecord{RunID: id, WorkflowID: "queued", Status: runkit.StatusRunning})
	}
	tracker := &pendingShutdownTracker{workerID: "worker", claimedRunID: "earlier", runID: "current"}
	if err := s.finalizeWorkflowShutdownTracked(t.Context(), "queued", tracker); !errors.Is(err, transient) {
		t.Fatalf("first cleanup: %v", err)
	}
	if err := s.finalizeWorkflowShutdownTracked(t.Context(), "queued", tracker); err != nil {
		t.Fatal(err)
	}
	if getLifecycleAgentRun(t, runs, "current").Status != runkit.StatusFailed || getLifecycleAgentRun(t, runs, "earlier").Status != runkit.StatusRunning {
		t.Fatal("retried cleanup must fail only this claim's unlinked agent")
	}
}
