package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"default is valid", DefaultConfig(), false},
		{"empty binary", Config{Binary: ""}, true},
		{"negative max_turns", Config{Binary: "claude", MaxTurns: -1}, true},
		{"negative timeout", Config{Binary: "claude", Timeout: -1}, true},
		{"negative max_concurrent", Config{Binary: "claude", MaxConcurrent: -1}, true},
		{"zero timeout is fine", Config{Binary: "claude", Timeout: 0}, false},
		{"custom binary", Config{Binary: "/usr/local/bin/claude"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewClient(t *testing.T) {
	c, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("New(DefaultConfig()) = %v", err)
	}
	if c == nil {
		t.Fatal("New returned nil client")
	}
}

func TestNewClientWithConcurrency(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConcurrent = 3
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	if c.sem == nil {
		t.Fatal("expected semaphore to be initialized")
	}
	if cap(c.sem) != 3 {
		t.Errorf("semaphore capacity = %d, want 3", cap(c.sem))
	}
}

func TestBuildArgs(t *testing.T) {
	tests := []struct {
		name      string
		cfg       Config
		prompt    string
		sessionID string
		stream    bool
		wantSub   []string // substrings that must appear in args
		wantNo    []string // substrings that must NOT appear
	}{
		{
			name:    "basic json",
			cfg:     Config{Binary: "claude"},
			prompt:  "hello",
			stream:  false,
			wantSub: []string{"-p", "--output-format", "json"},
			// prompt goes on stdin, never argv (Windows 32K cmdline limit)
			wantNo: []string{"stream-json", "--verbose", "hello"},
		},
		{
			name:    "stream mode",
			cfg:     Config{Binary: "claude"},
			prompt:  "hello",
			stream:  true,
			wantSub: []string{"-p", "--output-format", "stream-json", "--verbose"},
		},
		{
			name:      "with session resume",
			cfg:       Config{Binary: "claude"},
			prompt:    "follow up",
			sessionID: "abc-123",
			wantSub:   []string{"--resume", "abc-123"},
		},
		{
			name:    "with max turns",
			cfg:     Config{Binary: "claude", MaxTurns: 5},
			prompt:  "test",
			wantSub: []string{"--max-turns", "5"},
		},
		{
			name:    "with model",
			cfg:     Config{Binary: "claude", Model: "claude-sonnet-5-5"},
			prompt:  "test",
			wantSub: []string{"--model", "claude-sonnet-5-5"},
		},
		{
			name:    "with system prompt",
			cfg:     Config{Binary: "claude", SystemPrompt: "You are helpful"},
			prompt:  "test",
			wantSub: []string{"--system-prompt", "You are helpful"},
			wantNo:  []string{"--append-system-prompt"},
		},
		{
			name:    "with append system prompt",
			cfg:     Config{Binary: "claude", AppendSystemPrompt: "extra context"},
			prompt:  "test",
			wantSub: []string{"--append-system-prompt", "extra context"},
			wantNo:  []string{"--system-prompt"},
		},
		{
			name:    "system prompt takes precedence over append",
			cfg:     Config{Binary: "claude", SystemPrompt: "main", AppendSystemPrompt: "extra"},
			prompt:  "test",
			wantSub: []string{"--system-prompt", "main"},
			wantNo:  []string{"--append-system-prompt"},
		},
		{
			name:    "with allowed tools",
			cfg:     Config{Binary: "claude", AllowedTools: []string{"Bash", "Read"}},
			prompt:  "test",
			wantSub: []string{"--allowedTools", "Bash,Read"},
		},
		{
			name:    "effort and disallowed tools",
			cfg:     Config{Binary: "claude", Effort: "high", DisallowedTools: []string{"WebFetch", "Bash(curl:*)"}},
			prompt:  "test",
			wantSub: []string{"--effort high", "--disallowedTools WebFetch,Bash(curl:*)"},
		},
		{
			name:    "skip permissions",
			cfg:     Config{Binary: "claude", SkipPermissions: true},
			prompt:  "test",
			wantSub: []string{"--dangerously-skip-permissions"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{cfg: tt.cfg}
			args := c.buildArgs(tt.prompt, tt.sessionID, tt.stream)
			joined := strings.Join(args, " ")
			for _, sub := range tt.wantSub {
				if !strings.Contains(joined, sub) {
					t.Errorf("args %q missing expected %q", joined, sub)
				}
			}
			for _, no := range tt.wantNo {
				if strings.Contains(joined, no) {
					t.Errorf("args %q should not contain %q", joined, no)
				}
			}
		})
	}
}

func TestParseJSON(t *testing.T) {
	raw := `{
		"type": "result",
		"subtype": "success",
		"result": "OK",
		"session_id": "test-session-123",
		"is_error": false,
		"num_turns": 1,
		"stop_reason": "end_turn",
		"total_cost_usd": 0.05,
		"duration_ms": 5000,
		"duration_api_ms": 3000,
		"usage": {
			"input_tokens": 100,
			"output_tokens": 10,
			"cache_creation_input_tokens": 50,
			"cache_read_input_tokens": 25
		},
		"terminal_reason": "completed"
	}`
	c := &Client{cfg: DefaultConfig()}
	r, err := c.parseJSON([]byte(raw), 6*time.Second)
	if err != nil {
		t.Fatalf("parseJSON() = %v", err)
	}
	if r.Text != "OK" {
		t.Errorf("Text = %q, want %q", r.Text, "OK")
	}
	if r.SessionID != "test-session-123" {
		t.Errorf("SessionID = %q, want %q", r.SessionID, "test-session-123")
	}
	if r.IsError {
		t.Error("IsError = true, want false")
	}
	if r.NumTurns != 1 {
		t.Errorf("NumTurns = %d, want 1", r.NumTurns)
	}
	if r.CostUSD != 0.05 {
		t.Errorf("CostUSD = %f, want 0.05", r.CostUSD)
	}
	if r.Usage.InputTokens != 100 {
		t.Errorf("InputTokens = %d, want 100", r.Usage.InputTokens)
	}
	if r.Usage.OutputTokens != 10 {
		t.Errorf("OutputTokens = %d, want 10", r.Usage.OutputTokens)
	}
	if r.Duration != 6*time.Second {
		t.Errorf("Duration = %v, want 6s", r.Duration)
	}
	if r.DurationAPI != 3*time.Second {
		t.Errorf("DurationAPI = %v, want 3s", r.DurationAPI)
	}
}

func TestParseJSONError(t *testing.T) {
	raw := `{
		"type": "result",
		"subtype": "error",
		"result": "something went wrong",
		"session_id": "err-session",
		"is_error": true,
		"num_turns": 0,
		"total_cost_usd": 0.0,
		"duration_ms": 100,
		"duration_api_ms": 0,
		"usage": {"input_tokens": 0, "output_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}
	}`
	c := &Client{cfg: DefaultConfig()}
	r, err := c.parseJSON([]byte(raw), time.Second)
	if err != nil {
		t.Fatalf("parseJSON() = %v", err)
	}
	if !r.IsError {
		t.Error("IsError = false, want true")
	}
	if r.Text != "something went wrong" {
		t.Errorf("Text = %q, want %q", r.Text, "something went wrong")
	}
}

func TestParseJSONMalformed(t *testing.T) {
	c := &Client{cfg: DefaultConfig()}
	_, err := c.parseJSON([]byte("not json"), time.Second)
	if err == nil {
		t.Error("expected error for malformed JSON")
	}
}

func TestStreamEventParsing(t *testing.T) {
	lines := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"s1","tools":["Bash"]}`,
		`{"type":"assistant","subtype":"message","message":{"content":[{"type":"text","text":"Hello world"}]}}`,
		`{"type":"tool","subtype":"result","tool":"Bash"}`,
		`{"type":"result","subtype":"success","result":"Done","session_id":"s1","is_error":false,"num_turns":2,"total_cost_usd":0.1,"duration_ms":5000,"duration_api_ms":3000,"usage":{"input_tokens":50,"output_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`,
	}, "\n")

	ch := parseStreamEvents(strings.NewReader(lines))

	var events []StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}

	if len(events) != 4 {
		t.Fatalf("got %d events, want 4", len(events))
	}
	if events[0].Type != EventInit {
		t.Errorf("event[0].Type = %q, want %q", events[0].Type, EventInit)
	}
	if events[1].Type != EventAssistant {
		t.Errorf("event[1].Type = %q, want %q", events[1].Type, EventAssistant)
	}
	if events[1].Text != "Hello world" {
		t.Errorf("event[1].Text = %q, want %q", events[1].Text, "Hello world")
	}
	if events[2].Type != EventTool {
		t.Errorf("event[2].Type = %q, want %q", events[2].Type, EventTool)
	}
	if events[2].ToolName != "Bash" {
		t.Errorf("event[2].ToolName = %q, want %q", events[2].ToolName, "Bash")
	}
	if events[3].Type != EventResult {
		t.Errorf("event[3].Type = %q, want %q", events[3].Type, EventResult)
	}
	if events[3].Result == nil {
		t.Fatal("event[3].Result is nil")
	}
	if events[3].Result.Text != "Done" {
		t.Errorf("event[3].Result.Text = %q, want %q", events[3].Result.Text, "Done")
	}
}

