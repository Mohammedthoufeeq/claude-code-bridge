package claudecode

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// Instance is one Claude Code CLI backend in a pool.
type Instance struct {
	Name   string // human label ("primary", "secondary", "claude-fast", etc.)
	Client *Client
}

// Pool manages multiple Claude Code CLI instances and provides failover and
// round-robin routing. This supports setups where the operator has two Claude
// installations or accounts — the pool tries the preferred instance first and
// falls back to the next on error or timeout.
type Pool struct {
	instances []*Instance
	rr        atomic.Uint64 // round-robin counter
	mu        sync.RWMutex
	// failCounts tracks consecutive failures per instance index. An instance
	// with >= failThreshold consecutive failures is temporarily skipped.
	failCounts []int
	failTimes  []time.Time // when the latest failure happened
}

const (
	failThreshold  = 3               // consecutive failures before skipping
	failCooldown   = 2 * time.Minute // how long a failed instance stays skipped
)

// NewPool creates a pool from one or more instances. The first instance is
// the preferred one; subsequent instances are failover targets.
func NewPool(instances ...*Instance) (*Pool, error) {
	if len(instances) == 0 {
		return nil, fmt.Errorf("claudecode: pool requires at least one instance")
	}
	return &Pool{
		instances:  instances,
		failCounts: make([]int, len(instances)),
		failTimes:  make([]time.Time, len(instances)),
	}, nil
}

// Submit sends a prompt to the best available instance. On failure it tries
// the next instance in order.
func (p *Pool) Submit(ctx context.Context, prompt string) (*Result, string, error) {
	return p.do(ctx, func(c *Client) (*Result, error) {
		return c.Submit(ctx, prompt)
	})
}

// SubmitWithModel sends a prompt with a per-request model override.
func (p *Pool) SubmitWithModel(ctx context.Context, prompt, model string) (*Result, string, error) {
	return p.do(ctx, func(c *Client) (*Result, error) {
		return c.SubmitWithModel(ctx, prompt, model)
	})
}

// Resume continues a session. Since sessions are bound to a specific CLI
// instance, this targets the named instance directly (or falls back to
// trying all if the name is empty).
func (p *Pool) Resume(ctx context.Context, instanceName, sessionID, prompt string) (*Result, error) {
	if instanceName != "" {
		inst := p.byName(instanceName)
		if inst == nil {
			return nil, fmt.Errorf("claudecode: pool has no instance named %q", instanceName)
		}
		return inst.Client.Resume(ctx, sessionID, prompt)
	}
	r, _, err := p.do(ctx, func(c *Client) (*Result, error) {
		return c.Resume(ctx, sessionID, prompt)
	})
	return r, err
}

// Health returns the health of all instances.
func (p *Pool) Health(ctx context.Context) map[string]HealthStatus {
	out := make(map[string]HealthStatus, len(p.instances))
	for _, inst := range p.instances {
		out[inst.Name] = inst.Client.Health(ctx)
	}
	return out
}

// Instances returns the pool members (read-only).
func (p *Pool) Instances() []*Instance { return p.instances }

// do executes fn against each instance in order until one succeeds.
// Returns the result, the instance name that handled it, and any error.
func (p *Pool) do(ctx context.Context, fn func(*Client) (*Result, error)) (*Result, string, error) {
	start := p.rr.Add(1) - 1
	n := uint64(len(p.instances))
	var lastErr error

	for attempt := uint64(0); attempt < n; attempt++ {
		idx := int((start + attempt) % n)
		inst := p.instances[idx]

		if p.isSkipped(idx) {
			log.Printf("[claudecode-pool] skipping %q (consecutive failures >= %d)", inst.Name, failThreshold)
			continue
		}

		r, err := fn(inst.Client)
		if err == nil && !r.IsError {
			p.noteSuccess(idx)
			return r, inst.Name, nil
		}

		if err != nil {
			lastErr = fmt.Errorf("instance %q: %w", inst.Name, err)
		} else {
			lastErr = fmt.Errorf("instance %q: CLI reported error: %s", inst.Name, r.Text)
		}
		p.noteFailure(idx)
		log.Printf("[claudecode-pool] instance %q failed: %v — trying next", inst.Name, lastErr)
	}

	if lastErr == nil {
		// Every instance was in cooldown, so none was actually tried.
		lastErr = fmt.Errorf("all %d instance(s) temporarily skipped (cooldown)", len(p.instances))
	}
	return nil, "", fmt.Errorf("claudecode: all pool instances failed, last: %w", lastErr)
}

func (p *Pool) byName(name string) *Instance {
	for _, inst := range p.instances {
		if inst.Name == name {
			return inst
		}
	}
	return nil
}

func (p *Pool) isSkipped(idx int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.failCounts[idx] < failThreshold {
		return false
	}
	return time.Since(p.failTimes[idx]) < failCooldown
}

func (p *Pool) noteSuccess(idx int) {
	p.mu.Lock()
	p.failCounts[idx] = 0
	p.mu.Unlock()
}

func (p *Pool) noteFailure(idx int) {
	p.mu.Lock()
	p.failCounts[idx]++
	p.failTimes[idx] = time.Now()
	p.mu.Unlock()
}
