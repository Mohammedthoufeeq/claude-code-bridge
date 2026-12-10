// Package claudecode wraps the locally installed Claude Code CLI as a task
// executor for ARTEX. It provides Submit/Resume/Health operations over the
// documented non-interactive interface (claude -p --output-format json).
//
// This is NOT an llm.Provider: Claude Code is an agent runtime with its own
// tool loop and conversation management. The adapter submits prompts, captures
// the final result, and tracks sessions — ARTEX retains workflow ownership.
package claudecode

import (
	"fmt"
	"os/exec"
	"time"
)

// Config describes how the Claude Code CLI adapter is set up.
type Config struct {
	// Binary is the path (or bare name looked up in PATH) of the claude
	// executable. Default: "claude".
	Binary string

	// WorkDir is the working directory passed to the CLI process. The CLI
	// inherits it as CWD, which controls file-tool scope and CLAUDE.md
	// discovery. Empty uses the caller's working directory.
	WorkDir string

	// MaxTurns caps the agent turns per invocation (--max-turns). 0 means
	// unlimited (the CLI default).
	MaxTurns int

	// AllowedTools restricts which tools the CLI session may use
	// (--allowedTools). Nil or empty means the CLI default set.
	AllowedTools []string

	// DisallowedTools denies tools or tool patterns (--disallowedTools), e.g.
	// "WebFetch" or "Bash(curl:*)". Deny rules hold even when permission
	// prompts are skipped.
	DisallowedTools []string

	// Effort sets the reasoning effort level (--effort): low, medium, high,
	// xhigh or max. Empty uses the CLI default.
	Effort string

	// SystemPrompt, when non-empty, replaces the CLI's default system prompt
	// (--system-prompt). Use AppendSystemPrompt to add to the default instead.
	SystemPrompt string

	// AppendSystemPrompt, when non-empty, is appended to the CLI's default
	// system prompt (--append-system-prompt). Ignored when SystemPrompt is set.
	AppendSystemPrompt string

	// Timeout is the maximum wall-clock duration for a single CLI invocation.
	// 0 means no timeout (context deadline still applies).
	Timeout time.Duration

	// SkipPermissions enables --dangerously-skip-permissions. Use ONLY in
	// sandboxed environments with no internet access.
	SkipPermissions bool

	// Model overrides the CLI's default model selection (--model).
	Model string

	// MaxConcurrent limits the number of simultaneous CLI processes. 0 means
	// unlimited.
	MaxConcurrent int

	// Autocompact controls the CLI's context-window compaction (--autocompact).
	// "auto" lets the CLI decide, a token count like "100000" sets the threshold,
	// and "" (empty) omits the flag entirely (CLI default behavior).
	Autocompact string

	// Env holds extra environment variables (KEY=VALUE) applied to every CLI
	// process this client spawns, on top of the parent environment. Used by the
	// pool to point each instance at a separate account via CLAUDE_CONFIG_DIR.
	// Nil means inherit the parent environment unchanged.
	Env []string
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() Config {
	return Config{
		Binary:  "claude",
		Timeout: 5 * time.Minute,
	}
}

// Validate checks that the config is usable. It does NOT verify that the
// binary exists on disk — use Client.Health for that.
func (c Config) Validate() error {
	if c.Binary == "" {
		return fmt.Errorf("claudecode: binary path must not be empty")
	}
	if c.MaxTurns < 0 {
		return fmt.Errorf("claudecode: max_turns must be >= 0, got %d", c.MaxTurns)
	}
	if c.Timeout < 0 {
		return fmt.Errorf("claudecode: timeout must be >= 0, got %v", c.Timeout)
	}
	if c.MaxConcurrent < 0 {
		return fmt.Errorf("claudecode: max_concurrent must be >= 0, got %d", c.MaxConcurrent)
	}
	return nil
}

// resolveBinary returns the full path to the claude binary, or an error if it
// cannot be found.
func (c Config) resolveBinary() (string, error) {
	return exec.LookPath(c.Binary)
}