func TestStreamSkipsMalformedLines(t *testing.T) {
	lines := "not json\n{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"OK\",\"session_id\":\"s\",\"is_error\":false,\"num_turns\":1,\"total_cost_usd\":0,\"duration_ms\":0,\"duration_api_ms\":0,\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0}}\n"

	ch := parseStreamEvents(strings.NewReader(lines))
	var events []StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1 (malformed line should be skipped)", len(events))
	}
}

func TestMemorySessionStore(t *testing.T) {
	s := NewMemorySessionStore()

	if got := s.Get("task-1"); got != "" {
		t.Errorf("Get(task-1) = %q, want empty", got)
	}

	s.Set("task-1", "session-abc")
	if got := s.Get("task-1"); got != "session-abc" {
		t.Errorf("Get(task-1) = %q, want %q", got, "session-abc")
	}

	s.Set("task-1", "session-xyz")
	if got := s.Get("task-1"); got != "session-xyz" {
		t.Errorf("Get(task-1) after update = %q, want %q", got, "session-xyz")
	}

	s.Delete("task-1")
	if got := s.Get("task-1"); got != "" {
		t.Errorf("Get(task-1) after delete = %q, want empty", got)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 100); got != "short" {
		t.Errorf("truncate(short, 100) = %q", got)
	}
	if got := truncate("abcdef", 3); !strings.HasPrefix(got, "abc") || !strings.Contains(got, "truncated") {
		t.Errorf("truncate(abcdef, 3) = %q, want prefix 'abc' with truncation marker", got)
	}
}

