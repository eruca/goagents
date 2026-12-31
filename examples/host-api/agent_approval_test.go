package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eruca/goagents/artifactkit"
	"github.com/eruca/goagents/goagent/agentcore"
	"github.com/eruca/goagents/runkit"
	"github.com/eruca/goagents/runkit/goagentapproval"
	"github.com/eruca/goagents/workflowkit"
)

func TestResolveAgentApprovalKeychainConfig(t *testing.T) {
	tests := []struct {
		name        string
		service     string
		keyID       string
		wantService string
		wantKeyID   string
		wantErr     bool
	}{
		{name: "defaults", wantService: localApprovalKeychainService, wantKeyID: localApprovalKeyID},
		{name: "custom", service: "goagents.host-api.approvals.smoke.test", keyID: "smoke-v1", wantService: "goagents.host-api.approvals.smoke.test", wantKeyID: "smoke-v1"},
		{name: "missing service", keyID: "smoke-v1", wantErr: true},
		{name: "missing key id", service: "goagents.host-api.approvals.smoke.test", wantErr: true},
		{name: "whitespace service", service: " ", keyID: "smoke-v1", wantErr: true},
		{name: "both whitespace", service: " ", keyID: "\t", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config, err := resolveAgentApprovalKeychainConfig(test.service, test.keyID)
			if test.wantErr {
				if err == nil {
					t.Fatalf("resolve config = %#v, want error", config)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve config: %v", err)
			}
			if config.service != test.wantService || config.keyID != test.wantKeyID {
				t.Fatalf("config = %#v, want service=%q key_id=%q", config, test.wantService, test.wantKeyID)
			}
		})
	}
}

func TestNewServerRejectsPartialAgentApprovalKeychainConfig(t *testing.T) {
	_, err := NewServer(Config{
		RuntimeHome:                  t.TempDir(),
		AgentApprovalKeychainService: "goagents.host-api.approvals.smoke.test",
	})
	if err == nil {
		t.Fatal("NewServer returned nil error for partial Keychain config")
	}
}

func TestNewHostAgentApprovalServiceRequiresPendingCheckpointFailureCapability(t *testing.T) {
	store := struct {
		runkit.Store
		runkit.CheckpointStore
	}{
		Store:           runkit.NewMemoryStore(),
		CheckpointStore: runkit.NewMemoryCheckpointStore(),
	}
	_, err := newHostAgentApprovalService(
		store,
		&testApprovalCipher{},
		&pendingAgainLifecycleResumer{},
		agentApprovalKeychainConfig{},
	)
	if err == nil || !strings.Contains(err.Error(), "pending checkpoint failure") {
		t.Fatalf("newHostAgentApprovalService() error = %v, want missing pending checkpoint failure capability", err)
	}
}

func TestHostAPIAgentToolApprovalWaitsBeforeWrite(t *testing.T) {
	cipher := &testApprovalCipher{}
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   cipher,
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-tools"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	created := doJSON[workflowResponse](t, server.Handler(), http.MethodPost, "/workflows", map[string]any{
		"id":    "wf-agent-tool-pending",
		"input": "Review this draft with the approval-gated tool.",
		"task_profile": map[string]any{
			"needs_tools": true,
		},
	})
	if created.Status != string(workflowkit.StatusWaitingApproval) {
		t.Fatalf("create status = %q, want waiting_approval", created.Status)
	}
	if created.AgentApproval == nil {
		t.Fatalf("agent approval = nil, want safe pending tool metadata")
	}
	if created.AgentApproval.CheckpointID == "" || len(created.AgentApproval.Tools) != 1 {
		t.Fatalf("agent approval = %#v, want one checkpointed tool", created.AgentApproval)
	}
	pending := created.AgentApproval.Tools[0]
	if pending.Index != 0 || pending.ToolCallID == "" || pending.Tool != "record_review" {
		t.Fatalf("pending tool = %#v", pending)
	}
	if len(cipher.encryptAAD) != 1 || len(cipher.encryptAAD[0]) == 0 {
		t.Fatalf("cipher AAD = %#v, want one non-empty checkpoint binding", cipher.encryptAAD)
	}
	_, err = server.artifacts.Get(context.Background(), "artifact:wf-agent-tool-pending:review-action")
	if !errors.Is(err, artifactkit.ErrArtifactNotFound) {
		t.Fatalf("review action exists before approval: %v", err)
	}
}

