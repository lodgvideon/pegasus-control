// Package api wires the pegasus-control HTTP endpoints to the store and runner.
// Handlers speak JSON only; auth is injected as middleware so this package stays
// independent of the token scheme.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/runner"
	"github.com/lodgvideon/pegasus-control/internal/schema"
	"github.com/lodgvideon/pegasus-control/internal/store"
)

// API holds the dependencies shared by all handlers.
type API struct {
	store      *store.Store
	bin        string        // path to the pegasus CLI
	runTimeout time.Duration // max wall-clock per run before cancellation
}

// New constructs an API. bin is the pegasus binary; runTimeout bounds each run.
func New(st *store.Store, bin string, runTimeout time.Duration) *API {
	return &API{store: st, bin: bin, runTimeout: runTimeout}
}

// Handler returns the full router. /healthz is public; everything under /api/ is
// wrapped by the supplied auth middleware. Mounting the protected routes in a
// child mux keeps the auth boundary in one obvious place.
func (a *API) Handler(authMW func(http.Handler) http.Handler) http.Handler {
	protected := http.NewServeMux()
	protected.HandleFunc("POST /api/v1/scenarios", a.createScenario)
	protected.HandleFunc("GET /api/v1/scenarios", a.listScenarios)
	protected.HandleFunc("POST /api/v1/runs", a.createRun)
	protected.HandleFunc("GET /api/v1/runs/{id}", a.getRun)

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", a.healthz)
	root.Handle("/api/", authMW(protected))
	return root
}

// ---- request DTOs ----------------------------------------------------------

type createScenarioRequest struct {
	Name   string        `json:"name"`
	Source schema.Source `json:"source"`
}

type createRunRequest struct {
	ScenarioID int64 `json:"scenario_id"`
}

// ---- handlers --------------------------------------------------------------

func (a *API) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) createScenario(w http.ResponseWriter, r *http.Request) {
	var req createScenarioRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Name == "" || req.Source.Inline == "" {
		writeError(w, http.StatusBadRequest, "name and source.inline are required")
		return
	}
	sc, err := a.store.CreateScenario(r.Context(), schema.Scenario{Name: req.Name, Source: req.Source})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create scenario")
		return
	}
	writeJSON(w, http.StatusCreated, sc)
}

func (a *API) listScenarios(w http.ResponseWriter, r *http.Request) {
	scenarios, err := a.store.ListScenarios(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list scenarios")
		return
	}
	if scenarios == nil {
		scenarios = []schema.Scenario{} // serialize as [] not null
	}
	writeJSON(w, http.StatusOK, scenarios)
}

func (a *API) createRun(w http.ResponseWriter, r *http.Request) {
	var req createRunRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.ScenarioID == 0 {
		writeError(w, http.StatusBadRequest, "scenario_id is required")
		return
	}

	// Confirm the scenario exists (and grab its source for the runner) before
	// creating a run row, so a bad id is a clean 404 rather than a dangling run.
	scenario, err := a.store.GetScenario(r.Context(), req.ScenarioID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "scenario not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load scenario")
		return
	}

	run, err := a.store.CreateRun(r.Context(), scenario.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create run")
		return
	}

	// Execute asynchronously: the load test outlives this request, so it runs in
	// a goroutine and the client polls GET /runs/{id} for progress.
	go a.executeRun(run, scenario.Source)

	writeJSON(w, http.StatusAccepted, run) // 202: accepted, not yet complete
}

func (a *API) getRun(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid run id")
		return
	}
	run, err := a.store.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load run")
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// executeRun drives one load test to completion in the background. It uses a
// fresh, timeout-bounded context detached from the originating HTTP request
// (which has already returned). Crucially, the terminal store write uses a
// SEPARATE context: if the run is cancelled by runTimeout, the run's own context
// is already dead and would reject the FinishRun write, losing the outcome.
func (a *API) executeRun(run schema.Run, src schema.Source) {
	ctx, cancel := context.WithTimeout(context.Background(), a.runTimeout)
	defer cancel()

	if err := a.store.StartRun(ctx, run.ID); err != nil {
		log.Printf("run %d: start: %v", run.ID, err)
	}

	result, runErr := runner.Run(ctx, a.bin, src, nil)

	status := schema.StatusSucceeded
	if runErr != nil {
		status = schema.StatusFailed
		log.Printf("run %d: %v", run.ID, runErr)
	}

	// Only persist a summary if pegasus actually produced one.
	var summary *schema.Result
	if len(result.Raw) > 0 {
		summary = &result
	}

	// Detached context so a cancelled run can still record its final status.
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer finishCancel()
	if err := a.store.FinishRun(finishCtx, run.ID, status, summary); err != nil {
		log.Printf("run %d: finish: %v", run.ID, err)
	}
}

// ---- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decodeJSON decodes the request body into dst, writing a 400 and returning
// false on failure. Unknown fields are rejected to catch client typos early.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}
