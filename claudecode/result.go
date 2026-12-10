package claudecode

import "time"

// Result holds the parsed output of a completed Claude Code CLI invocation.
type Result struct {
	// Text is the assistant's final response text.
	Text string

	// SessionID is the CLI session identifier, usable with Resume.
	SessionID string

	// CostUSD is the total cost reported by the CLI for this invocation.
	CostUSD float64

	// Usage holds token counts from the invocation.
	Usage Usage

	// IsError indicates the CLI reported an error result.
	IsError bool

	// Duration is the total wall-clock time of the CLI process.
	Duration time.Duration

	// DurationAPI is the time spent waiting on API calls (reported by CLI).
	DurationAPI time.Duration

	// NumTurns is the number of agent turns the CLI executed.
	NumTurns int

	// StopReason is why the CLI stopped ("end_turn", "max_turns", etc.).
	StopReason string
}

// Usage holds token consumption from one CLI invocation.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// cliResult is the raw JSON structure returned by claude -p --output-format json.
type cliResult struct {
	Type       string  `json:"type"`
	Subtype    string  `json:"subtype"`
	Result     string  `json:"result"`
	SessionID  string  `json:"session_id"`
	IsError    bool    `json:"is_error"`
	NumTurns   int     `json:"num_turns"`
	StopReason string  `json:"stop_reason"`
	CostUSD    float64 `json:"total_cost_usd"`
	DurationMS int     `json:"duration_ms"`
	DurationAPI int    `json:"duration_api_ms"`
	Usage      struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
	TerminalReason string `json:"terminal_reason"`
}

func (r *cliResult) toResult(wallDuration time.Duration) *Result {
	return &Result{
		Text:        r.Result,
		SessionID:   r.SessionID,
		CostUSD:     r.CostUSD,
		IsError:     r.IsError,
		Duration:    wallDuration,
		DurationAPI: time.Duration(r.DurationAPI) * time.Millisecond,
		NumTurns:    r.NumTurns,
		StopReason:  r.StopReason,
		Usage: Usage{
			InputTokens:              r.Usage.InputTokens,
			OutputTokens:             r.Usage.OutputTokens,
			CacheCreationInputTokens: r.Usage.CacheCreationInputTokens,
			CacheReadInputTokens:     r.Usage.CacheReadInputTokens,
		},
	}
}
