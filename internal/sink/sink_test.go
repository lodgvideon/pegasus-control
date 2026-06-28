package sink_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lodgvideon/pegasus-control/internal/sink"
)

func TestFileSink_RoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	fs := &sink.FileSink{Dir: dir}

	data := []byte(`{"requests":100,"failures":2,"windows":[{"t":1,"rps":33.3}]}`)
	path, err := fs.Save(ctx, 7, data)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The returned path should be the conventional run-<id>.json under Dir and
	// should actually exist on disk.
	if want := filepath.Join(dir, "run-7.json"); path != want {
		t.Fatalf("Save path = %q, want %q", path, want)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("artifact not on disk: %v", err)
	}

	got, err := fs.Load(ctx, 7)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("Load round-trip mismatch:\n got=%s\nwant=%s", got, data)
	}
}

func TestFileSink_SaveCreatesDir(t *testing.T) {
	ctx := context.Background()
	// Point Dir at a path that does not exist yet; Save must create it.
	dir := filepath.Join(t.TempDir(), "nested", "artifacts")
	fs := &sink.FileSink{Dir: dir}

	if _, err := fs.Save(ctx, 1, []byte(`{}`)); err != nil {
		t.Fatalf("Save into missing dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "run-1.json")); err != nil {
		t.Fatalf("expected artifact created: %v", err)
	}
}

func TestFileSink_LoadMissingIsNotFound(t *testing.T) {
	ctx := context.Background()
	fs := &sink.FileSink{Dir: t.TempDir()}

	_, err := fs.Load(ctx, 404)
	if !errors.Is(err, sink.ErrNotFound) {
		t.Fatalf("Load(missing): err = %v, want ErrNotFound", err)
	}
}

func TestFileSink_OverwriteIsIdempotent(t *testing.T) {
	ctx := context.Background()
	fs := &sink.FileSink{Dir: t.TempDir()}

	if _, err := fs.Save(ctx, 3, []byte(`{"v":1}`)); err != nil {
		t.Fatalf("first Save: %v", err)
	}
	if _, err := fs.Save(ctx, 3, []byte(`{"v":2}`)); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	got, err := fs.Load(ctx, 3)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if string(got) != `{"v":2}` {
		t.Fatalf("overwrite mismatch: got %s, want {\"v\":2}", got)
	}
}
