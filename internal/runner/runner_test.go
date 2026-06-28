package runner_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/runner"
	"github.com/lodgvideon/pegasus-control/internal/schema"
)

// fakeSource is a stand-in for the pegasus CLI. It reads the scenario file
// (passed as the last argument by the runner) and branches on its content, so
// each test can request a behavior by writing the matching scenario.
const fakeSource = `package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	path := os.Args[len(os.Args)-1]
	data, _ := os.ReadFile(path)
	content := string(data)

	switch {
	case strings.Contains(content, "mode: hang"):
		for {
			time.Sleep(50 * time.Millisecond)
		}
	case strings.Contains(content, "mode: fail"):
		fmt.Fprintln(os.Stderr, "pegasus: scenario failed")
		os.Exit(3)
	default:
		fmt.Println("pegasus: starting load test")
		fmt.Println("pegasus: ramping up")
		fmt.Println(` + "`" + `{"requests":100,"failures":2,"duration_ms":3000,"rps":33.3}` + "`" + `)
		os.Exit(0)
	}
}
`

// fakePegasus is the path to the compiled fake CLI, built once in TestMain.
var fakePegasus string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "runner-fake")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mktemp:", err)
		os.Exit(1)
	}

	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(fakeSource), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write fake source:", err)
		os.Exit(1)
	}

	bin := filepath.Join(dir, "fakepegasus")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, src)
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build fake pegasus:", err)
		os.Exit(1)
	}
	fakePegasus = bin

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestRun_SuccessParsesSummaryAndStreams(t *testing.T) {
	var lines []string
	cb := func(l string) { lines = append(lines, l) }

	res, err := runner.Run(context.Background(), fakePegasus,
		schema.Source{Format: "yaml", Inline: "mode: ok"}, cb)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Requests != 100 || res.Failures != 2 || res.DurationMS != 3000 {
		t.Fatalf("summary mismatch: %+v", res)
	}
	if len(res.Raw) == 0 {
		t.Fatal("expected Raw summary to be preserved")
	}
	if joined := strings.Join(lines, "\n"); !strings.Contains(joined, "starting load test") {
		t.Fatalf("callback did not receive streamed progress lines: %q", lines)
	}
}

func TestRun_NonZeroExitReturnsError(t *testing.T) {
	_, err := runner.Run(context.Background(), fakePegasus,
		schema.Source{Inline: "mode: fail"}, nil)
	if err == nil {
		t.Fatal("expected error for non-zero exit")
	}
}

func TestRun_ContextTimeoutKills(t *testing.T) {
	old := runner.GracePeriod
	runner.GracePeriod = 200 * time.Millisecond
	defer func() { runner.GracePeriod = old }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := runner.Run(ctx, fakePegasus, schema.Source{Inline: "mode: hang"}, nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error for a timed-out run")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("run took too long to be killed: %v", elapsed)
	}
}

func TestRun_MissingBinary(t *testing.T) {
	_, err := runner.Run(context.Background(),
		filepath.Join(t.TempDir(), "does-not-exist"),
		schema.Source{Inline: "mode: ok"}, nil)
	if err == nil {
		t.Fatal("expected error for a missing binary")
	}
}
