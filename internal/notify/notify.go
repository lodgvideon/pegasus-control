// Package notify delivers a short, human-readable message to a chat webhook
// when a load-test run finishes. The payload is deliberately the lowest common
// denominator — a single {"text": "..."} JSON object with a Markdown string —
// so the same URL works for Slack, Mattermost, Discord-compatible shims, or a
// plain debugging endpoint without per-provider formatting.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Event is the immutable summary of a finished run handed to a Notifier. It is
// intentionally decoupled from schema.Result so the notification contract can
// evolve (e.g. add P95Ms) without reshaping the storage types.
type Event struct {
	ScenarioName string
	RunID        int64
	Status       string // passed / failed / error
	Iterations   int64
	DurationMs   int64
	RPS          float64
	P95Ms        float64
	DashboardURL string // points to pegasus-control /runs/:id
}

// Notifier publishes a finished-run Event somewhere a human will see it.
// Implementations must treat a delivery failure as non-fatal to the run: the
// caller logs the returned error but never lets it affect run state.
type Notifier interface {
	Notify(ctx context.Context, e Event) error
}

// New selects a Notifier from a webhook URL: an empty URL yields a no-op (the
// unconfigured default), any other URL yields a WebhookNotifier with a bounded
// HTTP client. Centralizing this choice keeps call sites from branching on "".
func New(url string) Notifier {
	if url == "" {
		return Nop{}
	}
	return &WebhookNotifier{
		URL:    url,
		Client: &http.Client{Timeout: 5 * time.Second},
	}
}

// Nop is a Notifier that discards every Event. It exists so callers can hold a
// non-nil Notifier unconditionally and skip nil checks on the hot path.
type Nop struct{}

// Notify implements Notifier and always succeeds.
func (Nop) Notify(context.Context, Event) error { return nil }

// WebhookNotifier POSTs a {"text": "..."} JSON body to URL. A nil Client falls
// back to a 5-second-timeout client so a zero-value-ish notifier never inherits
// http.DefaultClient's unbounded timeout (a slow webhook must not wedge the
// goroutine that calls Notify).
type WebhookNotifier struct {
	URL    string
	Client *http.Client
}

// payload is the Slack-compatible request body. blocks are deliberately omitted.
type payload struct {
	Text string `json:"text"`
}

// Notify renders e to Markdown and POSTs it to the webhook. It returns an error
// on transport failure or any non-2xx response, but performs no retries — retry
// policy, if ever wanted, belongs to the caller, not this leaf.
func (n *WebhookNotifier) Notify(ctx context.Context, e Event) error {
	body, err := json.Marshal(payload{Text: render(e)})
	if err != nil {
		return fmt.Errorf("notify: marshal payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("notify: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := n.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: post %s: %w", n.URL, err)
	}
	defer resp.Body.Close()
	// Drain so the connection can be reused by keep-alive.
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notify: webhook returned %s", resp.Status)
	}
	return nil
}

// statusEmoji gives each outcome a glanceable prefix in chat clients that
// render emoji shortcodes; plain-text clients just show the literal token.
func statusEmoji(status string) string {
	switch status {
	case "passed":
		return ":white_check_mark:"
	case "failed":
		return ":x:"
	default:
		return ":rotating_light:"
	}
}

// render builds the Markdown message body. It is a free function (not a method)
// so it can be unit-tested and reused independently of transport.
func render(e Event) string {
	return fmt.Sprintf(
		"%s *%s* run #%d *%s*\n"+
			"• iterations: %d  •  rps: %.1f  •  p95: %.1fms  •  duration: %s\n"+
			"<%s|View run #%d>",
		statusEmoji(e.Status), e.ScenarioName, e.RunID, e.Status,
		e.Iterations, e.RPS, e.P95Ms, formatDuration(e.DurationMs),
		e.DashboardURL, e.RunID,
	)
}

// formatDuration renders milliseconds as a compact human string (e.g. "3s",
// "1m30s") via time.Duration's own Stringer.
func formatDuration(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).String()
}
