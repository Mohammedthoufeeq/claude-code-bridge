package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/Mohammedthoufeeq/claude-code-bridge/claudecode"
)

// newBackend returns a single client, or a pool with one client per
// CLAUDE_CONFIG_DIR when poolDirs (comma-separated) is not empty.
func newBackend(cfg claudecode.Config, poolDirs string) (*claudecode.Client, *claudecode.Pool, error) {
	var instances []*claudecode.Instance
	for _, dir := range strings.Split(poolDirs, ",") {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		dir, err := filepath.Abs(dir)
		if err != nil {
			return nil, nil, err
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return nil, nil, fmt.Errorf("pool: %q is not an existing directory", dir)
		}
		c := cfg
		c.Env = append(append([]string(nil), cfg.Env...), "CLAUDE_CONFIG_DIR="+dir)
		client, err := claudecode.New(c)
		if err != nil {
			return nil, nil, err
		}
		instances = append(instances, &claudecode.Instance{Name: dir, Client: client})
	}
	if len(instances) == 0 {
		client, err := claudecode.New(cfg)
		return client, nil, err
	}
	pool, err := claudecode.NewPool(instances...)
	return nil, pool, err
}

func main() {
	defaults := claudecode.DefaultConfig()

	addr := flag.String("addr", "0.0.0.0:9898", "HTTP listen address (0.0.0.0 = all network interfaces)")
	binary := flag.String("binary", defaults.Binary, "Claude CLI executable")
	model := flag.String("model", "", "Default Claude model")
	effort := flag.String("effort", "high", "Reasoning effort")
	maxTurns := flag.Int("max-turns", 12, "Maximum CLI turns")
	codeMode := flag.Bool("code-mode", false, "Enable code mode")
	codeModel := flag.String("code-model", "opus", "Model used in code mode")
	codeMaxTurns := flag.Int("code-max-turns", 10, "Maximum code-mode turns")
	maxConcurrent := flag.Int("max-concurrent", 5, "Maximum concurrent CLI processes")
	timeout := flag.Duration("timeout", 10*time.Minute, "CLI request timeout")
	workDir := flag.String("work-dir", "", "Claude CLI working directory")
	autocompact := flag.String("autocompact", "auto", "Context compaction setting")
	skipPermissions := flag.Bool("skip-permissions", false, "Skip CLI permission prompts; use only in an isolated environment")
	disallowedTools := flag.String("disallowed-tools", "WebFetch,WebSearch,Bash(curl:*),Bash(wget:*),Bash(nmap:*)", "Comma-separated CLI tools to deny")
	debugDir := flag.String("debug-dir", "", "Directory for request and code-mode debug files")
	sessionReuse := flag.Bool("session-reuse", true, "Reuse CLI sessions")
	appendPrompt := flag.String("append-system-prompt", "", "Text appended to the CLI's default system prompt")
	poolDirs := flag.String("pool", "", "Comma-separated CLAUDE_CONFIG_DIR paths for round-robin and failover")

	flag.Parse()

	cfg := defaults
	cfg.Binary = *binary
	cfg.Model = *model
	cfg.Effort = *effort
	cfg.MaxTurns = *maxTurns
	cfg.MaxConcurrent = *maxConcurrent
	cfg.Timeout = *timeout
	cfg.WorkDir = *workDir
	cfg.Autocompact = *autocompact
	cfg.SkipPermissions = *skipPermissions
	cfg.AppendSystemPrompt = *appendPrompt

	if strings.TrimSpace(*disallowedTools) != "" {
		for _, tool := range strings.Split(*disallowedTools, ",") {
			tool = strings.TrimSpace(tool)
			if tool != "" {
				cfg.DisallowedTools = append(cfg.DisallowedTools, tool)
			}
		}
	}

	client, pool, err := newBackend(cfg, *poolDirs)
	if err != nil {
		log.Fatalf("Create Claude client: %v", err)
	}

	server, err := claudecode.NewServer(claudecode.ServerConfig{
		Addr:         *addr,
		Client:       client,
		Pool:         pool,
		CodeMode:     *codeMode,
		CodeModel:    *codeModel,
		CodeMaxTurns: *codeMaxTurns,
		SessionReuse: *sessionReuse,
		DebugDir:     *debugDir,
	})
	if err != nil {
		log.Fatalf("Create bridge server: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	errCh := make(chan error, 1)

	go func() {
		errCh <- server.ListenAndServe()
	}()

	log.Printf("Claude Code Bridge starting on %s", *addr)
	log.Printf("Code mode: %v | Model: %s | Effort: %s",
		*codeMode, *codeModel, *effort)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Bridge server failed: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cancel()

		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("Shutdown error: %v", err)
		}
	}
}