func TestHostAPIAgentToolApprovalResumesBeforeFinalWorkflowApproval(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-tools"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-approve")
	pending := created.AgentApproval.Tools[0]

	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "Bearer test-operator")
	if response.Code != http.StatusOK {
		t.Fatalf("agent approval status = %d; body=%s", response.Code, response.Body.String())
	}
	var resumed workflowResponse
	if err := json.NewDecoder(response.Body).Decode(&resumed); err != nil {
		t.Fatalf("decode resumed workflow: %v", err)
	}
	if resumed.Status != string(workflowkit.StatusWaitingApproval) || resumed.AgentApproval != nil {
		t.Fatalf("resumed workflow = %#v, want final-output approval state", resumed)
	}
	if resumed.ApprovalRef != "approval:"+created.ID || resumed.OutputRef == "" {
		t.Fatalf("resumed workflow refs = %#v", resumed)
	}
	if _, err := server.artifacts.Get(t.Context(), "artifact:"+created.ID+":review-action"); err != nil {
		t.Fatalf("review action artifact after approval: %v", err)
	}
	run, err := server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run: %v", err)
	}
	if run.Summary.Status != runkit.StatusSucceeded || run.Summary.ToolCalls != 1 {
		t.Fatalf("agent summary = %#v, want one completed tool", run.Summary)
	}

	finalResponse := approveWorkflowRequestForTest(t, server.Handler(), created.ID, map[string]string{"note": "accept final output"}, "Bearer test-operator")
	if finalResponse.Code != http.StatusOK {
		t.Fatalf("final approval status = %d; body=%s", finalResponse.Code, finalResponse.Body.String())
	}
}

func TestHostAPIAgentToolApprovalRejectionDoesNotExecuteTool(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-reject"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-reject")
	pending := created.AgentApproval.Tools[0]

	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      false,
		}},
	}, "Bearer test-operator")
	if response.Code != http.StatusOK {
		t.Fatalf("agent rejection status = %d; body=%s", response.Code, response.Body.String())
	}
	var rejected workflowResponse
	if err := json.NewDecoder(response.Body).Decode(&rejected); err != nil {
		t.Fatalf("decode rejected workflow: %v", err)
	}
	if rejected.Status != string(workflowkit.StatusCancelled) || rejected.AgentApproval != nil {
		t.Fatalf("rejected workflow = %#v, want cancelled without pending approval", rejected)
	}
	if _, err := server.artifacts.Get(t.Context(), "artifact:"+created.ID+":review-action"); !errors.Is(err, artifactkit.ErrArtifactNotFound) {
		t.Fatalf("review action exists after rejection: %v", err)
	}
	run, err := server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run: %v", err)
	}
	if run.Summary.Status != runkit.StatusFailed || run.Summary.AbortReason != "agent tool approval rejected" {
		t.Fatalf("rejected agent summary = %#v", run.Summary)
	}
	checkpoints := server.runs.(runkit.CheckpointStore)
	checkpoint, err := checkpoints.GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if checkpoint.Status != runkit.CheckpointRejected || checkpoint.Approval == nil || checkpoint.Approval.ApproverID != "operator-reject" {
		t.Fatalf("rejected checkpoint = %#v", checkpoint)
	}
	if rr := workflowRequestForTest(t, server.Handler(), http.MethodPost, "/workflows/"+created.ID+"/requeue", nil); rr.Code != http.StatusConflict {
		t.Fatalf("requeue without final approval returned %d, want conflict", rr.Code)
	}
}

