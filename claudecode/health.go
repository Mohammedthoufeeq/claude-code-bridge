package claudecode

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// HealthStatus describes the state of the Claude Code CLI installation.
type HealthStatus struct {
	Available bool
	Version   string
	Binary    string
	Error     string
}

// Health checks whether the Claude Code CLI is installed and responsive.
// It runs "claude --version" and reports the result. This is a lightweight
// check suitable for readiness probes.
func (c *Client) Health(ctx context.Context) HealthStatus {
	bin, err := c.cfg.resolveBinary()
	if err != nil {
		return HealthStatus{
			Available: false,
			Binary:    c.cfg.Binary,
			Error:     fmt.Sprintf("binary not found: %v", err),
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "--version")
	out, err := cmd.Output()
	if err != nil {
		return HealthStatus{
			Available: false,
			Binary:    bin,
			Error:     fmt.Sprintf("version check failed: %v", err),
		}
	}

	version := strings.TrimSpace(string(out))
	return HealthStatus{
		Available: true,
		Version:   version,
		Binary:    bin,
	}
}
