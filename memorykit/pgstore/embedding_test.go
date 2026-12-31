package pgstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/eruca/goagents/memorykit"
	pgvector "github.com/pgvector/pgvector-go"
)

const (
	embeddingIDActive    = "62000000-0000-4000-8000-000000000001"
	embeddingIDCandidate = "62000000-0000-4000-8000-000000000002"
	embeddingIDInactive  = "62000000-0000-4000-8000-000000000003"
)

func TestEmbeddingPendingPutCorrectAndErase(t *testing.T) {
	store := openIsolatedSchemaStore(t)
	now := time.Date(2026, 7, 21, 13, 0, 0, 0, time.UTC)
	scope := memorykit.Scope{TenantID: conformanceTenantID, SubjectType: memorykit.SubjectProject, SubjectID: "project-embedding"}
	active := queryCreateRequest(embeddingIDActive, scope, memorykit.StatusActive, "embedding.active", "active content", now, 70)
	createQueryMemory(t, store, active)
	createQueryMemory(t, store, queryCreateRequest(embeddingIDCandidate, scope, memorykit.StatusCandidate, "embedding.candidate", "candidate content", now, 70))
	createQueryMemory(t, store, queryCreateRequest(embeddingIDInactive, scope, memorykit.StatusInactive, "embedding.inactive", "inactive content", now, 70))

	pending, err := store.PendingEmbeddings(context.Background(), memorykit.PendingEmbeddingQuery{ProfileID: "test-3d", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].MemoryID != active.ID || pending[0].Scope != scope ||
		pending[0].Content != active.Content || pending[0].ContentHash != contentDigest(active.Content) || pending[0].Version != 1 {
		t.Fatalf("pending embeddings = %#v", pending)
	}

	put := memorykit.PutEmbeddingRequest{
		MemoryID: active.ID, Scope: scope, ProfileID: "test-3d", ContentHash: contentDigest(active.Content),
		Dimensions: 3, Vector: []float32{1, 0, 0}, EmbeddedAt: now,
	}
	if err := store.PutEmbedding(context.Background(), put); err != nil {
		t.Fatal(err)
	}
	pending, err = store.PendingEmbeddings(context.Background(), memorykit.PendingEmbeddingQuery{ProfileID: "test-3d", Limit: 10})
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after Put = %#v, %v", pending, err)
	}

	corrected, err := store.Correct(context.Background(), memorykit.CorrectRequest{
		Command: memorykit.VersionedCommand{Scope: scope, ID: active.ID, ExpectedVersion: 1, Actor: "embedding-test", Reason: "new content", Now: now.Add(time.Minute)},
		Content: "corrected content", ValidFrom: active.ValidFrom, Importance: active.Importance, Confidence: active.Confidence,
		Sources: active.Sources,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutEmbedding(context.Background(), put); !errors.Is(err, memorykit.ErrConflict) {
		t.Fatalf("stale PutEmbedding error = %v, want ErrConflict", err)
	}
	staleRecall, err := store.SearchCandidates(context.Background(), memorykit.CandidateQuery{
		Scope: scope, Text: "corrected", QueryVector: []float32{1, 0, 0}, Now: now.Add(time.Minute),
		VectorLimit: 1, MinVectorSimilarity: 0.5, EmbeddingProfileID: "test-3d", EmbeddingDimensions: 3,
	})
	if err != nil || len(staleRecall.Vector) != 0 {
		t.Fatalf("stale embedding remained recallable: %#v, %v", staleRecall.Vector, err)
	}
	pending, err = store.PendingEmbeddings(context.Background(), memorykit.PendingEmbeddingQuery{ProfileID: "test-3d", Limit: 10})
	if err != nil || len(pending) != 1 || pending[0].ContentHash != contentDigest(corrected.Content) || pending[0].Version != corrected.Version {
		t.Fatalf("pending after Correct = %#v, %v", pending, err)
	}
	put.ContentHash = contentDigest(corrected.Content)
	put.EmbeddedAt = now.Add(2 * time.Minute)
	if err := store.PutEmbedding(context.Background(), put); err != nil {
		t.Fatal(err)
	}

	foreign := put
	foreign.Scope.SubjectID = "project-foreign"
	if err := store.PutEmbedding(context.Background(), foreign); !errors.Is(err, memorykit.ErrConflict) {
		t.Fatalf("foreign-scope PutEmbedding error = %v, want ErrConflict", err)
	}
	if err := store.Erase(context.Background(), memorykit.VersionedCommand{
		Scope: scope, ID: active.ID, ExpectedVersion: corrected.Version,
		Actor: "embedding-test", Reason: "erase", Now: now.Add(3 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.db.QueryRowContext(context.Background(), "SELECT count(*) FROM memory_embeddings WHERE memory_id = $1", active.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("embedding count after erase = %d, %v", count, err)
	}
	pending, err = store.PendingEmbeddings(context.Background(), memorykit.PendingEmbeddingQuery{ProfileID: "test-3d", Limit: 10})
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after erase = %#v, %v", pending, err)
	}
}

func TestEmbeddingValidationAndDefensiveCopies(t *testing.T) {
	store := openIsolatedSchemaStore(t)
	now := time.Date(2026, 7, 21, 14, 0, 0, 0, time.UTC)
	scope := memorykit.Scope{TenantID: conformanceTenantID, SubjectType: memorykit.SubjectProject, SubjectID: "project-embedding-validation"}
	request := queryCreateRequest(embeddingIDActive, scope, memorykit.StatusActive, "embedding.active", "active content", now, 70)
	createQueryMemory(t, store, request)

	for name, query := range map[string]memorykit.PendingEmbeddingQuery{
		"blank profile": {Limit: 1},
		"wrong profile": {ProfileID: "other-3d", Limit: 1},
		"zero limit":    {ProfileID: "test-3d"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := store.PendingEmbeddings(context.Background(), query); err == nil {
				t.Fatalf("PendingEmbeddings(%#v) succeeded", query)
			}
		})
	}

	valid := memorykit.PutEmbeddingRequest{
		MemoryID: request.ID, Scope: scope, ProfileID: "test-3d", ContentHash: contentDigest(request.Content),
		Dimensions: 3, Vector: []float32{1, 0, 0}, EmbeddedAt: now,
	}
	checks := map[string]func(*memorykit.PutEmbeddingRequest){
		"noncanonical id": func(value *memorykit.PutEmbeddingRequest) { value.MemoryID = "not-a-uuid" },
		"invalid scope":   func(value *memorykit.PutEmbeddingRequest) { value.Scope.SubjectID = "" },
		"wrong profile":   func(value *memorykit.PutEmbeddingRequest) { value.ProfileID = "other-3d" },
		"wrong dimensions": func(value *memorykit.PutEmbeddingRequest) {
			value.Dimensions = 2
		},
		"wrong vector length": func(value *memorykit.PutEmbeddingRequest) { value.Vector = []float32{1, 0} },
		"nonfinite vector":    func(value *memorykit.PutEmbeddingRequest) { value.Vector[0] = float32(math.NaN()) },
	}
	for name, mutate := range checks {
		t.Run(name, func(t *testing.T) {
			request := valid
			request.Vector = append([]float32(nil), valid.Vector...)
			mutate(&request)
			if err := store.PutEmbedding(context.Background(), request); err == nil {
				t.Fatalf("PutEmbedding(%#v) succeeded", request)
			}
		})
	}

	vector := append([]float32(nil), valid.Vector...)
	valid.Vector = vector
	if err := store.PutEmbedding(context.Background(), valid); err != nil {
		t.Fatal(err)
	}
	vector[0] = 0
	var stored []float32
	if err := store.db.QueryRowContext(context.Background(), "SELECT embedding FROM memory_embeddings WHERE memory_id = $1", request.ID).Scan((*vectorScanner)(&stored)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, []float32{1, 0, 0}) {
		t.Fatalf("stored embedding aliased caller vector: %v", stored)
	}
}

func contentDigest(content string) string {
	digest := sha256.Sum256([]byte(content))
	return hex.EncodeToString(digest[:])
}

// vectorScanner keeps the assertion independent of pgvector's exported representation.
type vectorScanner []float32

func (vector *vectorScanner) Scan(src any) error {
	var decoded pgvector.Vector
	if err := decoded.Scan(src); err != nil {
		return err
	}
	*vector = append((*vector)[:0], decoded.Slice()...)
	return nil
}

func TestVectorRecallSkipsStoredZeroNormEmbeddings(t *testing.T) {
	store := openIsolatedSchemaStore(t)
	now := time.Date(2026, 7, 21, 13, 0, 0, 0, time.UTC)
	scope := memorykit.Scope{TenantID: conformanceTenantID, SubjectType: memorykit.SubjectProject, SubjectID: "project-zero-norm"}
	good := queryCreateRequest("62000000-0000-4000-8000-000000000011", scope, memorykit.StatusActive, "embedding.good", "good content", now, 70)
	zero := queryCreateRequest("62000000-0000-4000-8000-000000000012", scope, memorykit.StatusActive, "embedding.zero", "zero content", now, 70)
	createQueryMemory(t, store, good)
	createQueryMemory(t, store, zero)
	if err := store.PutEmbedding(context.Background(), memorykit.PutEmbeddingRequest{
		MemoryID: good.ID, Scope: scope, ProfileID: "test-3d", ContentHash: contentDigest(good.Content),
		Dimensions: 3, Vector: []float32{1, 0, 0}, EmbeddedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	zeroPut := memorykit.PutEmbeddingRequest{
		MemoryID: zero.ID, Scope: scope, ProfileID: "test-3d", ContentHash: contentDigest(zero.Content),
		Dimensions: 3, Vector: []float32{0, 0, 0}, EmbeddedAt: now,
	}
	if err := store.PutEmbedding(context.Background(), zeroPut); !errors.Is(err, memorykit.ErrInvalidMemory) {
		t.Fatalf("PutEmbedding(zero vector) error = %v, want ErrInvalidMemory", err)
	}
	// A row written before zero vectors were rejected.
	if _, err := store.db.ExecContext(context.Background(), `
		INSERT INTO memory_embeddings (memory_id, embedding_profile_id, dimension, content_hash, embedding, embedded_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		zero.ID, "test-3d", 3, contentDigest(zero.Content), pgvector.NewVector([]float32{0, 0, 0}), now); err != nil {
		t.Fatal(err)
	}

	got, err := store.SearchCandidates(context.Background(), memorykit.CandidateQuery{
		Scope: scope, QueryVector: []float32{1, 0, 0}, Now: now,
		VectorLimit: 5, MinVectorSimilarity: 0.5, EmbeddingProfileID: "test-3d", EmbeddingDimensions: 3,
	})
	if err != nil || len(got.Vector) != 1 || got.Vector[0].Memory.ID != good.ID {
		t.Fatalf("vector recall = %#v, %v; want only the good memory", got.Vector, err)
	}
}
func TestStoreCountsPendingEmbeddings(t *testing.T) {
	store := openIsolatedSchemaStore(t)
	ctx := context.Background()
	now := time.Date(2026, 7, 27, 13, 0, 0, 0, time.UTC)
	// The backlog is global; other tenants' rows in a shared test database
	// are part of the baseline.
	baseline := postgresPendingEmbeddingCount(t, store)
	scope := memorykit.Scope{
		TenantID:    conformanceTenantID,
		SubjectType: memorykit.SubjectProject,
		SubjectID:   "project-embedding-backlog",
	}
	active := queryCreateRequest(
		embeddingIDActive,
		scope,
		memorykit.StatusActive,
		"embedding.backlog.active",
		"active backlog content",
		now,
		70,
	)
	createQueryMemory(t, store, active)
	createQueryMemory(t, store, queryCreateRequest(
		embeddingIDInactive,
		scope,
		memorykit.StatusInactive,
		"embedding.backlog.inactive",
		"inactive backlog content",
		now,
		70,
	))

	assertPostgresPendingEmbeddingCount(t, store, baseline+1)
	put := memorykit.PutEmbeddingRequest{
		MemoryID: active.ID, Scope: scope, ProfileID: "test-3d",
		ContentHash: contentDigest(active.Content), Dimensions: 3,
		Vector: []float32{1, 0, 0}, EmbeddedAt: now,
	}
	if err := store.PutEmbedding(ctx, put); err != nil {
		t.Fatal(err)
	}
	assertPostgresPendingEmbeddingCount(t, store, baseline+0)

	if _, err := store.db.ExecContext(ctx,
		"UPDATE memory_embeddings SET dimension = 2 WHERE memory_id = $1",
		active.ID,
	); err != nil {
		t.Fatal(err)
	}
	assertPostgresPendingEmbeddingCount(t, store, baseline+1)

	if _, err := store.db.ExecContext(ctx,
		"UPDATE memory_embeddings SET dimension = 3, content_hash = 'stale' WHERE memory_id = $1",
		active.ID,
	); err != nil {
		t.Fatal(err)
	}
	assertPostgresPendingEmbeddingCount(t, store, baseline+1)

	if err := store.PutEmbedding(ctx, put); err != nil {
		t.Fatal(err)
	}
	assertPostgresPendingEmbeddingCount(t, store, baseline+0)
}

func assertPostgresPendingEmbeddingCount(t *testing.T, store *Store, want int64) {
	t.Helper()
	if got := postgresPendingEmbeddingCount(t, store); got != want {
		t.Fatalf("CountPendingEmbeddings() = %d, want %d", got, want)
	}
}

func postgresPendingEmbeddingCount(t *testing.T, store *Store) int64 {
	t.Helper()
	got, err := store.CountPendingEmbeddings(context.Background(), memorykit.EmbeddingBacklogQuery{
		ProfileID: "test-3d",
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCountPendingEmbeddingsRejectsForeignProfile(t *testing.T) {
	store := openIsolatedSchemaStore(t)
	_, err := store.CountPendingEmbeddings(context.Background(), memorykit.EmbeddingBacklogQuery{ProfileID: "other-profile"})
	if !errors.Is(err, memorykit.ErrInvalidMemory) {
		t.Fatalf("CountPendingEmbeddings(other profile) = %v, want ErrInvalidMemory", err)
	}
}
