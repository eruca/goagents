package workflowkit_test

import (
	"errors"
	"testing"

	"github.com/eruca/goagents/workflowkit"
	"github.com/eruca/goagents/workflowkit/storetest"
)

func TestMemoryStoreConformance(t *testing.T) {
	storetest.RunStoreConformance(t, func(t *testing.T) workflowkit.Store {
		return workflowkit.NewMemoryStore()
	})
}

func TestMemoryQueueRecoveryStoreConformance(t *testing.T) {
	storetest.RunQueueRecoveryStoreConformance(t, func(t *testing.T) workflowkit.Store {
		return workflowkit.NewMemoryStore()
	})
}

func TestMemoryWorkflowQueryStoreConformance(t *testing.T) {
	storetest.RunWorkflowQueryStoreConformance(t, func(t *testing.T) workflowkit.Store {
		return workflowkit.NewMemoryStore()
	})
}

func TestMemoryStoreRollsBackNestedMetadata(t *testing.T) {
	ctx := t.Context()
	store := workflowkit.NewMemoryStore()
	run := workflowkit.WorkflowRun{ID: "rollback", Status: workflowkit.StatusPending, Metadata: map[string]any{"state": map[string]any{"count": 1}}}
	if err := store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	abort := errors.New("do not commit")
	_, err := store.Update(ctx, run.ID, func(current workflowkit.WorkflowRun) (workflowkit.WorkflowRun, error) {
		current.Metadata["state"].(map[string]any)["count"] = 2
		return current, abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, run.ID)
	if err != nil || got.Metadata["state"].(map[string]any)["count"] != 1 {
		t.Fatalf("rollback leaked: %v, %v", got.Metadata, err)
	}
}
