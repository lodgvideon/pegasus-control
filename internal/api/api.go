// Package api wires the pegasus-control HTTP endpoints to the store and runner.
// Handlers speak JSON only; auth is injected as middleware so this package stays
// independent of the token scheme.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/notify"
	"github.com/lodgvideon/pegasus-control/internal/runner"
	"github.com/lodgvideon/pegasus-control/internal/schema"
	"github.com/lodgvideon/pegasus-control/internal/sink"
	"github.com/lodgvideon/pegasus-control/internal/store"
)

// API holds the dependencies shared by all handlers.
type API struct {
	store      *store.Store
	bin        string        // path to the pegasus CLI
	runTimeout time.Duration // max wall-clock per run before cancellation

	notifier  notify.Notifier // chat webhook; defaults to a no-op
	sink      sink.Sink       // artifact storage; nil disables the feature
	dashboard string          // base URL for run links in notifications
}

// Option configures optional API dependencies. Using variadic options keeps the
// original three-argument New call compiling unchanged while letting new
// features (notify, artifacts) opt in without a signature churn.
type Option func(*API)

// WithNotifier wires a chat notifier called after each run completes.
func WithNotifier(n notify.Notifier) Option {
	return func(a *API) {
		if n != nil {
			a.notifier = n
		}
	}
}

// WithSink enables result-artifact persistence and the download endpoint.
func WithSink(s sink.Sink) Option { return func(a *API) { a.sink = s } }

// WithDashboardBaseURL sets the base used to build absolute run links in
// notifications, e.g. "https://ctl.example" yields ".../runs/42".
func WithDashboardBaseURL(base string) Option {
	return func(a *API) { a.dashboard = strings.TrimRight(base, "/") }
}

// New constructs an API. bin is the pegasus binary; runTimeout bounds each run.
// Optional behavior (notifications, artifacts) is supplied via Options; absent
// those, notifications are no-ops and the artifact endpoint reports 404.
func New(st *store.Store, bin string, runTimeout time.Duration, opts ...Option) *API {
	a := &API{
		store:      st,
		bin:        bin,
		runTimeout: runTimeout,
		notifier:   notify.Nop{}, // never nil, so executeRun needs no guard
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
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
	protected.HandleFunc("GET /api/v1/runs/{id}/artifact", a.getArtifact)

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
	go a.executeRun(run, scenario)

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

// getArtifact streams a run's stored result artifact. It 404s when artifacts are
// disabled, the run is unknown, or no artifact has been written yet (e.g. the
// run is still in flight or produced no output). The body is served verbatim as
// application/json — it is the raw pegasus summary captured at finish time.
func (a *API) getArtifact(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid run id")
		return
	}
	if a.sink == nil {
		writeError(w, http.StatusNotFound, "artifacts are not enabled")
		return
	}
	data, err := a.sink.Load(r.Context(), id)
	if errors.Is(err, sink.ErrNotFound) {
		writeError(w, http.StatusNotFound, "artifact not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load artifact")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// executeRun drives one load test to completion in the background. It uses a
// fresh, timeout-bounded context detached from the originating HTTP request
// (which has already returned). Crucially, the terminal store write uses a
// SEPARATE context: if the run is cancelled by runTimeout, the run's own context
// is already dead and would reject the FinishRun write, losing the outcome.
//
// After the run is recorded it performs two best-effort side effects — persist
// the result artifact and fire a chat notification — neither of which may alter
// the run's outcome if it fails.
func (a *API) executeRun(run schema.Run, scenario schema.Scenario) {
	ctx, cancel := context.WithTimeout(context.Background(), a.runTimeout)
	defer cancel()

	if err := a.store.StartRun(ctx, run.ID); err != nil {
		log.Printf("run %d: start: %v", run.ID, err)
	}

	result, runErr := runner.Run(ctx, a.bin, scenario.Source, nil)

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

	// Detached context so a cancelled run can still record its final status,
	// store its artifact, and report. Reused for all terminal bookkeeping.
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer finishCancel()
	if err := a.store.FinishRun(finishCtx, run.ID, status, summary); err != nil {
		log.Printf("run %d: finish: %v", run.ID, err)
	}

	a.persistArtifact(finishCtx, run.ID, summary)
	a.fireNotification(run.ID, scenario.Name, status, summary)
}

// persistArtifact stores the verbatim pegasus summary JSON as the run's result
// artifact and records its locator on the run row. It is a no-op when the sink
// is disabled or the run produced no output. Failures are logged, never fatal.
func (a *API) persistArtifact(ctx context.Context, runID int64, summary *schema.Result) {
	if a.sink == nil || summary == nil || len(summary.Raw) == 0 {
		return
	}
	path, err := a.sink.Save(ctx, runID, summary.Raw)
	if err != nil {
		log.Printf("run %d: save artifact: %v", runID, err)
		return
	}
	if err := a.store.SetRunArtifact(ctx, runID, path); err != nil {
		log.Printf("run %d: record artifact path: %v", runID, err)
	}
}

// fireNotification dispatches the finished-run event to the notifier on its own
// goroutine with an independent timeout, so a slow or unreachable webhook never
// delays the run goroutine returning. A nil/no-op notifier still runs the
// goroutine but returns immediately.
func (a *API) fireNotification(runID int64, scenarioName string, status schema.RunStatus, summary *schema.Result) {
	event := notify.Event{
		ScenarioName: scenarioName,
		RunID:        runID,
		Status:       notifyStatus(status, summary),
		DashboardURL: a.runURL(runID),
	}
	if summary != nil {
		event.Iterations = summary.Requests
		event.DurationMs = summary.DurationMS
		event.RPS = summary.RPS
		// P95Ms is not part of the typed Result yet; it stays zero until pegasus
		// surfaces a percentile we promote into schema.Result.
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.notifier.Notify(ctx, event); err != nil {
			log.Printf("run %d: notify: %v", runID, err)
		}
	}()
}

// notifyStatus maps the internal two-state run status onto the notification
// vocabulary. A failed run that still produced a summary is a "failed" run
// (pegasus ran, thresholds were not met); a failed run with no summary is an
// "error" (the harness itself broke before emitting results).
func notifyStatus(status schema.RunStatus, summary *schema.Result) string {
	switch {
	case status == schema.StatusSucceeded:
		return "passed"
	case summary != nil:
		return "failed"
	default:
		return "error"
	}
}

// runURL builds the dashboard link for a run, absolute when a base is
// configured and root-relative otherwise.
func (a *API) runURL(runID int64) string {
	return fmt.Sprintf("%s/runs/%d", a.dashboard, runID)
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
