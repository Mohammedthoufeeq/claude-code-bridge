//go:build integration

package claudecode

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestBridgeVerification is the full end-to-end verification of the
// ARTEX ↔ Claude Code bridge. It exercises every operation the adapter exposes.
func TestBridgeVerification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// --- 1. Health check ---
	t.Run("1_health", func(t *testing.T) {
		cfg := DefaultConfig()
		c, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		status := c.Health(ctx)
		if !status.Available {
			t.Fatalf("CLI not available: %s", status.Error)
		}
		t.Logf("OK: Claude Code %s at %s", status.Version, status.Binary)
	})

	// --- 2. Submit (JSON mode) ---
	var sessionID string
	t.Run("2_submit", func(t *testing.T) {
		c := verifyClient(t)
		r, err := c.Submit(ctx, "Respond with exactly: BRIDGE_OK")
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if r.IsError {
			t.Fatalf("IsError=true: %s", r.Text)
		}
		if !strings.Contains(r.Text, "BRIDGE_OK") {
			t.Errorf("unexpected result: %q", r.Text)
		}
		if r.SessionID == "" {
			t.Error("empty session ID")
		}
		sessionID = r.SessionID
		t.Logf("OK: text=%q session=%s cost=$%.4f turns=%d", r.Text, r.SessionID, r.CostUSD, r.NumTurns)
	})

	// --- 3. Session resume ---
	t.Run("3_session_resume", func(t *testing.T) {
		if sessionID == "" {
			t.Skip("no session from step 2")
		}
		c := verifyClient(t)
		r, err := c.Resume(ctx, sessionID, "What did I ask you to respond with? Reply with just those words.")
		if err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if r.IsError {
			t.Fatalf("IsError=true: %s", r.Text)
		}
		if !strings.Contains(r.Text, "BRIDGE_OK") {
			t.Errorf("session resume lost context, got: %q", r.Text)
		}
		t.Logf("OK: resumed session=%s text=%q", r.SessionID, r.Text)
	})

	// --- 4. Streaming ---
	t.Run("4_stream", func(t *testing.T) {
		c := verifyClient(t)
		ch, err := c.SubmitStream(ctx, "Say: STREAM_OK")
		if err != nil {
			t.Fatalf("SubmitStream: %v", err)
		}
		var gotInit, gotResult bool
		var resultText string
		for ev := range ch {
			switch ev.Type {
			case EventInit:
				gotInit = true
			case EventResult:
				gotResult = true
				if ev.Result != nil {
					resultText = ev.Result.Text
				}
			}
		}
		if !gotInit {
			t.Error("no init event")
		}
		if !gotResult {
			t.Error("no result event")
		}
		if !strings.Contains(resultText, "STREAM_OK") {
			t.Errorf("stream result: %q", resultText)
		}
		t.Logf("OK: stream result=%q", resultText)
	})

	// --- 5. Session store ---
	t.Run("5_session_store", func(t *testing.T) {
		store := NewMemorySessionStore()
		c := verifyClient(t)

		r, err := c.Submit(ctx, "Respond with: STORED")
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		store.Set("artex-task-42", r.SessionID)

		got := store.Get("artex-task-42")
		if got != r.SessionID {
			t.Errorf("store.Get = %q, want %q", got, r.SessionID)
		}

		r2, err := c.Resume(ctx, store.Get("artex-task-42"), "What did you just say? One word.")
		if err != nil {
			t.Fatalf("Resume via store: %v", err)
		}
		t.Logf("OK: store round-trip session=%s text=%q", r2.SessionID, r2.Text)
	})

	// --- 6. Autocompact ---
	t.Run("6_autocompact", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxTurns = 1
		cfg.Timeout = 60 * time.Second
		cfg.Autocompact = "auto"
		c, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		args := c.buildArgs("test", "", false)
		found := false
		for i, a := range args {
			if a == "--autocompact" && i+1 < len(args) && args[i+1] == "auto" {
				found = true
			}
		}
		if !found {
			t.Errorf("autocompact not in args: %v", args)
		}
		r, err := c.Submit(ctx, "Respond with: COMPACT_OK")
		if err != nil {
			t.Fatalf("Submit with autocompact: %v", err)
		}
		t.Logf("OK: autocompact result=%q", r.Text)
	})

	// --- 7. Pool (multi-instance) ---
	t.Run("7_pool", func(t *testing.T) {
		cfg1 := DefaultConfig()
		cfg1.MaxTurns = 1
		cfg1.Timeout = 60 * time.Second
		cfg1.AppendSystemPrompt = "End every response with [A]."
		c1, err := New(cfg1)
		if err != nil {
			t.Fatal(err)
		}

		cfg2 := DefaultConfig()
		cfg2.MaxTurns = 1
		cfg2.Timeout = 60 * time.Second
		cfg2.AppendSystemPrompt = "End every response with [B]."
		c2, err := New(cfg2)
		if err != nil {
			t.Fatal(err)
		}

		pool, err := NewPool(
			&Instance{Name: "primary", Client: c1},
			&Instance{Name: "secondary", Client: c2},
		)
		if err != nil {
			t.Fatal(err)
		}

		health := pool.Health(ctx)
		for name, s := range health {
			if !s.Available {
				t.Skipf("instance %q not available: %s", name, s.Error)
			}
			t.Logf("pool health %s: available=%v version=%s", name, s.Available, s.Version)
		}

		r, instName, err := pool.Submit(ctx, "Say hello.")
		if err != nil {
			t.Fatalf("Pool.Submit: %v", err)
		}
		t.Logf("OK: pool routed to %q, text=%q", instName, r.Text)
	})

	// --- Summary ---
	fmt.Println("\n=== BRIDGE VERIFICATION COMPLETE ===")
}

func verifyClient(t *testing.T) *Client {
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
		t.Skipf("CLI not available: %s", status.Error)
	}
	return c
}