func TestHealthWithMissingBinary(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Binary = "claude-nonexistent-binary-xyz"
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	status := c.Health(context.Background())
	if status.Available {
		t.Error("Health.Available = true for missing binary")
	}
	if status.Error == "" {
		t.Error("Health.Error is empty for missing binary")
	}
}

// TestSubmitWithMockScript uses a shell script to simulate the CLI.
func TestSubmitWithMockScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock script test uses sh, skipping on Windows")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "mock-claude")
	result := cliResult{
		Type:       "result",
		Subtype:    "success",
		Result:     "mock response",
		SessionID:  "mock-session-1",
		IsError:    false,
		NumTurns:   1,
		StopReason: "end_turn",
		CostUSD:    0.01,
		DurationMS: 100,
		DurationAPI: 80,
	}
	result.Usage.InputTokens = 10
	result.Usage.OutputTokens = 5
	resultJSON, _ := json.Marshal(result)

	scriptContent := "#!/bin/sh\necho '" + string(resultJSON) + "'\n"
	if err := os.WriteFile(script, []byte(scriptContent), 0755); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Binary = script
	cfg.Timeout = 10 * time.Second
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	r, err := c.Submit(context.Background(), "test prompt")
	if err != nil {
		t.Fatalf("Submit() = %v", err)
	}
	if r.Text != "mock response" {
		t.Errorf("Text = %q, want %q", r.Text, "mock response")
	}
	if r.SessionID != "mock-session-1" {
		t.Errorf("SessionID = %q, want %q", r.SessionID, "mock-session-1")
	}
}

// TestMultiInstanceConfig verifies that two clients can coexist with different configs.
func TestMultiInstanceConfig(t *testing.T) {
	cfg1 := DefaultConfig()
	cfg1.Model = "claude-sonnet-5-5"
	cfg1.MaxTurns = 3

	cfg2 := DefaultConfig()
	cfg2.Model = "claude-opus-4-6"
	cfg2.MaxTurns = 10

	c1, err := New(cfg1)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := New(cfg2)
	if err != nil {
		t.Fatal(err)
	}

	args1 := c1.buildArgs("test", "", false)
	args2 := c2.buildArgs("test", "", false)

	joined1 := strings.Join(args1, " ")
	joined2 := strings.Join(args2, " ")

	if !strings.Contains(joined1, "claude-sonnet-5-5") {
		t.Errorf("client1 args missing model: %s", joined1)
	}
	if !strings.Contains(joined2, "claude-opus-4-6") {
		t.Errorf("client2 args missing model: %s", joined2)
	}
	if !strings.Contains(joined1, "3") {
		t.Errorf("client1 args missing max-turns 3: %s", joined1)
	}
	if !strings.Contains(joined2, "10") {
		t.Errorf("client2 args missing max-turns 10: %s", joined2)
	}
}
