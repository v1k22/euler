package ultra

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadPolicyDefaultsWhenMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nonexistent-subdir")
	p, err := LoadPolicy(dir)
	if err != nil {
		t.Fatalf("LoadPolicy missing file failed: %v", err)
	}

	if p.Effort != "high" {
		t.Fatalf("Effort = %q, want high", p.Effort)
	}
	for _, role := range []string{"leader", "senior", "junior", "router", "memory", "compaction"} {
		if got := p.Models[role]; got != DefaultModel {
			t.Errorf("Models[%q] = %q, want %q", role, got, DefaultModel)
		}
	}
	if p.Projects == nil {
		t.Fatal("Projects map must be initialized")
	}
	if p.MaxSessions < 1 {
		t.Fatalf("MaxSessions = %d, want >= 1", p.MaxSessions)
	}
	if p.CompactTokens < policyMinCompactTokens {
		t.Fatalf("CompactTokens = %d, want >= %d", p.CompactTokens, policyMinCompactTokens)
	}
}

func TestLoadPolicyPartialOverrideAndNormalization(t *testing.T) {
	dir := t.TempDir()
	raw := `{
		"models": {
			"leader": "deepseek/deepseek-v4-pro",
			"ROUTER": "deepseek/deepseek-flash"
		},
		"effort": "MEDIUM",
		"projects": {
			"auth-service": "/srv/repos/auth-service/../auth-service/",
			"core": "/opt/work/core/"
		},
		"hosts": ["build-01", "gpu-02", "build-01"],
		"max_sessions": 48,
		"compact_tokens": 250000
	}`
	if err := os.WriteFile(filepath.Join(dir, "policies.json"), []byte(raw), 0o600); err != nil {
		t.Fatalf("write policies.json: %v", err)
	}

	p, err := LoadPolicy(dir)
	if err != nil {
		t.Fatalf("LoadPolicy failed: %v", err)
	}

	if p.Models["leader"] != "deepseek/deepseek-v4-pro" {
		t.Errorf("Models[leader] = %q", p.Models["leader"])
	}
	if p.Models["router"] != "deepseek/deepseek-flash" {
		t.Errorf("Models[router] = %q", p.Models["router"])
	}
	for _, role := range []string{"senior", "junior", "memory", "compaction"} {
		if p.Models[role] != DefaultModel {
			t.Errorf("Models[%q] = %q, want default %q", role, p.Models[role], DefaultModel)
		}
	}
	if p.Effort != "medium" {
		t.Errorf("Effort = %q, want medium", p.Effort)
	}
	if p.Projects["auth-service"] != "/srv/repos/auth-service" {
		t.Errorf("Projects[auth-service] = %q, want /srv/repos/auth-service", p.Projects["auth-service"])
	}
	if p.Projects["core"] != "/opt/work/core" {
		t.Errorf("Projects[core] = %q, want /opt/work/core", p.Projects["core"])
	}
	if len(p.Hosts) != 2 || p.Hosts[0] != "build-01" || p.Hosts[1] != "gpu-02" {
		t.Errorf("Hosts = %#v, want [build-01 gpu-02]", p.Hosts)
	}
	if p.MaxSessions != 48 {
		t.Errorf("MaxSessions = %d, want 48", p.MaxSessions)
	}
	if p.CompactTokens != 250000 {
		t.Errorf("CompactTokens = %d, want 250000", p.CompactTokens)
	}
}

func TestLoadPolicyValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantSub string
	}{
		{
			name:    "relative project path",
			content: `{"projects": {"app": "./relative/path"}}`,
			wantSub: "absolute path",
		},
		{
			name:    "bare relative project path",
			content: `{"projects": {"app": "workspace/app"}}`,
			wantSub: "absolute path",
		},
		{
			name:    "empty project path",
			content: `{"projects": {"app": "   "}}`,
			wantSub: "cannot be empty",
		},
		{
			name:    "empty project name",
			content: `{"projects": {"  ": "/srv/app"}}`,
			wantSub: "project name cannot be empty",
		},
		{
			name:    "zero max_sessions",
			content: `{"max_sessions": 0}`,
			wantSub: "max_sessions",
		},
		{
			name:    "negative max_sessions",
			content: `{"max_sessions": -3}`,
			wantSub: "max_sessions",
		},
		{
			name:    "zero compact_tokens",
			content: `{"compact_tokens": 0}`,
			wantSub: "compact_tokens",
		},
		{
			name:    "too small compact_tokens",
			content: `{"compact_tokens": 500}`,
			wantSub: "compact_tokens",
		},
		{
			name:    "invalid effort",
			content: `{"effort": "ultra"}`,
			wantSub: "invalid effort",
		},
		{
			name:    "empty effort",
			content: `{"effort": ""}`,
			wantSub: "invalid effort",
		},
		{
			name:    "empty model value",
			content: `{"models": {"senior": ""}}`,
			wantSub: "cannot be empty",
		},
		{
			name:    "empty host entry",
			content: `{"hosts": ["node-1", ""]}`,
			wantSub: "hosts[1]",
		},
		{
			name:    "host with spaces",
			content: `{"hosts": ["node 1"]}`,
			wantSub: "invalid host",
		},
		{
			name:    "secret top-level api_key",
			content: `{"api_key": "some-value"}`,
			wantSub: "secret material",
		},
		{
			name:    "secret top-level password",
			content: `{"password": "hunter2"}`,
			wantSub: "secret material",
		},
		{
			name:    "secret value sk key in model",
			content: `{"models": {"leader": "sk-1234567890abcdef1234"}}`,
			wantSub: "secret material",
		},
		{
			name:    "secret value bearer in host",
			content: `{"hosts": ["Bearer_ok"], "projects": {"p": "/tmp/Bearer mysecrettoken"}}`,
			wantSub: "secret material",
		},
		{
			name:    "secret value url creds in host",
			content: `{"hosts": ["ssh://alice:s3cr3t@build-01"]}`,
			wantSub: "secret material",
		},
		{
			name:    "secret value pem key",
			content: `{"projects": {"p": "/srv/-----BEGIN PRIVATE KEY-----"}}`,
			wantSub: "secret material",
		},
		{
			name:    "secret value github pat",
			content: `{"hosts": ["ghp_1234567890abcdefghij123456"]}`,
			wantSub: "secret material",
		},
		{
			name:    "unknown non-secret field",
			content: `{"unknown_option": true}`,
			wantSub: "unknown field",
		},
		{
			name:    "malformed json",
			content: `{"effort": "high"`,
			wantSub: "parse",
		},
		{
			name:    "trailing json garbage",
			content: `{"effort": "high"}{"extra": 1}`,
			wantSub: "trailing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "policies.json"), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write policies.json: %v", err)
			}
			_, err := LoadPolicy(dir)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestLoadPolicyEmptyDirError(t *testing.T) {
	if _, err := LoadPolicy("   "); err == nil {
		t.Fatal("expected error for empty directory")
	}
}
