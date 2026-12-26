package main

import (
	"testing"

	"github.com/Mohammedthoufeeq/claude-code-bridge/claudecode"
)

func TestNewBackend(t *testing.T) {
	cfg := claudecode.DefaultConfig()

	client, pool, err := newBackend(cfg, "")
	if err != nil || client == nil || pool != nil {
		t.Fatalf("no dirs: client=%v pool=%v err=%v", client, pool, err)
	}

	a, b := t.TempDir(), t.TempDir()
	client, pool, err = newBackend(cfg, a+", "+b)
	if err != nil || client != nil || pool == nil {
		t.Fatalf("two dirs: client=%v pool=%v err=%v", client, pool, err)
	}
	got := pool.Instances()
	if len(got) != 2 || got[0].Name != a || got[1].Name != b {
		t.Fatalf("unexpected instances: %+v", got)
	}

	if _, _, err := newBackend(cfg, a+"/missing"); err == nil {
		t.Fatal("missing directory should be rejected")
	}
}
