package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Server exposes the Claude Code CLI bridge as an OpenAI Chat Completions-
// compatible HTTP endpoint. ARTEX (running in Docker) connects to it as a
// regular "openai" format profile pointing at http://host.docker.internal:<port>/v1.
//
// Supported routes:
//
//	POST /v1/chat/completions — submit a prompt, return a completion
//	GET  /v1/models           — list the single "claude-code" model
//	GET  /health              — bridge health check
type Server struct {
	client   *Client
	pool     *Pool
	addr     string
	srv      *http.Server
	codeMode bool
	debugDir string

	// code-mode tuning (Phase 1)
	codeModel    string // model used for code-mode rounds when ARTEX sends none
	codeMaxTurns int    // agent-turn cap for code-mode rounds (0 = client default)

	// per-task session reuse (Phase 2)
	sessionReuse bool
	csMu         sync.Mutex
	codeSessions map[string]*codeSession

	// instance picker for the pool on the code path (Phase 3)
	rr atomic.Uint64
}

// codeSession tracks the CLI session reused across rounds of one ARTEX task.
type codeSession struct {
	sessionID string // CLI session id to --resume
	dir       string // persistent work dir holding artex_tools.py + the sink
	instance  string // pool instance that owns the session ("" = single client)
	sentMsgs  int    // count of request messages already delivered to the session
}

// ServerConfig configures the bridge HTTP server.
type ServerConfig struct {
	Addr   string  // listen address, e.g. "0.0.0.0:9898"
	Client *Client // single-instance mode (mutually exclusive with Pool)
	Pool   *Pool   // multi-instance mode
	// CodeMode routes tool-bearing requests through the code-execution path:
	// the CLI writes and runs a script against generated stubs, and recorded
	// calls are replayed to ARTEX as tool_calls. Requests without tools are
	// unaffected.
	CodeMode bool
	// DebugDir, when set, receives a dump of each raw request body for
	// inspection. Empty disables dumping.
	DebugDir string
	// CodeModel is the model used for code-mode rounds when ARTEX does not
	// request a specific one (it sends "claude-code"). A fast model like
	// "haiku" cuts per-round latency. Empty uses the CLI default.
	CodeModel string
	// CodeMaxTurns caps agent turns on the code path. Code mode needs only a
	// couple of turns (write + run a script), so a tight cap avoids wandering.
	// 0 uses the client's configured MaxTurns.
	CodeMaxTurns int
	// SessionReuse keeps one CLI session per ARTEX task and resumes it each
	// round, warming the prompt cache and sending only new messages. Falls back
	// to a fresh session automatically if a task's history is not append-only.
	SessionReuse bool
}

// NewServer creates a bridge server. Provide either Client or Pool, not both.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Client == nil && cfg.Pool == nil {
		return nil, fmt.Errorf("claudecode: server requires a Client or Pool")
	}
	if cfg.Addr == "" {
		cfg.Addr = "0.0.0.0:9898"
	}
	s := &Server{
		client:       cfg.Client,
		pool:         cfg.Pool,
		addr:         cfg.Addr,
		codeMode:     cfg.CodeMode,
		debugDir:     cfg.DebugDir,
		codeModel:    cfg.CodeModel,
		codeMaxTurns: cfg.CodeMaxTurns,
		sessionReuse: cfg.SessionReuse,
		codeSessions: make(map[string]*codeSession),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /health", s.handleHealth)
	s.srv = &http.Server{Addr: cfg.Addr, Handler: mux}
	return s, nil
}

// ListenAndServe starts the HTTP server. Blocks until the server is shut down.
func (s *Server) ListenAndServe() error {
	log.Printf("[claudecode-server] listening on %s", s.addr)
	return s.srv.ListenAndServe()
}

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.srv.Shutdown(ctx)
}