func TestHostAPIAgentToolApprovalResumesAfterRuntimeReopen(t *testing.T) {
	runtimeHome := t.TempDir()
	server, err := NewServer(Config{
		RuntimeHome:           runtimeHome,
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-reopen"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-reopen")
	pending := created.AgentApproval.Tools[0]
	closeStoreIfPossible(t, server.workflows)
	closeStoreIfPossible(t, server.runs)

	reopened, err := NewServer(Config{
		RuntimeHome:           runtimeHome,
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-reopen"}},
	})
	if err != nil {
		t.Fatalf("reopen NewServer: %v", err)
	}
	response := agentApprovalRequestForTest(t, reopened.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "Bearer test-operator")
	if response.Code != http.StatusOK {
		t.Fatalf("approval after reopen status = %d; body=%s", response.Code, response.Body.String())
	}
	if _, err := reopened.artifacts.Get(t.Context(), "artifact:"+created.ID+":review-action"); err != nil {
		t.Fatalf("review action artifact after reopen: %v", err)
	}
}

func TestHostAPIAgentToolApprovalRejectsUnauthenticatedDecision(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:          t.TempDir(),
		AgentApprovalCipher: &testApprovalCipher{},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-unauthenticated")
	pending := created.AgentApproval.Tools[0]
	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "")
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d; body=%s", response.Code, response.Body.String())
	}
	if _, err := server.artifacts.Get(t.Context(), "artifact:"+created.ID+":review-action"); !errors.Is(err, artifactkit.ErrArtifactNotFound) {
		t.Fatalf("review action exists after rejected authentication: %v", err)
	}
	checkpoint, err := server.runs.(runkit.CheckpointStore).GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if checkpoint.Status != runkit.CheckpointPending || checkpoint.Approval != nil {
		t.Fatalf("checkpoint after rejected authentication = %#v", checkpoint)
	}
}

func TestHostAPIAgentToolApprovalIgnoresStaleFailureAfterResume(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-stale"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-stale")
	staleRun, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow before resume: %v", err)
	}
	pending := created.AgentApproval.Tools[0]
	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "Bearer test-operator")
	if response.Code != http.StatusOK {
		t.Fatalf("approval status = %d; body=%s", response.Code, response.Body.String())
	}
	if err := server.failAgentApprovalWorkflow(t.Context(), staleRun, created.AgentApproval.CheckpointID, nil, errors.New("stale request")); !errors.Is(err, errAgentApprovalNotPending) {
		t.Fatalf("stale failure error = %v, want errAgentApprovalNotPending", err)
	}
	updated, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow after stale failure: %v", err)
	}
	if updated.Status != workflowkit.StatusWaitingApproval || updated.AgentRunID != created.AgentRunID || agentApprovalFromMetadata(updated.Metadata) != nil {
		t.Fatalf("workflow after stale failure = %#v, want resumed final approval state", updated)
	}
}

func TestHostAPIAgentToolApprovalLeaseConflictDoesNotFailWinner(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-conflict"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-lease-conflict")
	pending := created.AgentApproval.Tools[0]
	checkpoints := &blockingFirstLeaseCheckpointStore{
		CheckpointStore: server.agentApprovals.checkpoints,
		acquired:        make(chan struct{}),
		release:         make(chan struct{}),
	}
	server.agentApprovals.checkpoints = checkpoints
	requestBody := map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}
	firstResponse := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		firstResponse <- agentApprovalRequestForTest(t, server.Handler(), created.ID, requestBody, "Bearer test-operator")
	}()
	select {
	case <-checkpoints.acquired:
	case <-time.After(time.Second):
		close(checkpoints.release)
		t.Fatal("first approval did not acquire checkpoint lease")
	}

	second := agentApprovalRequestForTest(t, server.Handler(), created.ID, requestBody, "Bearer test-operator")
	duringConflict, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		close(checkpoints.release)
		t.Fatalf("Get workflow during conflict: %v", err)
	}
	close(checkpoints.release)
	var first *httptest.ResponseRecorder
	select {
	case first = <-firstResponse:
	case <-time.After(time.Second):
		t.Fatal("first approval did not finish after lease release")
	}

	var conflict errorResponse
	if err := json.NewDecoder(second.Body).Decode(&conflict); err != nil {
		t.Fatalf("decode conflict response: %v", err)
	}
	if second.Code != http.StatusConflict || conflict.Error != "approval_conflict" {
		t.Fatalf("conflicting approval status=%d body=%#v, want 409 approval_conflict", second.Code, conflict)
	}
	if duringConflict.Status != workflowkit.StatusWaitingApproval || agentApprovalFromMetadata(duringConflict.Metadata) == nil {
		t.Fatalf("workflow during conflict=%#v, want unchanged pending approval", duringConflict)
	}
	if first.Code != http.StatusOK {
		t.Fatalf("lease winner status=%d body=%s", first.Code, first.Body.String())
	}
	updated, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow after winner: %v", err)
	}
	if updated.Status != workflowkit.StatusWaitingApproval || agentApprovalFromMetadata(updated.Metadata) != nil || updated.ApprovalRef != "approval:"+created.ID {
		t.Fatalf("workflow after winner=%#v, want final approval wait", updated)
	}
	run, err := server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run after winner: %v", err)
	}
	if run.Summary.Status != runkit.StatusSucceeded || run.Summary.ToolCalls != 1 {
		t.Fatalf("agent run after winner=%#v, want one successful tool call", run.Summary)
	}
}

