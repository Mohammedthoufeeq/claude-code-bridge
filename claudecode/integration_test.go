//go:build integration

package claudecode

import (
	"context"
	"testing"
	"time"
)

// Integration tests require a locally installed Claude Code CLI with valid
// authentication. Run with: go test -tags integration -v ./claudecode/
//
// Inside Docker, ensure the claude binary is mounted or installed, and
// authentication env vars (ANTHROPIC_API_KEY or OAuth tokens) are available.

func TestIntegrationHealth(t *testing.T) {
	c, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	status := c.Health(context.Background())
	if !status.Available {
		t.Skipf("Claude Code CLI not available: %s", status.Error)
	}
	t.Logf("Claude Code %s at %s", status.Version, status.Binary)
}

func TestIntegrationSubmit(t *testing.T) {
	c := integrationClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	r, err := c.Submit(ctx, "Respond with exactly the two characters: OK")
	if err != nil {
		t.Fatalf("Submit() = %v", err)
	}

	t.Logf("Result: text=%q session=%s turns=%d cost=$%.4f stop=%s",
		r.Text, r.SessionID, r.NumTurns, r.CostUSD, r.StopReason)

	if r.IsError {
		t.Errorf("IsError = true, result = %q", r.Text)
	}
	if r.SessionID == "" {
		t.Error("SessionID is empty")
	}
	if r.NumTurns < 1 {
		t.Errorf("NumTurns = %d, want >= 1", r.NumTurns)
	}
}

func TestIntegrationSessionResume(t *testing.T) {
	c := integrationClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	r1, err := c.Submit(ctx, "Remember the word 'pineapple'. Respond with: remembered")
	if err != nil {
		t.Fatalf("Submit() = %v", err)
	}
	t.Logf("First turn: session=%s text=%q", r1.SessionID, r1.Text)

	if r1.SessionID == "" {
		t.Fatal("no session ID from first turn")
	}

	r2, err := c.Resume(ctx, r1.SessionID, "What word did I ask you to remember? Respond with just the word.")
	if err != nil {
		t.Fatalf("Resume() = %v", err)
	}
	t.Logf("Second turn: session=%s text=%q", r2.SessionID, r2.Text)

	if r2.IsError {
		t.Errorf("Resume IsError = true, text = %q", r2.Text)
	}
}

func TestIntegrationStream(t *testing.T) {
	c := integrationClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ch, err := c.SubmitStream(ctx, "Count from 1 to 3, one number per line.")
	if err != nil {
		t.Fatalf("SubmitStream() = %v", err)
	}

	var types []StreamEventType
	var resultEvent *StreamEvent
	for ev := range ch {
		types = append(types, ev.Type)
		if ev.Type == EventResult {
			resultEvent = &ev
		}
	}

	t.Logf("Event types: %v", types)
	if len(types) == 0 {
		t.Fatal("no events received")
	}
	if resultEvent == nil {
		t.Fatal("no result event received")
	}
	if resultEvent.Result == nil {
		t.Fatal("result event has nil Result")
	}
	t.Logf("Stream result: text=%q turns=%d", resultEvent.Result.Text, resultEvent.Result.NumTurns)
}

func TestIntegrationConcurrent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxTurns = 1
	cfg.MaxConcurrent = 2
	cfg.Timeout = 60 * time.Second
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	status := c.Health(context.Background())
	if !status.Available {
		t.Skipf("Claude Code CLI not available: %s", status.Error)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	type result struct {
		r   *Result
		err error
	}
	ch := make(chan result, 3)
	for i := 0; i < 3; i++ {
		go func() {
			r, err := c.Submit(ctx, "Respond with: OK")
			ch <- result{r, err}
		}()
	}

	var successes, errors int
	for i := 0; i < 3; i++ {
		res := <-ch
		if res.err != nil {
			errors++
			t.Logf("concurrent request error: %v", res.err)
		} else {
			successes++
			t.Logf("concurrent request ok: session=%s", res.r.SessionID)
		}
	}
	if successes == 0 {
		t.Error("no concurrent requests succeeded")
	}
	t.Logf("concurrent: %d successes, %d errors", successes, errors)
}

func TestIntegrationMultiInstance(t *testing.T) {
	cfg1 := DefaultConfig()
	cfg1.MaxTurns = 1
	cfg1.Timeout = 60 * time.Second

	c1, err := New(cfg1)
	if err != nil {
		t.Fatal(err)
	}
	status := c1.Health(context.Background())
	if !status.Available {
		t.Skipf("Claude Code CLI not available: %s", status.Error)
	}

	cfg2 := DefaultConfig()
	cfg2.MaxTurns = 1
	cfg2.Timeout = 60 * time.Second
	cfg2.AppendSystemPrompt = "Always end your response with [INSTANCE-2]."

	c2, err := New(cfg2)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	r1, err := c1.Submit(ctx, "Say hello in one word.")
	if err != nil {
		t.Fatalf("Instance 1 Submit: %v", err)
	}
	t.Logf("Instance 1: session=%s text=%q", r1.SessionID, r1.Text)

	r2, err := c2.Submit(ctx, "Say hello in one word.")
	if err != nil {
		t.Fatalf("Instance 2 Submit: %v", err)
	}
	t.Logf("Instance 2: session=%s text=%q", r2.SessionID, r2.Text)

	if r1.SessionID == r2.SessionID {
		t.Error("both instances returned the same session ID — expected different sessions")
	}
}

func integrationClient(t *testing.T) *Client {
	t.Helper()
	cfg := DefaultConfig()
	cfg.MaxTurns = 1
	cfg.Timeout = 60 * time.Second
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	status := c.Health(context.Background())
	if !status.Available {
		t.Skipf("Claude Code CLI not available: %s", status.Error)
	}
	return c
}
