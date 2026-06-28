package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/api"
	"github.com/lodgvideon/pegasus-control/internal/auth"
	"github.com/lodgvideon/pegasus-control/internal/schema"
	"github.com/lodgvideon/pegasus-control/internal/store"
)

// A minimal fake pegasus: emit a JSON summary and exit 0.
const fakeSource = `package main

import "fmt"

func main() {
	fmt.Println("pegasus: running")
	fmt.Println(` + "`" + `{"requests":100,"failures":2,"duration_ms":3000,"rps":33.3}` + "`" + `)
}
`

var fakePegasus string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "api-fake")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mktemp:", err)
		os.Exit(1)
	}
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(fakeSource), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write fake:", err)
		os.Exit(1)
	}
	bin := filepath.Join(dir, "fakepegasus")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, src)
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build fake:", err)
		os.Exit(1)
	}
	fakePegasus = bin

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// identity is a no-op middleware used to isolate API behavior from auth.
func identity(next http.Handler) http.Handler { return next }

func newServer(t *testing.T, mw func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	st, err := store.New(context.Background(), filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := api.New(st, fakePegasus, 30*time.Second)
	srv := httptest.NewServer(a.Handler(mw))
	t.Cleanup(srv.Close)
	return srv
}

func postJSON(t *testing.T, url string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	return resp
}

func TestAPI_ScenarioCreateAndList(t *testing.T) {
	srv := newServer(t, identity)

	resp := postJSON(t, srv.URL+"/api/v1/scenarios", map[string]any{
		"name":   "billing-smoke",
		"source": map[string]string{"format": "yaml", "inline": "rps: 10"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create scenario: status %d, want 201", resp.StatusCode)
	}
	var created schema.Scenario
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == 0 || created.Name != "billing-smoke" {
		t.Fatalf("unexpected created scenario: %+v", created)
	}

	listResp, err := http.Get(srv.URL + "/api/v1/scenarios")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	defer listResp.Body.Close()
	var list []schema.Scenario
	if err := json.NewDecoder(listResp.Body).Decode(&list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("list mismatch: %+v", list)
	}
}

func TestAPI_RunEndToEnd(t *testing.T) {
	srv := newServer(t, identity)

	// Create a scenario to run.
	scResp := postJSON(t, srv.URL+"/api/v1/scenarios", map[string]any{
		"name":   "s",
		"source": map[string]string{"format": "yaml", "inline": "rps: 1"},
	})
	var sc schema.Scenario
	_ = json.NewDecoder(scResp.Body).Decode(&sc)
	scResp.Body.Close()

	// Trigger a run — should be accepted immediately (202) as pending.
	runResp := postJSON(t, srv.URL+"/api/v1/runs", map[string]any{"scenario_id": sc.ID})
	if runResp.StatusCode != http.StatusAccepted {
		t.Fatalf("create run: status %d, want 202", runResp.StatusCode)
	}
	var run schema.Run
	_ = json.NewDecoder(runResp.Body).Decode(&run)
	runResp.Body.Close()
	if run.ID == 0 || run.Status != schema.StatusPending {
		t.Fatalf("unexpected run: %+v", run)
	}

	// Poll until the background run reaches a terminal state.
	deadline := time.Now().Add(10 * time.Second)
	var final schema.Run
	for time.Now().Before(deadline) {
		r, err := http.Get(fmt.Sprintf("%s/api/v1/runs/%d", srv.URL, run.ID))
		if err != nil {
			t.Fatalf("get run: %v", err)
		}
		_ = json.NewDecoder(r.Body).Decode(&final)
		r.Body.Close()
		if final.Status == schema.StatusSucceeded || final.Status == schema.StatusFailed {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if final.Status != schema.StatusSucceeded {
		t.Fatalf("run did not succeed: status=%q", final.Status)
	}
	if final.Summary == nil || final.Summary.Requests != 100 {
		t.Fatalf("missing/incorrect summary: %+v", final.Summary)
	}
	if final.FinishedAt == nil {
		t.Fatal("expected FinishedAt to be set")
	}
}

func TestAPI_GetRunNotFound(t *testing.T) {
	srv := newServer(t, identity)
	resp, err := http.Get(srv.URL + "/api/v1/runs/999")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
}

func TestAPI_CreateScenarioValidation(t *testing.T) {
	srv := newServer(t, identity)
	resp := postJSON(t, srv.URL+"/api/v1/scenarios", map[string]any{"name": ""})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", resp.StatusCode)
	}
}

func TestAPI_CreateRunUnknownScenario(t *testing.T) {
	srv := newServer(t, identity)
	resp := postJSON(t, srv.URL+"/api/v1/runs", map[string]any{"scenario_id": 999})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
}

// Verify the composed middleware: /healthz is public, /api/ requires a token.
func TestAPI_AuthProtectsAPINotHealthz(t *testing.T) {
	srv := newServer(t, auth.RequireToken("secret"))

	health, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	health.Body.Close()
	if health.StatusCode != http.StatusOK {
		t.Fatalf("healthz status %d, want 200 (public)", health.StatusCode)
	}

	noTok, err := http.Get(srv.URL + "/api/v1/scenarios")
	if err != nil {
		t.Fatalf("no-token: %v", err)
	}
	noTok.Body.Close()
	if noTok.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status %d, want 401", noTok.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/scenarios", nil)
	req.Header.Set("Authorization", "Bearer secret")
	withTok, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("with-token: %v", err)
	}
	withTok.Body.Close()
	if withTok.StatusCode != http.StatusOK {
		t.Fatalf("with-token status %d, want 200", withTok.StatusCode)
	}
}
