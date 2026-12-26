package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client manages Claude Code CLI invocations.
type Client struct {
	cfg Config
	sem chan struct{} // concurrency limiter; nil = unlimited
}

// New creates a Client. Call Health to verify the CLI is reachable.
func New(cfg Config) (*Client, error) {
	if cfg.Binary == "" {
		cfg.Binary = "claude"
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	var sem chan struct{}
	if cfg.MaxConcurrent > 0 {
		sem = make(chan struct{}, cfg.MaxConcurrent)
	}
	return &Client{cfg: cfg, sem: sem}, nil
}

// Submit sends a prompt to Claude Code and returns the completed result.
func (c *Client) Submit(ctx context.Context, prompt string) (*Result, error) {
	return c.run(ctx, prompt, "", "")
}

// SubmitWithModel sends a prompt using a specific model override.
func (c *Client) SubmitWithModel(ctx context.Context, prompt, model string) (*Result, error) {
	return c.run(ctx, prompt, "", model)
}

// Resume continues an existing CLI session with a new prompt.
func (c *Client) Resume(ctx context.Context, sessionID, prompt string) (*Result, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("claudecode: session_id must not be empty for Resume")
	}
	return c.run(ctx, prompt, sessionID, "")
}

// SubmitStream sends a prompt and returns a channel of streaming events.
// The channel is closed when the CLI process exits. The caller must drain
// the channel. If the context is cancelled, the CLI process is killed and
// the channel closes.
func (c *Client) SubmitStream(ctx context.Context, prompt string) (<-chan StreamEvent, error) {
	return c.runStream(ctx, prompt, "")
}

// ResumeStream continues a session with streaming events.
func (c *Client) ResumeStream(ctx context.Context, sessionID, prompt string) (<-chan StreamEvent, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("claudecode: session_id must not be empty for ResumeStream")
	}
	return c.runStream(ctx, prompt, sessionID)
}

