// Package runner executes the pegasus load-test CLI as a subprocess on behalf
// of the control plane. It streams the tool's output line-by-line, parses the
// final JSON summary, and enforces a graceful-then-forceful shutdown policy when
// the caller's context is cancelled.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/schema"
)

// GracePeriod is how long a running load test is allowed to drain after its
// context is cancelled before it is force-killed. It is a package var (not a
// parameter) to keep Run's signature small; tests shrink it, production leaves
// the default.
var GracePeriod = 5 * time.Second

// Run executes pegasus (located at bin) against scenario. Each line of combined
// stdout+stderr is passed to callback as it arrives (callback may be nil). The
// final JSON-object line emitted by pegasus, if any, is parsed into the
// returned Result; Raw always preserves that verbatim line.
//
// A non-nil error means the run did not complete successfully: a non-zero exit,
// a context cancellation/timeout, or a setup failure. The parsed Result is
// still returned in the non-zero-exit case, because pegasus emits its summary
// even when thresholds fail.
//
// Cancellation: when ctx is done the process is asked to terminate gracefully
// (SIGTERM where supported); if it is still alive after GracePeriod it is
// force-killed (SIGKILL). This is the same drain-then-kill pattern a container
// orchestrator uses on shutdown.
func Run(ctx context.Context, bin string, scenario schema.Source, callback func(line string)) (schema.Result, error) {
	scenarioPath, cleanup, err := writeScenario(scenario)
	if err != nil {
		return schema.Result{}, err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, bin, "run", "--format", "json", scenarioPath)
	// Override CommandContext's default kill-on-cancel with graceful escalation.
	cmd.Cancel = func() error { return terminate(cmd.Process) }
	cmd.WaitDelay = GracePeriod

	sink := &lineSink{callback: callback}
	// Assigning the SAME writer to both lets os/exec use a single copy
	// goroutine, so stdout and stderr lines never interleave mid-line.
	cmd.Stdout = sink
	cmd.Stderr = sink

	runErr := cmd.Run()
	sink.flush() // emit any trailing line that lacked a newline

	result := parseSummary(sink.lastJSON)

	if ctx.Err() != nil {
		return result, fmt.Errorf("pegasus run cancelled: %w", ctx.Err())
	}
	if runErr != nil {
		return result, fmt.Errorf("pegasus run failed: %w", runErr)
	}
	return result, nil
}

// writeScenario materializes an inline scenario into a temp file for the CLI to
// read, returning its path and a cleanup func. pegasus consumes a file, so even
// an inline definition is staged on disk.
func writeScenario(s schema.Source) (path string, cleanup func(), err error) {
	ext := s.Format
	if ext == "" {
		ext = "yaml"
	}
	f, err := os.CreateTemp("", "pegasus-scenario-*."+ext)
	if err != nil {
		return "", func() {}, fmt.Errorf("create scenario file: %w", err)
	}
	name := f.Name()
	if _, err := f.WriteString(s.Inline); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return "", func() {}, fmt.Errorf("write scenario file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", func() {}, fmt.Errorf("close scenario file: %w", err)
	}
	return name, func() { _ = os.Remove(name) }, nil
}

// terminate asks a process to stop gracefully. On platforms that don't support
// SIGTERM (Windows) the error is swallowed and nil returned, so os/exec's
// WaitDelay-driven force-kill still fires.
func terminate(p *os.Process) error {
	if p == nil {
		return nil
	}
	_ = p.Signal(syscall.SIGTERM)
	return nil
}

// lineSink is an io.Writer that splits incoming bytes into lines, forwards each
// completed line to callback, and remembers the last line that looks like a
// JSON object (the pegasus summary).
type lineSink struct {
	callback func(string)

	mu       sync.Mutex
	buf      []byte
	lastJSON string
}

func (s *lineSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		line := string(s.buf[:i])
		s.buf = s.buf[i+1:]
		s.handle(line)
	}
	return len(p), nil
}

// flush processes any buffered bytes not terminated by a newline.
func (s *lineSink) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) > 0 {
		s.handle(string(s.buf))
		s.buf = nil
	}
}

func (s *lineSink) handle(line string) {
	line = strings.TrimRight(line, "\r") // tolerate CRLF
	if s.callback != nil {
		s.callback(line)
	}
	if looksLikeJSONObject(line) {
		s.lastJSON = line
	}
}

func looksLikeJSONObject(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}")
}

// parseSummary turns the captured JSON line into a Result. Unparseable or empty
// input yields a zero Result — a missing summary is not itself an error.
func parseSummary(line string) schema.Result {
	if line == "" {
		return schema.Result{}
	}
	var r schema.Result
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		return schema.Result{}
	}
	r.Raw = json.RawMessage(line)
	return r
}
