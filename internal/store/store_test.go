package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lodgvideon/pegasus-control/internal/schema"
)

// newTestStore opens a fresh Store backed by a throwaway on-disk database.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := New(context.Background(), path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStore_ScenarioRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	in := schema.Scenario{
		Name:   "billing-smoke",
		Source: schema.Source{Format: "yaml", Inline: "rps: 10\nduration: 30s\n"},
	}
	got, err := st.CreateScenario(ctx, in)
	if err != nil {
		t.Fatalf("CreateScenario: %v", err)
	}
	if got.ID == 0 {
		t.Fatal("CreateScenario: expected non-zero ID")
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("CreateScenario: expected CreatedAt to be set")
	}
	if got.Name != in.Name || got.Source != in.Source {
		t.Fatalf("CreateScenario: round-trip mismatch: got %+v, want name=%q source=%+v", got, in.Name, in.Source)
	}

	fetched, err := st.GetScenario(ctx, got.ID)
	if err != nil {
		t.Fatalf("GetScenario: %v", err)
	}
	if fetched.Source.Inline != in.Source.Inline {
		t.Fatalf("GetScenario: source mismatch: got %q, want %q", fetched.Source.Inline, in.Source.Inline)
	}

	list, err := st.ListScenarios(ctx)
	if err != nil {
		t.Fatalf("ListScenarios: %v", err)
	}
	if len(list) != 1 || list[0].ID != got.ID {
		t.Fatalf("ListScenarios: got %d rows, want 1 containing id=%d", len(list), got.ID)
	}
}

func TestStore_RunLifecycle(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	sc, err := st.CreateScenario(ctx, schema.Scenario{Name: "s", Source: schema.Source{Format: "yaml", Inline: "x"}})
	if err != nil {
		t.Fatalf("CreateScenario: %v", err)
	}

	run, err := st.CreateRun(ctx, sc.ID)
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	if run.ID == 0 || run.ScenarioID != sc.ID {
		t.Fatalf("CreateRun: got %+v", run)
	}
	if run.Status != schema.StatusPending {
		t.Fatalf("CreateRun: status = %q, want %q", run.Status, schema.StatusPending)
	}

	if err := st.StartRun(ctx, run.ID); err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	result := &schema.Result{Requests: 100, Failures: 2, DurationMS: 3000, RPS: 33.3, Raw: json.RawMessage(`{"k":"v"}`)}
	if err := st.FinishRun(ctx, run.ID, schema.StatusSucceeded, result); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	got, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.Status != schema.StatusSucceeded {
		t.Fatalf("GetRun: status = %q, want %q", got.Status, schema.StatusSucceeded)
	}
	if got.FinishedAt == nil || got.FinishedAt.IsZero() {
		t.Fatal("GetRun: expected FinishedAt to be set")
	}
	if got.Summary == nil || got.Summary.Requests != 100 || got.Summary.Failures != 2 {
		t.Fatalf("GetRun: summary mismatch: %+v", got.Summary)
	}
}

func TestStore_NotFound(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	if _, err := st.GetScenario(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetScenario(missing): err = %v, want ErrNotFound", err)
	}
	if _, err := st.GetRun(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRun(missing): err = %v, want ErrNotFound", err)
	}
}

func TestStore_CreateRun_UnknownScenario(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	// Foreign-key enforcement should reject a run for a scenario that does not exist.
	if _, err := st.CreateRun(ctx, 12345); err == nil {
		t.Fatal("CreateRun(unknown scenario): expected error, got nil")
	}
}
