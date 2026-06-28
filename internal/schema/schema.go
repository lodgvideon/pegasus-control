// Package schema defines the shared wire format for the pegasus-control API.
//
// These types are the public contract between pegasus-control, pegasus-ui, and
// any API client. They carry JSON tags and no business logic so the package can
// later be promoted to a versioned, importable module (pegasus/schema/v1)
// without dragging storage or runner concerns along with it.
package schema

import (
	"encoding/json"
	"time"
)

// Source describes where a load-test scenario comes from. For the MVP the only
// supported form is an inline definition, but modeling it as a struct (rather
// than a bare string) means we can add Path, URL, or GitRef variants later
// without breaking the JSON shape clients already depend on.
type Source struct {
	// Format identifies how Inline should be interpreted, e.g. "yaml".
	Format string `json:"format"`
	// Inline is the raw scenario definition handed to the pegasus CLI.
	Inline string `json:"inline"`
}

// Scenario is a named, stored load-test definition.
type Scenario struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Source    Source    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

// RunStatus is the lifecycle state of a single execution of a scenario.
type RunStatus string

const (
	// StatusPending means the run row exists but execution has not begun.
	StatusPending RunStatus = "pending"
	// StatusRunning means the pegasus subprocess is currently executing.
	StatusRunning RunStatus = "running"
	// StatusSucceeded means pegasus exited 0.
	StatusSucceeded RunStatus = "succeeded"
	// StatusFailed means pegasus exited non-zero, timed out, or was killed.
	StatusFailed RunStatus = "failed"
)

// Valid reports whether s is a recognized status value.
func (s RunStatus) Valid() bool {
	switch s {
	case StatusPending, StatusRunning, StatusSucceeded, StatusFailed:
		return true
	default:
		return false
	}
}

// Run is a single execution of a Scenario, plus its outcome.
type Run struct {
	ID         int64      `json:"id"`
	ScenarioID int64      `json:"scenario_id"`
	Status     RunStatus  `json:"status"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// Summary is the parsed pegasus result, present once the run has finished.
	Summary *Result `json:"summary,omitempty"`
	// ArtifactPath is the storage locator for the run's result artifact (the full
	// pegasus summary JSON), empty until the artifact has been persisted. Clients
	// fetch the bytes via GET /api/v1/runs/{id}/artifact rather than this path.
	ArtifactPath string `json:"artifact_path,omitempty"`
}

// Result is the parsed summary of a finished load test. It carries a few common
// typed metrics for convenience plus the full raw pegasus output, so clients
// that understand newer pegasus fields are never blocked by this struct lagging
// behind the CLI.
type Result struct {
	Requests   int64   `json:"requests"`
	Failures   int64   `json:"failures"`
	DurationMS int64   `json:"duration_ms"`
	RPS        float64 `json:"rps"`
	// Raw preserves the verbatim pegasus JSON summary for forward compatibility.
	Raw json.RawMessage `json:"raw,omitempty"`
}
