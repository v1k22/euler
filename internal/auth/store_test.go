package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreSetResolveDeleteAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".euler", "auth.json")
	store, err := NewStore(path)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	t.Setenv("DEEPSEEK_API_KEY", "")
	if key, src := store.ResolveAPIKey(ProviderDeepSeek, "DEEPSEEK_API_KEY"); key != "" || src != "" {
		t.Fatalf("expected empty auth initially, got (%q, %q)", key, src)
	}

	// Env var fallback when auth.json has no entry.
	t.Setenv("DEEPSEEK_API_KEY", "sk-env-99998888")
	if key, src := store.ResolveAPIKey(ProviderDeepSeek, "DEEPSEEK_API_KEY"); key != "sk-env-99998888" || src != "env: DEEPSEEK_API_KEY" {
		t.Fatalf("env fallback = (%q, %q)", key, src)
	}

	// Saving via SetAPIKey overrides env var and sets 0600 permissions.
	if err := store.SetAPIKey(ProviderDeepSeek, "sk-stored-12345678"); err != nil {
		t.Fatalf("SetAPIKey: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat auth.json: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("auth.json mode = %o, want 0600", perm)
	}

	key, src := store.ResolveAPIKey(ProviderDeepSeek, "DEEPSEEK_API_KEY")
	if key != "sk-stored-12345678" || src != "auth.json" {
		t.Fatalf("stored key resolve = (%q, %q), want auth.json override", key, src)
	}

	st := store.ProviderStatus(ProviderDeepSeek, "DEEPSEEK_API_KEY")
	if !st.Configured || st.Source != "auth.json" || st.MaskedKey != "sk-••••5678" {
		t.Fatalf("ProviderStatus = %+v", st)
	}

	// Deleting stored key reverts cleanly to env var fallback.
	if err := store.Delete(ProviderDeepSeek); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if key, src := store.ResolveAPIKey(ProviderDeepSeek, "DEEPSEEK_API_KEY"); key != "sk-env-99998888" || src != "env: DEEPSEEK_API_KEY" {
		t.Fatalf("after Delete = (%q, %q), want env fallback", key, src)
	}
}