func TestHostAPIAgentToolApprovalExactRetryReturnsExistingWorkflow(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-retry"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-retry")
	pending := created.AgentApproval.Tools[0]
	requestBody := map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}
	first := agentApprovalRequestForTest(t, server.Handler(), created.ID, requestBody, "Bearer test-operator")
	if first.Code != http.StatusOK {
		t.Fatalf("first approval status=%d body=%s", first.Code, first.Body.String())
	}

	retry := agentApprovalRequestForTest(t, server.Handler(), created.ID, requestBody, "Bearer test-operator")
	if retry.Code != http.StatusOK {
		t.Fatalf("exact retry status=%d body=%s, want 200 existing workflow", retry.Code, retry.Body.String())
	}
	var retried workflowResponse
	if err := json.NewDecoder(retry.Body).Decode(&retried); err != nil {
		t.Fatalf("decode retry response: %v", err)
	}
	if retried.Status != string(workflowkit.StatusWaitingApproval) || retried.AgentApproval != nil || retried.ApprovalRef != "approval:"+created.ID {
		t.Fatalf("retry workflow=%#v, want existing final approval wait", retried)
	}
	run, err := server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run after retry: %v", err)
	}
	if run.Summary.Status != runkit.StatusSucceeded || run.Summary.ToolCalls != 1 {
		t.Fatalf("agent run after retry=%#v, want one successful tool call", run.Summary)
	}
	workflow, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow after retry: %v", err)
	}
	if agentApprovalFromMetadata(workflow.Metadata) != nil || completedAgentApprovalFromMetadata(workflow.Metadata) == nil {
		t.Fatalf("workflow metadata after retry=%#v, want only completed safe approval metadata", workflow.Metadata)
	}

	altered := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": "caller-substituted-call",
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "Bearer test-operator")
	if altered.Code != http.StatusBadRequest {
		t.Fatalf("altered retry status=%d body=%s, want 400", altered.Code, altered.Body.String())
	}
	run, err = server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run after altered retry: %v", err)
	}
	if run.Summary.Status != runkit.StatusSucceeded || run.Summary.ToolCalls != 1 {
		t.Fatalf("agent run after altered retry=%#v, want unchanged one successful tool call", run.Summary)
	}
}

func TestHostAPIAgentToolApprovalRejectsMismatchedResolutionBeforeWrite(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-mismatch"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-mismatch")
	pending := created.AgentApproval.Tools[0]
	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": "caller-substituted-call",
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "Bearer test-operator")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("mismatched resolution status = %d; body=%s", response.Code, response.Body.String())
	}
	if _, err := server.artifacts.Get(t.Context(), "artifact:"+created.ID+":review-action"); !errors.Is(err, artifactkit.ErrArtifactNotFound) {
		t.Fatalf("review action exists after mismatched resolution: %v", err)
	}
	run, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow: %v", err)
	}
	if run.Status != workflowkit.StatusFailed {
		t.Fatalf("workflow after mismatched resolution = %#v, want failed", run)
	}
	checkpoint, err := server.runs.(runkit.CheckpointStore).GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if checkpoint.Status != runkit.CheckpointFailed || checkpoint.FailureCode != "agent_resume_failed" {
		t.Fatalf("checkpoint after mismatched resolution = %#v", checkpoint)
	}
}