// openaiRequest is the subset of the OpenAI Chat Completions request we parse.
type openaiRequest struct {
	Model       string          `json:"model"`
	Messages    []openaiMessage `json:"messages"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
	Stream      bool            `json:"stream"`
	Tools       []openaiTool    `json:"tools,omitempty"`
	ToolChoice  json.RawMessage `json:"tool_choice,omitempty"`
}

type openaiMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	ToolCalls  []openaiToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

// openaiResponse is the OpenAI Chat Completions response format.
type openaiResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []openaiChoice `json:"choices"`
	Usage   openaiUsage    `json:"usage"`
}

type openaiChoice struct {
	Index        int            `json:"index"`
	Message      openaiMessage  `json:"message"`
	FinishReason string         `json:"finish_reason"`
}

type openaiUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeError(w, 400, "read body: "+err.Error())
		return
	}
	s.dumpRequest(body)

	var req openaiRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, 400, "invalid request: "+err.Error())
		return
	}

	if req.Stream {
		writeError(w, 400, "streaming not supported by claude-code bridge; set stream:false in the LLM profile")
		return
	}

	// Code mode: when enabled and the request carries tools, let the CLI act on
	// them by writing and running a script, then replay recorded calls as
	// tool_calls so ARTEX's orchestrator executes them.
	if s.codeMode && len(req.Tools) > 0 {
		s.handleCodeMode(w, r, &req)
		return
	}

	// Extract the prompt: concatenate system messages as system prompt,
	// use the last user message as the prompt.
	var systemParts []string
	var prompt string
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			systemParts = append(systemParts, m.Content)
		case "user":
			prompt = m.Content
		case "assistant":
			// For multi-turn, the last user message is what matters.
			// Assistant messages provide context but Claude Code CLI
			// manages its own conversation state via sessions.
		}
	}

	if strings.TrimSpace(prompt) == "" {
		writeError(w, 400, "no user message found in request")
		return
	}

	// Build a one-shot client with system prompt if provided.
	// We use the existing client/pool but inject system prompt via the prompt itself.
	fullPrompt := prompt
	if len(systemParts) > 0 {
		fullPrompt = strings.Join(systemParts, "\n\n") + "\n\n---\n\n" + prompt
	}

	// Map OpenAI model names to Claude model IDs for the CLI.
	model := mapModel(req.Model)

	ctx := r.Context()
	var result *Result

	if s.pool != nil {
		result, _, err = s.pool.SubmitWithModel(ctx, fullPrompt, model)
	} else {
		result, err = s.client.SubmitWithModel(ctx, fullPrompt, model)
	}
	if err != nil {
		log.Printf("[claudecode-server] submit error: %v", err)
		writeError(w, 502, "claude-code cli error: "+err.Error())
		return
	}

	if result.IsError {
		log.Printf("[claudecode-server] cli returned error: %s", result.Text)
		writeError(w, 502, "claude-code returned error: "+result.Text)
		return
	}

	resp := openaiResponse{
		ID:      "cc-" + result.SessionID,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   "claude-code",
		Choices: []openaiChoice{{
			Index:        0,
			Message:      openaiMessage{Role: "assistant", Content: result.Text},
			FinishReason: mapStopReason(result.StopReason),
		}},
		Usage: openaiUsage{
			PromptTokens:     result.Usage.InputTokens,
			CompletionTokens: result.Usage.OutputTokens,
			TotalTokens:      result.Usage.InputTokens + result.Usage.OutputTokens,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// codeWorkBase returns the parent directory for per-request code-mode work
// dirs. It avoids the system temp dir, whose Windows path can contain an 8.3
// short name (e.g. MOHAME~1) that the CLI harness flags as suspicious and holds
// for manual approval. Preference: debug dir (when set, so artifacts collect in
// one place), else a dir beside the bridge binary, else the system temp dir.
func (s *Server) codeWorkBase() string {
	if s.debugDir != "" {
		return s.debugDir
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "codemode-work")
	}
	return os.TempDir()
}

// pickClient chooses a client for a NEW code-mode task: the single client if
// configured, else the next pool instance round-robin. It returns the client
// and the instance name ("" for the single client) so a session can be pinned
// to the account that created it.
func (s *Server) pickClient() (*Client, string) {
	if s.client != nil {
		return s.client, ""
	}
	if s.pool != nil {
		insts := s.pool.Instances()
		if len(insts) > 0 {
			idx := int(s.rr.Add(1)-1) % len(insts)
			return insts[idx].Client, insts[idx].Name
		}
	}
	return nil, ""
}

// clientByName returns the client for a named pool instance, used to resume a
// session on the account that owns it. An empty name (or no pool) returns the
// single client.
func (s *Server) clientByName(name string) *Client {
	if name == "" {
		if s.client != nil {
			return s.client
		}
	}
	if s.pool != nil {
		for _, inst := range s.pool.Instances() {
			if inst.Name == name {
				return inst.Client
			}
		}
	}
	return s.client
}

// dumpRequest writes the raw request body to the debug dir when configured.
func (s *Server) dumpRequest(body []byte) {
	if s.debugDir == "" {
		return
	}
	if err := os.MkdirAll(s.debugDir, 0o755); err != nil {
		log.Printf("[claudecode-server] debug dir: %v", err)
		return
	}
	name := fmt.Sprintf("req-%s.json", time.Now().Format("20060102-150405.000"))
	if err := os.WriteFile(filepath.Join(s.debugDir, name), body, 0o644); err != nil {
		log.Printf("[claudecode-server] dump request: %v", err)
	}
}

// handleCodeMode runs the code-execution path: generate stubs, let the CLI write
// and run a script, then replay recorded calls as OpenAI tool_calls. When
// session reuse is on, rounds of the same ARTEX task resume one CLI session in a
// persistent work dir and send only the new messages.
func (s *Server) handleCodeMode(w http.ResponseWriter, r *http.Request, req *openaiRequest) {
	// Look up any prior session for this task.
	key := codeTaskKey(req.Messages)
	var prior *codeSession
	if s.sessionReuse {
		s.csMu.Lock()
		prior = s.codeSessions[key]
		s.csMu.Unlock()
	}
	// Reuse only if we have a live session and the history is still append-only
	// (grew since last round). If it shrank or realigned, start fresh.
	reusing := prior != nil && prior.sessionID != "" &&
		prior.sentMsgs > 0 && prior.sentMsgs < len(req.Messages) &&
		dirExists(prior.dir)

	var client *Client
	var instName, dir string
	if reusing {
		client, instName, dir = s.clientByName(prior.instance), prior.instance, prior.dir
	} else {
		client, instName = s.pickClient()
	}
	if client == nil {
		writeError(w, 500, "no claude-code client configured")
		return
	}

	if !reusing {
		base := s.codeWorkBase()
		if err := os.MkdirAll(base, 0o755); err != nil {
			writeError(w, 500, "create work base: "+err.Error())
			return
		}
		d, err := os.MkdirTemp(base, "req-")
		if err != nil {
			writeError(w, 500, "create work dir: "+err.Error())
			return
		}
		dir = d
		// Remove the dir after the round only when we are neither debugging nor
		// reusing it for later rounds of this task.
		if s.debugDir == "" && !s.sessionReuse {
			defer os.RemoveAll(dir)
		}
	}

	// (Re)write the stubs — cheap and keeps them in sync with the tool set.
	stubs := genToolStubs(req.Tools)
	if err := os.WriteFile(filepath.Join(dir, "artex_tools.py"), []byte(stubs), 0o644); err != nil {
		writeError(w, 500, "write stubs: "+err.Error())
		return
	}
	// Clear the sink so this round records only its own calls (the dir persists
	// across rounds when reusing).
	sink := filepath.Join(dir, toolCallSinkFile)
	if err := os.WriteFile(sink, nil, 0o644); err != nil {
		writeError(w, 500, "reset sink: "+err.Error())
		return
	}

	// Drop last round's script so a reused dir cannot rerun stale calls.
	if err := os.Remove(filepath.Join(dir, codeScriptFile)); err != nil && !os.IsNotExist(err) {
		writeError(w, 500, "remove old script: "+err.Error())
		return
	}

	// Build the prompt + resume target.
	var prompt, sessionID string
	if reusing {
		prompt = codeModeResumePrompt(req.Messages, prior.sentMsgs, req.Tools)
		sessionID = prior.sessionID
	} else {
		prompt = codeModePrompt(req.Messages, req.Tools)
	}

	model := mapModel(req.Model)
	if model == "" {
		model = s.codeModel
	}
	env := []string{"ARTEX_CALL_SINK=" + sink}

	ctx := r.Context()
	result, err := client.SubmitInDir(ctx, prompt, dir, sessionID, model, s.codeMaxTurns, env)
	if err != nil {
		log.Printf("[claudecode-server] codemode submit error: %v", err)
		writeError(w, 502, "claude-code cli error: "+err.Error())
		return
	}

	var calls []openaiToolCall
	if data, rerr := os.ReadFile(sink); rerr == nil {
		// Round-unique ids, like a native model: earlier rounds' call_0 etc.
		// stay distinguishable in ARTEX's history and in the flattened prompt.
		calls = synthToolCalls(data, fmt.Sprintf("%x_", time.Now().UnixNano()&0xffffffffff))
	} else if !os.IsNotExist(rerr) {
		log.Printf("[claudecode-server] read sink: %v", rerr)
	}

	// Record/update the session for the next round.
	if s.sessionReuse && result.SessionID != "" {
		s.csMu.Lock()
		s.codeSessions[key] = &codeSession{
			sessionID: result.SessionID,
			dir:       dir,
			instance:  instName,
			sentMsgs:  len(req.Messages),
		}
		s.csMu.Unlock()
	}

	// Phase 0 latency/telemetry: wall vs API time, turns, and cache tokens show
	// where each round's time and cost go.
	modelLabel := model
	if modelLabel == "" {
		modelLabel = "cli-default"
	}
	log.Printf("[claudecode-server] codemode: task=%s reuse=%v instance=%q model=%s calls=%d turns=%d wall=%s api=%s tok_in=%d cache_w=%d cache_r=%d tok_out=%d cost=$%.4f session=%s",
		key[:12], reusing, instName, modelLabel, len(calls), result.NumTurns,
		result.Duration.Round(time.Millisecond), result.DurationAPI.Round(time.Millisecond),
		result.Usage.InputTokens, result.Usage.CacheCreationInputTokens, result.Usage.CacheReadInputTokens,
		result.Usage.OutputTokens, result.CostUSD, result.SessionID)

	msg := openaiMessage{Role: "assistant", Content: result.Text}
	finish := "stop"
	if len(calls) > 0 {
		msg.ToolCalls = calls
		finish = "tool_calls"
	}

	resp := openaiResponse{
		ID:      "cc-" + result.SessionID,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   "claude-code",
		Choices: []openaiChoice{{
			Index:        0,
			Message:      msg,
			FinishReason: finish,
		}},
		Usage: openaiUsage{
			PromptTokens:     result.Usage.InputTokens,
			CompletionTokens: result.Usage.OutputTokens,
			TotalTokens:      result.Usage.InputTokens + result.Usage.OutputTokens,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// mapModel translates the model name from the OpenAI request to a Claude CLI
// model flag. Known aliases are mapped; unknown names are passed through so the
// CLI can resolve them.
func mapModel(m string) string {
	switch m {
	case "claude-code", "":
		return "" // use CLI default
	case "sonnet", "claude-sonnet":
		return "sonnet"
	case "opus", "claude-opus":
		return "opus"
	case "haiku", "claude-haiku":
		return "haiku"
	default:
		return m // pass through (e.g. "claude-sonnet-4-1-20250514")
	}
}

func mapStopReason(reason string) string {
	switch reason {
	case "end_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return "stop"
	}
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	models := []map[string]any{
		{"id": "claude-code", "object": "model", "created": now, "owned_by": "local-cli"},
		{"id": "sonnet", "object": "model", "created": now, "owned_by": "local-cli"},
		{"id": "opus", "object": "model", "created": now, "owned_by": "local-cli"},
		{"id": "haiku", "object": "model", "created": now, "owned_by": "local-cli"},
	}
	resp := map[string]any{"object": "list", "data": models}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var status HealthStatus
	if s.pool != nil {
		health := s.pool.Health(ctx)
		for name, h := range health {
			if h.Available {
				status = h
				status.Binary = name + ": " + h.Binary
				break
			}
		}
		if !status.Available {
			for _, h := range health {
				status = h
				break
			}
		}
	} else {
		status = s.client.Health(ctx)
	}

	code := 200
	if !status.Available {
		code = 503
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(status)
}

// dirExists reports whether path is an existing directory.
func dirExists(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "bridge_error",
		},
	})
}