// run executes the CLI in JSON mode and parses the result.
// modelOverride, when non-empty, takes precedence over Config.Model for this call.
func (c *Client) run(ctx context.Context, prompt, sessionID, modelOverride string) (*Result, error) {
	if err := c.acquireSem(ctx); err != nil {
		return nil, err
	}
	defer c.releaseSem()

	args := c.buildArgs(prompt, sessionID, false)
	if modelOverride != "" {
		args = replaceOrAppendModel(args, modelOverride)
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	start := time.Now()
	cmd := c.command(ctx, args)
	cmd.Stdin = strings.NewReader(prompt)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	log.Printf("[claudecode] submit: session=%q turns=%d prompt_len=%d", sessionID, c.cfg.MaxTurns, len(prompt))

	if err := cmd.Run(); err != nil {
		// The CLI may still produce valid JSON on non-zero exit (e.g. is_error=true).
		if stdout.Len() > 0 {
			if r, parseErr := c.parseJSON(stdout.Bytes(), time.Since(start)); parseErr == nil {
				return r, nil
			}
		}
		return nil, fmt.Errorf("claudecode: cli exited with error: %w\nstderr: %s", err, truncate(stderr.String(), 2048))
	}

	return c.parseJSON(stdout.Bytes(), time.Since(start))
}

// SubmitInDir runs an invocation with CWD set to dir and extraEnv appended to
// the process environment. Used by code mode, where the CLI writes and runs a
// script against generated tool stubs in dir. A non-empty sessionID resumes a
// prior CLI session (--resume) so later rounds of the same ARTEX task reuse its
// warmed context; a non-zero maxTurns overrides the client's configured cap for
// this call only (code mode needs fewer turns than conversational use).
func (c *Client) SubmitInDir(ctx context.Context, prompt, dir, sessionID, modelOverride string, maxTurns int, extraEnv []string) (*Result, error) {
	if err := c.acquireSem(ctx); err != nil {
		return nil, err
	}
	defer c.releaseSem()

	args := c.codeModeArgs(prompt, sessionID)
	if modelOverride != "" {
		args = replaceOrAppendModel(args, modelOverride)
	}
	if maxTurns > 0 {
		args = replaceOrAppendMaxTurns(args, maxTurns)
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(ctx, c.cfg.Binary, args...)
	if dir != "" {
		cmd.Dir = dir
	} else if c.cfg.WorkDir != "" {
		cmd.Dir = c.cfg.WorkDir
	}
	if len(c.cfg.Env) > 0 || len(extraEnv) > 0 {
		cmd.Env = append(append(os.Environ(), c.cfg.Env...), extraEnv...)
	}
	cmd.Stdin = strings.NewReader(prompt)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	log.Printf("[claudecode] codemode submit: dir=%q session=%q turns=%d prompt_len=%d", dir, sessionID, maxTurns, len(prompt))

	if err := cmd.Run(); err != nil {
		if stdout.Len() > 0 {
			if r, parseErr := c.parseJSON(stdout.Bytes(), time.Since(start)); parseErr == nil {
				return r, nil
			}
		}
		return nil, fmt.Errorf("claudecode: cli exited with error: %w\nstderr: %s", err, truncate(stderr.String(), 2048))
	}

	return c.parseJSON(stdout.Bytes(), time.Since(start))
}

// runStream executes the CLI in stream-json mode and returns events.
func (c *Client) runStream(ctx context.Context, prompt, sessionID string) (<-chan StreamEvent, error) {
	if err := c.acquireSem(ctx); err != nil {
		return nil, err
	}

	args := c.buildArgs(prompt, sessionID, true)
	ctx, cancel := c.withTimeout(ctx)

	cmd := c.command(ctx, args)
	cmd.Stdin = strings.NewReader(prompt)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		c.releaseSem()
		return nil, fmt.Errorf("claudecode: stdout pipe: %w", err)
	}

	log.Printf("[claudecode] submit-stream: session=%q turns=%d prompt_len=%d", sessionID, c.cfg.MaxTurns, len(prompt))

	if err := cmd.Start(); err != nil {
		cancel()
		c.releaseSem()
		return nil, fmt.Errorf("claudecode: start: %w", err)
	}

	events := parseStreamEvents(stdout)

	// Wrapper channel that cleans up after the process exits.
	out := make(chan StreamEvent, 16)
	go func() {
		defer close(out)
		defer cancel()
		defer c.releaseSem()
		for ev := range events {
			out <- ev
		}
		if err := cmd.Wait(); err != nil {
			log.Printf("[claudecode] stream process exited: %v", err)
		}
	}()

	return out, nil
}

// buildArgs constructs the CLI argument list.
func (c *Client) buildArgs(prompt, sessionID string, stream bool) []string {
	args := []string{"-p", "--output-format"}
	if stream {
		args = append(args, "stream-json", "--verbose")
	} else {
		args = append(args, "json")
	}

	if c.cfg.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(c.cfg.MaxTurns))
	}
	if c.cfg.Model != "" {
		args = append(args, "--model", c.cfg.Model)
	}
	if c.cfg.SystemPrompt != "" {
		args = append(args, "--system-prompt", c.cfg.SystemPrompt)
	} else if c.cfg.AppendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", c.cfg.AppendSystemPrompt)
	}
	if len(c.cfg.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(c.cfg.AllowedTools, ","))
	}
	if c.cfg.Effort != "" {
		args = append(args, "--effort", c.cfg.Effort)
	}
	if len(c.cfg.DisallowedTools) > 0 {
		args = append(args, "--disallowedTools", strings.Join(c.cfg.DisallowedTools, ","))
	}
	if c.cfg.SkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if c.cfg.Autocompact != "" {
		args = append(args, "--autocompact", c.cfg.Autocompact)
	}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}

	// The prompt is NOT passed as a positional argument: callers feed it on
	// stdin (claude -p reads stdin when no prompt arg is given). Large ARTEX
	// prompts exceed the Windows ~32K command-line limit and fail with
	// "The filename or extension is too long".
	_ = prompt
	return args
}