func TestHostAPIAgentToolApprovalRejectsCallerSuppliedFreeFormReason(t *testing.T) {
	server, err := NewServer(Config{
		LLMKitHome:            t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-reason"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-tool-reason")
	pending := created.AgentApproval.Tools[0]
	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
			"reason":       "unbounded caller-provided reason",
		}},
	}, "Bearer test-operator")
	if response.Code != http.StatusBadRequest {
		t.Fatalf("free-form reason status = %d; body=%s", response.Code, response.Body.String())
	}
	checkpoint, err := server.runs.(runkit.CheckpointStore).GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		t.Fatalf("GetCheckpoint: %v", err)
	}
	if checkpoint.Status != runkit.CheckpointPending || checkpoint.Approval != nil {
		t.Fatalf("checkpoint after invalid request = %#v", checkpoint)
	}
}

func TestApproveAgentToolRejectedWhileDraining(t *testing.T) {
	server, err := NewServer(Config{
		RuntimeHome:           t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-draining"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-approval-draining")
	pending := created.AgentApproval.Tools[0]
	beforeWorkflow, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow before drain: %v", err)
	}
	beforeRun, err := server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run before drain: %v", err)
	}
	checkpoints := server.runs.(runkit.CheckpointStore)
	beforeCheckpoint, err := checkpoints.GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		t.Fatalf("Get checkpoint before drain: %v", err)
	}
	server.executions.BeginDrain()

	response := agentApprovalRequestForTest(t, server.Handler(), created.ID, map[string]any{
		"resolutions": []map[string]any{{
			"index":        pending.Index,
			"tool_call_id": pending.ToolCallID,
			"tool":         pending.Tool,
			"allowed":      true,
		}},
	}, "Bearer test-operator")
	assertHostDrainingResponse(t, response)

	afterWorkflow, err := server.workflows.Get(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("Get workflow after drain rejection: %v", err)
	}
	afterRun, err := server.runs.Get(t.Context(), created.AgentRunID)
	if err != nil {
		t.Fatalf("Get agent run after drain rejection: %v", err)
	}
	afterCheckpoint, err := checkpoints.GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		t.Fatalf("Get checkpoint after drain rejection: %v", err)
	}
	if !reflect.DeepEqual(afterWorkflow, beforeWorkflow) || !reflect.DeepEqual(afterRun, beforeRun) || !reflect.DeepEqual(afterCheckpoint, beforeCheckpoint) {
		t.Fatalf("drain rejection changed persisted state:\nworkflow before=%+v after=%+v\nrun before=%+v after=%+v\ncheckpoint before=%+v after=%+v",
			beforeWorkflow, afterWorkflow, beforeRun, afterRun, beforeCheckpoint, afterCheckpoint)
	}
	if snapshots := server.executions.Snapshot(); len(snapshots) != 0 {
		t.Fatalf("active executions after rejection = %+v, want none", snapshots)
	}
}

