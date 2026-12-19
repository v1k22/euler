package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	ProviderDeepSeek   = "deepseek"
	ProviderOpenCodeGo = "opencode-go"
	TypeAPIKey         = "api_key"
)

// Credential represents a persisted provider credential in auth.json.
type Credential struct {
	Type string `json:"type"`
	Key  string `json:"key"`
}

// Status summarizes how a provider is currently authenticated.
type Status struct {
	Configured bool
	Source     string // "auth.json", "env: DEEPSEEK_API_KEY", or ""
	MaskedKey  string
}

// Store persists provider credentials atomically to ~/.euler/auth.json (0600).
type Store struct {
	path string
}

// DefaultPath returns $EULER_AUTH_FILE if set, else ~/.euler/auth.json.
func DefaultPath() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_AUTH_FILE")); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "auth.json"), nil
}

// NewStore creates a credential store backed by path (or DefaultPath if empty).
func NewStore(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return nil, err
		}
	}
	return &Store{path: path}, nil
}

// Path returns the backing auth.json file path.
func (s *Store) Path() string {
	return s.path
}

// LoadAll reads all stored credentials from auth.json (empty map if file does not exist).
func (s *Store) LoadAll() (map[string]Credential, error) {
	out := make(map[string]Credential)
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return out, fmt.Errorf("read auth store: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("decode auth store: %w", err)
	}
	return out, nil
}

// Get loads a single provider credential from auth.json.
func (s *Store) Get(provider string) (Credential, bool, error) {
	all, err := s.LoadAll()
	if err != nil {
		return Credential{}, false, err
	}
	cred, ok := all[strings.ToLower(strings.TrimSpace(provider))]
	if !ok || strings.TrimSpace(cred.Key) == "" {
		return Credential{}, false, nil
	}
	return cred, true, nil
}

// SetAPIKey saves a provider API key atomically to auth.json with 0600 permissions.
func (s *Store) SetAPIKey(provider, key string) error {
	p := strings.ToLower(strings.TrimSpace(provider))
	k := strings.TrimSpace(key)
	if p == "" {
		return errors.New("provider cannot be empty")
	}
	if k == "" {
		return errors.New("API key cannot be empty")
	}

	all, err := s.LoadAll()
	if err != nil {
		return err
	}
	all[p] = Credential{
		Type: TypeAPIKey,
		Key:  k,
	}
	return s.saveAll(all)
}

// Delete removes a stored credential for provider from auth.json.
func (s *Store) Delete(provider string) error {
	p := strings.ToLower(strings.TrimSpace(provider))
	all, err := s.LoadAll()
	if err != nil {
		return err
	}
	if _, ok := all[p]; !ok {
		return nil
	}
	delete(all, p)
	return s.saveAll(all)
}

// ResolveAPIKey returns the active API key and its source ("auth.json" or "env: <VAR>").
// Stored auth.json credentials take precedence over envVar so /login overrides shell env vars.
func (s *Store) ResolveAPIKey(provider, envVar string) (string, string) {
	if s != nil {
		if cred, ok, err := s.Get(provider); err == nil && ok && cred.Type == TypeAPIKey {
			return strings.TrimSpace(cred.Key), "auth.json"
		}
	}
	if envVar != "" {
		if v := strings.TrimSpace(os.Getenv(envVar)); v != "" {
			return v, "env: " + envVar
		}
	}
	return "", ""
}

// ProviderStatus reports the current authentication status and masked key for provider.
func (s *Store) ProviderStatus(provider, envVar string) Status {
	key, source := s.ResolveAPIKey(provider, envVar)
	if key == "" {
		return Status{}
	}
	return Status{
		Configured: true,
		Source:     source,
		MaskedKey:  MaskKey(key),
	}
}

// MaskKey hides the middle of an API key for safe display (e.g. "sk-••••1234").
func MaskKey(key string) string {
	k := strings.TrimSpace(key)
	r := []rune(k)
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 8 {
		return "••••"
	}
	prefixLen := 3
	if strings.HasPrefix(k, "sk-") {
		prefixLen = 3
	}
	return string(r[:prefixLen]) + "••••" + string(r[len(r)-4:])
}

func (s *Store) saveAll(all map[string]Credential) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create auth dir: %w", err)
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal auth store: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".auth-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp auth file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("rename auth file: %w", err)
	}
	cleanup = false
	return nil
}