// codeModeArgs is buildArgs plus the narrow pre-approvals code mode needs to
// write and run its script. Other requests do not get them.
func (c *Client) codeModeArgs(prompt, sessionID string) []string {
	cfg := c.cfg
	cfg.AllowedTools = append(append([]string(nil), cfg.AllowedTools...), codeModeAllowedTools...)
	return (&Client{cfg: cfg}).buildArgs(prompt, sessionID, false)
}

// command builds an exec.Cmd for the CLI.
func (c *Client) command(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.cfg.Binary, args...)
	if c.cfg.WorkDir != "" {
		cmd.Dir = c.cfg.WorkDir
	}
	if len(c.cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), c.cfg.Env...)
	}
	return cmd
}

// parseJSON decodes the CLI's JSON output into a Result.
func (c *Client) parseJSON(data []byte, wall time.Duration) (*Result, error) {
	var cr cliResult
	if err := json.Unmarshal(data, &cr); err != nil {
		return nil, fmt.Errorf("claudecode: parse json: %w\nraw (first 1024): %s", err, truncate(string(data), 1024))
	}
	r := cr.toResult(wall)
	log.Printf("[claudecode] result: session=%s turns=%d cost=$%.4f error=%v stop=%s",
		r.SessionID, r.NumTurns, r.CostUSD, r.IsError, r.StopReason)
	return r, nil
}

// withTimeout wraps ctx with the configured timeout. If Timeout is 0, the
// original context is returned with a no-op cancel.
func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.cfg.Timeout > 0 {
		return context.WithTimeout(ctx, c.cfg.Timeout)
	}
	return ctx, func() {}
}

// acquireSem blocks until a concurrency slot is available, or ctx is done.
func (c *Client) acquireSem(ctx context.Context) error {
	if c.sem == nil {
		return nil
	}
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("claudecode: context cancelled waiting for concurrency slot: %w", ctx.Err())
	}
}

func (c *Client) releaseSem() {
	if c.sem != nil {
		<-c.sem
	}
}

// SessionStore provides optional session persistence for ARTEX task↔CLI
// session mapping. Implementations can use in-memory maps, database rows,
// or any storage backend.
type SessionStore interface {
	// Get returns the CLI session ID for the given ARTEX task, or "" if none.
	Get(taskID string) string
	// Set records a CLI session ID for the given ARTEX task.
	Set(taskID, sessionID string)
	// Delete removes the mapping for the given ARTEX task.
	Delete(taskID string)
}

// MemorySessionStore is a simple in-memory SessionStore.
type MemorySessionStore struct {
	mu sync.RWMutex
	m  map[string]string
}

func NewMemorySessionStore() *MemorySessionStore {
	return &MemorySessionStore{m: make(map[string]string)}
}

func (s *MemorySessionStore) Get(taskID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.m[taskID]
}

func (s *MemorySessionStore) Set(taskID, sessionID string) {
	s.mu.Lock()
	s.m[taskID] = sessionID
	s.mu.Unlock()
}

func (s *MemorySessionStore) Delete(taskID string) {
	s.mu.Lock()
	delete(s.m, taskID)
	s.mu.Unlock()
}

// replaceOrAppendModel swaps --model in an args slice, or appends it.
func replaceOrAppendModel(args []string, model string) []string {
	for i, a := range args {
		if a == "--model" && i+1 < len(args) {
			args[i+1] = model
			return args
		}
	}
	return append(args, "--model", model)
}

// replaceOrAppendMaxTurns swaps the --max-turns value in an args slice, or
// appends the flag if buildArgs did not emit one (Config.MaxTurns == 0).
func replaceOrAppendMaxTurns(args []string, n int) []string {
	v := strconv.Itoa(n)
	for i, a := range args {
		if a == "--max-turns" && i+1 < len(args) {
			args[i+1] = v
			return args
		}
	}
	return append(args, "--max-turns", v)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(truncated)"
}

// readerCloser wraps an io.Reader into an io.ReadCloser. Used when the CLI
// command needs a closable stdin.
type readerCloser struct{ io.Reader }

func (readerCloser) Close() error { return nil }
