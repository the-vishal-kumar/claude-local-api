package config

import "testing"

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8787": true, "localhost:8787": true, "[::1]:8787": true,
		":8787": false, "0.0.0.0:8787": false, "192.168.1.5:8787": false, "nonsense": false,
	} {
		if got := IsLoopback(addr); got != want {
			t.Errorf("IsLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestLoadAccessControl(t *testing.T) {
	t.Setenv("CLAUDE_API_ADDR", "")
	cfg, err := Load()
	if err != nil || cfg.Addr != "127.0.0.1:8787" || len(cfg.AllowedRoots) != 2 {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	t.Setenv("CLAUDE_API_ADDR", ":8787")
	if _, err := Load(); err == nil {
		t.Fatal("all interfaces without a token accepted")
	}
	t.Setenv("CLAUDE_API_TOKEN", "short")
	if _, err := Load(); err == nil {
		t.Fatal("short token accepted")
	}
	t.Setenv("CLAUDE_API_TOKEN", "0123456789abcdef0123456789abcdef")
	if _, err := Load(); err != nil {
		t.Fatalf("token set: %v", err)
	}
	t.Setenv("CLAUDE_API_TOKEN", "")
	t.Setenv("CLAUDE_ALLOW_NO_TOKEN", "true")
	if _, err := Load(); err != nil {
		t.Fatalf("explicit opt-out: %v", err)
	}
	t.Setenv("CLAUDE_PERMISSION_MODE", "bypassPermissions")
	if _, err := Load(); err == nil {
		t.Fatal("bypassPermissions default accepted without CLAUDE_ALLOW_BYPASS_PERMISSIONS")
	}
	t.Setenv("CLAUDE_ALLOW_BYPASS_PERMISSIONS", "true")
	if _, err := Load(); err != nil {
		t.Fatalf("bypass allowed: %v", err)
	}
}

func TestLoadRejectsMalformedValues(t *testing.T) {
	for key, val := range map[string]string{
		"CLAUDE_FORCE_SUBSCRIPTION":       "flase",
		"CLAUDE_ALLOW_BYPASS_PERMISSIONS": "yes please",
		"CLAUDE_MAX_CONCURRENT_TASKS":     "0",
		"CLAUDE_BODY_READ_TIMEOUT":        "soon",
		"CLAUDE_TASK_TIMEOUT":             "-1s",
		"CLAUDE_MAX_BODY_BYTES":           "1MB",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, val)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%q accepted", key, val)
			}
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConcurrent != 4 || cfg.BodyReadTimeout.String() != "2m0s" || !cfg.ForceSubscription ||
		cfg.AllowBypassPermissions || cfg.PermissionMode != "acceptEdits" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}
