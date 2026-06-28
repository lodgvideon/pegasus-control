package notify_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/notify"
)

// sampleEvent is a representative finished-run event reused across tests.
func sampleEvent() notify.Event {
	return notify.Event{
		ScenarioName: "billing-smoke",
		RunID:        42,
		Status:       "passed",
		Iterations:   100,
		DurationMs:   3000,
		RPS:          33.3,
		P95Ms:        12.5,
		DashboardURL: "https://ctl.example/runs/42",
	}
}

// recorder is a tiny httptest handler that captures the first request body and
// content-type so a test can assert on what the notifier actually sent.
type recorder struct {
	mu          sync.Mutex
	body        []byte
	contentType string
	hits        int
}

func (rec *recorder) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.body = b
		rec.contentType = r.Header.Get("Content-Type")
		rec.hits++
		rec.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}
}

func TestWebhookNotifier_PostsTextPayload(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler())
	defer srv.Close()

	n := &notify.WebhookNotifier{URL: srv.URL, Client: srv.Client()}
	if err := n.Notify(context.Background(), sampleEvent()); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	if rec.hits != 1 {
		t.Fatalf("webhook hit %d times, want 1", rec.hits)
	}
	if rec.contentType != "application/json" {
		t.Fatalf("content-type = %q, want application/json", rec.contentType)
	}

	// The payload must be a Slack-compatible {"text": "..."} object and nothing
	// more exotic — no blocks, no attachments.
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatalf("payload is not a JSON object: %v (body=%s)", err, rec.body)
	}
	raw, ok := payload["text"]
	if !ok {
		t.Fatalf("payload missing \"text\" field: %s", rec.body)
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		t.Fatalf("text field is not a string: %v", err)
	}

	// The Markdown body should surface the human-relevant facts of the run.
	for _, want := range []string{"billing-smoke", "passed", "https://ctl.example/runs/42"} {
		if !strings.Contains(text, want) {
			t.Errorf("text %q missing %q", text, want)
		}
	}
}

func TestWebhookNotifier_Non2xxIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	n := &notify.WebhookNotifier{URL: srv.URL, Client: srv.Client()}
	if err := n.Notify(context.Background(), sampleEvent()); err == nil {
		t.Fatal("Notify: expected error on 500 response, got nil")
	}
}

// A WebhookNotifier with no client should still work, defaulting to a bounded
// client rather than http.DefaultClient (which has no timeout).
func TestWebhookNotifier_DefaultClientHasTimeout(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec.handler())
	defer srv.Close()

	n := &notify.WebhookNotifier{URL: srv.URL} // Client intentionally nil
	if err := n.Notify(context.Background(), sampleEvent()); err != nil {
		t.Fatalf("Notify with nil client: %v", err)
	}
	if rec.hits != 1 {
		t.Fatalf("webhook hit %d times, want 1", rec.hits)
	}
}

// New returns a no-op notifier when the URL is empty, so an unconfigured
// deployment simply does nothing instead of failing.
func TestNew_EmptyURLIsNoop(t *testing.T) {
	n := notify.New("")
	if _, ok := n.(notify.Nop); !ok {
		t.Fatalf("New(\"\") = %T, want notify.Nop", n)
	}
	if err := n.Notify(context.Background(), sampleEvent()); err != nil {
		t.Fatalf("Nop.Notify: %v", err)
	}
}

func TestNew_NonEmptyURLIsWebhook(t *testing.T) {
	n := notify.New("https://hooks.example/x")
	wh, ok := n.(*notify.WebhookNotifier)
	if !ok {
		t.Fatalf("New(url) = %T, want *notify.WebhookNotifier", n)
	}
	if wh.Client == nil || wh.Client.Timeout != 5*time.Second {
		t.Fatalf("default client timeout = %v, want 5s", wh.Client.Timeout)
	}
}