func TestHostAgentApprovalServiceUsesExplicitLeaseOwner(t *testing.T) {
	server, err := NewServer(Config{
		RuntimeHome:           t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-owner"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-agent-approval-owner")
	pending := created.AgentApproval.Tools[0]
	persistedCheckpoints := server.runs.(runkit.CheckpointStore)
	barrier := &blockingFirstLeaseCheckpointStore{
		CheckpointStore: server.agentApprovals.checkpoints,
		acquired:        make(chan struct{}),
		release:         make(chan struct{}),
	}
	server.agentApprovals.checkpoints = barrier
	const leaseOwner = "host-api:explicit-owner"

	resumeDone := make(chan error, 1)
	go func() {
		_, _, err := server.agentApprovals.ApproveAndResume(
			t.Context(),
			created.ID,
			*created.AgentApproval,
			"operator-owner",
			[]agentcore.ToolApprovalResolution{{
				Index:      pending.Index,
				ToolCallID: pending.ToolCallID,
				Tool:       pending.Tool,
				Allowed:    true,
			}},
			leaseOwner,
		)
		resumeDone <- err
	}()

	select {
	case <-barrier.acquired:
	case <-t.Context().Done():
		t.Fatal("approval service did not acquire checkpoint lease")
	}
	checkpoint, err := persistedCheckpoints.GetCheckpoint(t.Context(), created.AgentApproval.CheckpointID, localApprovalTenant)
	if err != nil {
		close(barrier.release)
		t.Fatalf("GetCheckpoint while leased: %v", err)
	}
	if checkpoint.Status != runkit.CheckpointLeased || checkpoint.LeaseOwner != leaseOwner {
		close(barrier.release)
		t.Fatalf("leased checkpoint = %+v, want explicit owner %q", checkpoint, leaseOwner)
	}
	close(barrier.release)
	if err := <-resumeDone; err != nil {
		t.Fatalf("ApproveAndResume: %v", err)
	}
}

func TestHostAgentApprovalServiceDoesNotTrackFailedNextCheckpointPersist(t *testing.T) {
	server, err := NewServer(Config{
		RuntimeHome:           t.TempDir(),
		AgentApprovalCipher:   &testApprovalCipher{},
		ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "operator-next-failure"}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	created := createToolApprovalWorkflow(t, server, "wf-next-checkpoint-persist-failure")
	pending := created.AgentApproval.Tools[0]
	resumer := &pendingAgainLifecycleResumer{}
	server.agentApprovals.runner = resumer
	createErr := errors.New("next checkpoint create failed")
	server.agentApprovals.checkpoints = &createCheckpointErrorStore{
		CheckpointStore: server.agentApprovals.checkpoints,
		err:             createErr,
	}
	tracker := newPendingShutdownTracker()
	ctx := withPendingShutdownTracker(t.Context(), tracker)

	_, result, resumeErr := server.agentApprovals.ApproveAndResume(
		ctx,
		created.ID,
		*created.AgentApproval,
		"operator-next-failure",
		[]agentcore.ToolApprovalResolution{{
			Index:      pending.Index,
			ToolCallID: pending.ToolCallID,
			Tool:       pending.Tool,
			Allowed:    true,
		}},
		"host-api:next-persist-failure",
	)
	if !errors.Is(resumeErr, goagentapproval.ErrNextCheckpointPersist) ||
		result == nil ||
		result.Interruption == nil {
		t.Fatalf("ApproveAndResume() result=%v error=%v, want interrupted result and ErrNextCheckpointPersist", result != nil, resumeErr)
	}
	if identity, ok := tracker.Snapshot(); ok {
		t.Fatalf("tracker recorded nonexistent next checkpoint %q", identity.CheckpointID)
	}
	checkpoint := getLifecycleCheckpoint(t, server.runs.(runkit.CheckpointStore), created.AgentApproval.CheckpointID)
	if checkpoint.Status != runkit.CheckpointFailed || checkpoint.FailureCode != "next_checkpoint_persist_failed" {
		t.Fatalf("old checkpoint = %s/%s, want failed next checkpoint persistence", checkpoint.Status, checkpoint.FailureCode)
	}
	run := getLifecycleAgentRun(t, server.runs, created.AgentRunID)
	if run.Summary.ToolCalls != 0 || len(run.Summary.UsedTools) != 0 {
		t.Fatalf("tool execution summary = %+v, want zero tool calls", run.Summary)
	}
}

func createToolApprovalWorkflow(t *testing.T, server *Server, id string) workflowResponse {
	t.Helper()
	created := doJSON[workflowResponse](t, server.Handler(), http.MethodPost, "/workflows", map[string]any{
		"id":    id,
		"input": "Review the approval-gated draft.",
		"task_profile": map[string]any{
			"needs_tools": true,
		},
	})
	if created.Status != string(workflowkit.StatusWaitingApproval) || created.AgentApproval == nil || len(created.AgentApproval.Tools) != 1 {
		t.Fatalf("tool workflow = %#v, want one pending tool approval", created)
	}
	return created
}

func agentApprovalRequestForTest(t *testing.T, handler http.Handler, workflowID string, body any, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal agent approval request: %v", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/workflows/"+workflowID+"/agent-approve", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", authorization)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type testApprovalCipher struct {
	encryptAAD [][]byte
}

type blockingFirstLeaseCheckpointStore struct {
	runkit.CheckpointStore
	acquired chan struct{}
	release  chan struct{}
	once     sync.Once
}

type createCheckpointErrorStore struct {
	runkit.CheckpointStore
	err error
}

func (s *createCheckpointErrorStore) CreateCheckpoint(context.Context, runkit.ApprovalCheckpoint) error {
	return s.err
}

func (s *blockingFirstLeaseCheckpointStore) ApproveAndLease(ctx context.Context, request runkit.ApprovalLeaseRequest) (runkit.ApprovalCheckpoint, error) {
	checkpoint, err := s.CheckpointStore.ApproveAndLease(ctx, request)
	if err != nil {
		return runkit.ApprovalCheckpoint{}, err
	}
	s.once.Do(func() {
		close(s.acquired)
		<-s.release
	})
	return checkpoint, nil
}

func (c *testApprovalCipher) Encrypt(_ context.Context, plaintext, aad []byte) ([]byte, error) {
	c.encryptAAD = append(c.encryptAAD, append([]byte(nil), aad...))
	return append([]byte("test:"), plaintext...), nil
}

func (c *testApprovalCipher) Decrypt(_ context.Context, ciphertext, aad []byte) ([]byte, error) {
	if len(aad) == 0 || len(ciphertext) < len("test:") || string(ciphertext[:len("test:")]) != "test:" {
		return nil, errors.New("test cipher rejected ciphertext")
	}
	return append([]byte(nil), ciphertext[len("test:"):]...), nil
}

func TestRepeatedToolApprovalsRequireTheCurrentCheckpoint(t *testing.T) {
	s, err := NewServer(Config{RuntimeHome: t.TempDir(), AgentApprovalCipher: &testApprovalCipher{}, ApprovalAuthenticator: testApprovalAuthenticator{identity: ApprovalIdentity{Subject: "reviewer"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	created := createToolApprovalWorkflow(t, s, "multiple-pauses")
	resumer := &pendingAgainLifecycleResumer{}
	s.agentApprovals.runner = resumer
	post := func(id string, pending agentApprovalPendingTool, allow bool, want int) {
		t.Helper()
		body := map[string]any{"resolutions": []map[string]any{{"index": pending.Index, "tool_call_id": pending.ToolCallID, "tool": pending.Tool, "allowed": allow}}}
		if id != "" {
			body["checkpoint_id"] = id
		}
		rr := agentApprovalRequestForTest(t, s.Handler(), created.ID, body, "Bearer test")
		if rr.Code != want {
			t.Fatalf("allow=%t: status %d, want %d: %s", allow, rr.Code, want, rr.Body.String())
		}
	}
	current := func() *agentApprovalResponse {
		t.Helper()
		run, err := s.workflows.Get(t.Context(), created.ID)
		if err != nil {
			t.Fatal(err)
		}
		a := agentApprovalFromMetadata(run.Metadata)
		if a == nil {
			t.Fatal("expected pending tools")
		}
		return a
	}
	first := created.AgentApproval
	wrong := first.Tools[0]
	wrong.ToolCallID = "other"
	post("", wrong, false, http.StatusBadRequest)
	post("", first.Tools[0], true, http.StatusAccepted)
	second := current()
	post(second.CheckpointID, second.Tools[0], true, http.StatusAccepted)
	third := current()
	if second.CheckpointID == third.CheckpointID || second.Tools[0] != third.Tools[0] {
		t.Fatal("test requires reused tool identity across distinct checkpoints")
	}
	for _, allow := range []bool{false, true} {
		post(second.CheckpointID, second.Tools[0], allow, http.StatusConflict)
		post("", second.Tools[0], allow, http.StatusConflict)
	}
	if current().CheckpointID != third.CheckpointID || resumer.calls.Load() != 2 {
		t.Fatal("stale decision changed the third pause")
	}
	post(third.CheckpointID, third.Tools[0], false, http.StatusOK)
}
