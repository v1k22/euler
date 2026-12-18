package session

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"euler/internal/llm"
)

// Block captures a serializable TUI transcript entry so resumed sessions
// restore both visual history and LLM context accurately.
type Block struct {
	Kind         string        `json:"kind"`
	Iteration    int           `json:"iteration,omitempty"`
	Text         string        `json:"text,omitempty"`
	ToolName     string        `json:"tool_name,omitempty"`
	Command      string        `json:"command,omitempty"`
	Output       string        `json:"output,omitempty"`
	ExitCode     int           `json:"exit_code,omitempty"`
	Duration     time.Duration `json:"duration,omitempty"`
	TimedOut     bool          `json:"timed_out,omitempty"`
	Background   bool          `json:"background,omitempty"`
	JobID        string        `json:"job_id,omitempty"`
	Intermediate bool          `json:"intermediate,omitempty"`
}

// Session represents a full persisted Euler conversation session.
type Session struct {
	ID             string        `json:"id"`
	Title          string        `json:"title"`
	CreatedAt      time.Time     `json:"created_at"`
	UpdatedAt      time.Time     `json:"updated_at"`
	WorkDir        string        `json:"work_dir,omitempty"`
	Model          string        `json:"model"`
	ThinkingEffort string        `json:"thinking_effort"`
	TurnCount      int           `json:"turn_count"`
	Messages       []llm.Message `json:"messages"`
	Blocks         []Block       `json:"blocks,omitempty"`
}

// Summary contains lightweight session metadata for the /resume picker.
type Summary struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	WorkDir        string    `json:"work_dir,omitempty"`
	Model          string    `json:"model"`
	ThinkingEffort string    `json:"thinking_effort"`
	TurnCount      int       `json:"turn_count"`
}

// Store persists Euler sessions as one JSON file per session inside dir.
type Store struct {
	dir string
}

// DefaultDir returns the default directory for storing Euler sessions:
// $EULER_SESSIONS_DIR, else $XDG_DATA_HOME/euler/sessions, else ~/.local/share/euler/sessions.
func DefaultDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_SESSIONS_DIR")); custom != "" {
		return custom, nil
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "euler", "sessions"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "euler", "sessions"), nil
}

// NewStore creates a Store backed by dir (creating the directory on first save).
func NewStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	return &Store{dir: dir}, nil
}

// Dir returns the directory path where session files are stored.
func (s *Store) Dir() string {
	return s.dir
}

// NewID generates a time-sortable unique session ID.
func NewID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// DeriveTitle builds a clean single-line title from the first user prompt.
func DeriveTitle(prompt string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(prompt)), " ")
	if clean == "" {
		return "(untitled session)"
	}
	runes := []rune(clean)
	if len(runes) > 64 {
		return string(runes[:61]) + "..."
	}
	return clean
}

func isValidID(id string) bool {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return false
	}
	return true
}

func (s *Store) pathFor(id string) (string, error) {
	if !isValidID(id) {
		return "", fmt.Errorf("invalid session id %q", id)
	}
	return filepath.Join(s.dir, id+".json"), nil
}

// Save writes a session atomically to disk.
func (s *Store) Save(sess Session) error {
	if !isValidID(sess.ID) {
		return fmt.Errorf("invalid session id %q", sess.ID)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create sessions dir: %w", err)
	}

	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session: %w", err)
	}

	target, err := s.pathFor(sess.ID)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(s.dir, ".session-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp session file: %w", err)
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
		return fmt.Errorf("chmod temp session file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp session file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp session file: %w", err)
	}

	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename session file: %w", err)
	}
	cleanup = false
	return nil
}

// Load reads a saved session by exact ID or unambiguous ID prefix.
func (s *Store) Load(idOrPrefix string) (Session, error) {
	if !isValidID(idOrPrefix) {
		return Session{}, fmt.Errorf("invalid session id %q", idOrPrefix)
	}

	exactPath, err := s.pathFor(idOrPrefix)
	if err != nil {
		return Session{}, err
	}
	if data, err := os.ReadFile(exactPath); err == nil {
		var sess Session
		if err := json.Unmarshal(data, &sess); err != nil {
			return Session{}, fmt.Errorf("decode session %q: %w", idOrPrefix, err)
		}
		return sess, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return Session{}, fmt.Errorf("read session %q: %w", idOrPrefix, err)
	}

	// Fallback to prefix match.
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Session{}, fmt.Errorf("session %q not found", idOrPrefix)
		}
		return Session{}, fmt.Errorf("list sessions dir: %w", err)
	}

	var matches []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if strings.HasPrefix(id, idOrPrefix) {
			matches = append(matches, id)
		}
	}
	if len(matches) == 0 {
		return Session{}, fmt.Errorf("session %q not found", idOrPrefix)
	}
	if len(matches) > 1 {
		return Session{}, fmt.Errorf("session prefix %q matches multiple sessions (%d)", idOrPrefix, len(matches))
	}

	matchPath, err := s.pathFor(matches[0])
	if err != nil {
		return Session{}, err
	}
	data, err := os.ReadFile(matchPath)
	if err != nil {
		return Session{}, fmt.Errorf("read session %q: %w", matches[0], err)
	}
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return Session{}, fmt.Errorf("decode session %q: %w", matches[0], err)
	}
	return sess, nil
}

// List returns summaries of all valid saved sessions sorted newest-first by UpdatedAt.
func (s *Store) List() ([]Summary, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read sessions dir: %w", err)
	}

	var summaries []Summary
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, entry.Name()))
		if err != nil {
			continue
		}
		var sum Summary
		if err := json.Unmarshal(data, &sum); err != nil {
			continue
		}
		if sum.ID == "" {
			sum.ID = strings.TrimSuffix(entry.Name(), ".json")
		}
		if sum.Title == "" {
			sum.Title = "(untitled session)"
		}
		summaries = append(summaries, sum)
	}

	sort.Slice(summaries, func(i, j int) bool {
		if !summaries[i].UpdatedAt.Equal(summaries[j].UpdatedAt) {
			return summaries[i].UpdatedAt.After(summaries[j].UpdatedAt)
		}
		return summaries[i].ID > summaries[j].ID
	})

	return summaries, nil
}
