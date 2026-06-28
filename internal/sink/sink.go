// Package sink persists the result artifact of a finished run — the full
// pegasus summary JSON plus any per-window metrics — and reads it back for the
// download endpoint. The MVP stores artifacts as plain files on local disk, but
// the Sink interface is the seam that lets a future S3 or object-store backend
// drop in without touching the API or storage layers.
package sink

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNotFound reports that no artifact exists for the requested run, letting the
// API translate a missing file into a clean 404 rather than a 500.
var ErrNotFound = errors.New("sink: artifact not found")

// Sink stores and retrieves the opaque artifact bytes for a run, keyed by run
// id. Save returns a backend-specific locator (a filesystem path today) that
// the caller persists alongside the run row for auditability.
type Sink interface {
	Save(ctx context.Context, runID int64, data []byte) (string, error)
	Load(ctx context.Context, runID int64) ([]byte, error)
}

// FileSink writes one JSON file per run into Dir, named run-<id>.json. The
// directory is created lazily on first Save, so callers need not pre-provision
// it.
type FileSink struct {
	Dir string
}

// path is the canonical on-disk location for a run's artifact.
func (f *FileSink) path(runID int64) string {
	return filepath.Join(f.Dir, fmt.Sprintf("run-%d.json", runID))
}

// Save writes data atomically: it streams to a temp file in the same directory
// and renames it into place, so a concurrent Load (the download endpoint) can
// never observe a partially written artifact. ctx is accepted for interface
// symmetry with network-backed sinks; local writes are not cancellable mid-call.
func (f *FileSink) Save(_ context.Context, runID int64, data []byte) (string, error) {
	if err := os.MkdirAll(f.Dir, 0o755); err != nil {
		return "", fmt.Errorf("sink: create dir: %w", err)
	}
	final := f.path(runID)

	tmp, err := os.CreateTemp(f.Dir, fmt.Sprintf("run-%d-*.tmp", runID))
	if err != nil {
		return "", fmt.Errorf("sink: create temp: %w", err)
	}
	tmpName := tmp.Name()
	// Best-effort cleanup if we bail before the rename succeeds.
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sink: write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("sink: close temp: %w", err)
	}
	if err := os.Rename(tmpName, final); err != nil {
		return "", fmt.Errorf("sink: commit artifact: %w", err)
	}
	return final, nil
}

// Load returns the stored artifact bytes for runID, or ErrNotFound if none has
// been written.
func (f *FileSink) Load(_ context.Context, runID int64) ([]byte, error) {
	data, err := os.ReadFile(f.path(runID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sink: read artifact: %w", err)
	}
	return data, nil
}
