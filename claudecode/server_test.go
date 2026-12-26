package claudecode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// mockClaudeClient returns a Client pointed at a shell script that mimics the
// claude CLI: it drains stdin and prints a fixed success result JSON. Skips on
// Windows, which has no /bin/sh.
func mockClaudeClient(t *testing.T, resultText, sessionID string) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("mock script uses /bin/sh, skipping on Windows")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "mock-claude")
	res := cliResult{
		Type: "result", Subtype: "success", Result: resultText,
		SessionID: sessionID, IsError: false, NumTurns: 1,
		StopReason: "end_turn", CostUSD: 0.01, DurationMS: 100, DurationAPI: 80,
	}
	res.Usage.InputTokens = 10
	res.Usage.OutputTokens = 5
	js, _ := json.Marshal(res)
	// drain stdin so the prompt writer never hits a broken pipe, then emit JSON.
	content := "#!/bin/sh\ncat >/dev/null 2>&1\ncat <<'EOF'\n" + string(js) + "\nEOF\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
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

func plainClient(t *testing.T) *Client {
	t.Helper()
	c, err := New(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newServer(t *testing.T, c *Client, codeMode bool) *Server {
	t.Helper()
	s, err := NewServer(ServerConfig{Client: c, CodeMode: codeMode})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func do(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, req)
	return rec
}

func TestServerModels(t *testing.T) {
	s := newServer(t, plainClient(t), false)
	rec := do(t, s, http.MethodGet, "/v1/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, rec.Body.String())
	}
	if resp.Object != "list" {
		t.Errorf("object = %q, want list", resp.Object)
	}
	var found bool
	for _, m := range resp.Data {
		if m.ID == "claude-code" {
			found = true
		}
	}
	if !found {
		t.Errorf("models missing claude-code: %s", rec.Body.String())
	}
}

func TestServerRejectsStreaming(t *testing.T) {
	s := newServer(t, plainClient(t), false)
	body := `{"model":"claude-code","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "streaming") {
		t.Errorf("error should mention streaming: %s", rec.Body.String())
	}
}

func TestServerRejectsBadBody(t *testing.T) {
	s := newServer(t, plainClient(t), false)
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", "not json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestServerRejectsNoUserMessage(t *testing.T) {
	s := newServer(t, plainClient(t), false)
	body := `{"model":"claude-code","messages":[{"role":"system","content":"be nice"}]}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "no user message") {
		t.Errorf("error should mention missing user message: %s", rec.Body.String())
	}
}

func TestServerHealthMissingBinary(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Binary = "claude-nonexistent-binary-xyz"
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(t, c, false)
	rec := do(t, s, http.MethodGet, "/health", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestServerChatCompletion(t *testing.T) {
	c := mockClaudeClient(t, "mock response", "sess-xyz")
	s := newServer(t, c, false)
	body := `{"model":"claude-code","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp openaiResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (body=%s)", err, rec.Body.String())
	}
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	if resp.Model != "claude-code" {
		t.Errorf("model = %q, want claude-code", resp.Model)
	}
	if len(resp.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(resp.Choices))
	}
	if got := resp.Choices[0].Message.Content; got != "mock response" {
		t.Errorf("content = %q, want %q", got, "mock response")
	}
	if resp.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop", resp.Choices[0].FinishReason)
	}
	if resp.Usage.TotalTokens != 15 {
		t.Errorf("total_tokens = %d, want 15", resp.Usage.TotalTokens)
	}
}

func TestMapModel(t *testing.T) {
	cases := map[string]string{
		"claude-code":                "",
		"":                           "",
		"opus":                       "opus",
		"claude-opus":                "opus",
		"sonnet":                     "sonnet",
		"haiku":                      "haiku",
		"claude-sonnet-4-5-20250101": "claude-sonnet-4-5-20250101",
	}
	for in, want := range cases {
		if got := mapModel(in); got != want {
			t.Errorf("mapModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMapStopReason(t *testing.T) {
	cases := map[string]string{
		"end_turn":   "stop",
		"max_tokens": "length",
		"tool_use":   "tool_calls",
		"unknown":    "stop",
		"":           "stop",
	}
	for in, want := range cases {
		if got := mapStopReason(in); got != want {
			t.Errorf("mapStopReason(%q) = %q, want %q", in, got, want)
		}
	}
}
