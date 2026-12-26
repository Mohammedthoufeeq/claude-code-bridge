package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// scriptClient returns a Client pointed at a shell script with the given body.
func scriptClient(t *testing.T, body string) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("pool tests use /bin/sh, skipping on Windows")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-claude")
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Binary = script
	cfg.Timeout = 10 * time.Second
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func okScript(t *testing.T, resultText, sessionID string) *Client {
	res := cliResult{
		Type: "result", Subtype: "success", Result: resultText,
		SessionID: sessionID, IsError: false, NumTurns: 1, StopReason: "end_turn",
	}
	js, _ := json.Marshal(res)
	return scriptClient(t, "#!/bin/sh\ncat >/dev/null 2>&1\ncat <<'EOF'\n"+string(js)+"\nEOF\n")
}

func failScript(t *testing.T) *Client {
	return scriptClient(t, "#!/bin/sh\ncat >/dev/null 2>&1\nexit 1\n")
}

func TestNewPoolEmpty(t *testing.T) {
	if _, err := NewPool(); err == nil {
		t.Error("NewPool() with no instances should error")
	}
}

func TestPoolFailover(t *testing.T) {
	bad := failScript(t)
	good := okScript(t, "from-good", "sess-good")
	p, err := NewPool(
		&Instance{Name: "bad", Client: bad},
		&Instance{Name: "good", Client: good},
	)
	if err != nil {
		t.Fatal(err)
	}
	r, name, err := p.Submit(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Submit() = %v", err)
	}
	if name != "good" {
		t.Errorf("handled by %q, want good", name)
	}
	if r.Text != "from-good" {
		t.Errorf("text = %q, want from-good", r.Text)
	}
}

func TestPoolAllFail(t *testing.T) {
	p, err := NewPool(
		&Instance{Name: "a", Client: failScript(t)},
		&Instance{Name: "b", Client: failScript(t)},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Submit(context.Background(), "hi"); err == nil {
		t.Error("Submit() with all instances failing should error")
	}
}

func TestPoolBreakerSkipsAfterThreshold(t *testing.T) {
	bad := failScript(t)
	p, err := NewPool(&Instance{Name: "only", Client: bad})
	if err != nil {
		t.Fatal(err)
	}
	// Drive the single instance past the failure threshold.
	for i := 0; i < failThreshold; i++ {
		if _, _, err := p.Submit(context.Background(), "hi"); err == nil {
			t.Fatal("expected failure")
		}
	}
	if !p.isSkipped(0) {
		t.Errorf("instance should be skipped after %d consecutive failures", failThreshold)
	}
	// A success resets the breaker.
	p.noteSuccess(0)
	if p.isSkipped(0) {
		t.Error("instance should not be skipped after a success")
	}
}

func TestPoolHealthAllInstances(t *testing.T) {
	cfgBad := DefaultConfig()
	cfgBad.Binary = "claude-nonexistent-xyz"
	c1, _ := New(cfgBad)
	c2, _ := New(cfgBad)
	p, err := NewPool(
		&Instance{Name: "one", Client: c1},
		&Instance{Name: "two", Client: c2},
	)
	if err != nil {
		t.Fatal(err)
	}
	h := p.Health(context.Background())
	if len(h) != 2 {
		t.Fatalf("health entries = %d, want 2", len(h))
	}
	for name, st := range h {
		if st.Available {
			t.Errorf("instance %q reported available with a missing binary", name)
		}
	}
}
