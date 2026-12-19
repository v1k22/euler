package chatgpt

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

var (
	validProfileRe = regexp.MustCompile(`^[a-z0-9_-]{1,48}$`)
	validHostIDRe  = regexp.MustCompile(`^urn:uuid:[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
)

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Type    string `json:"token_type"`
	Scope   string `json:"scope"`
	Seconds int64  `json:"expires_in"`
}

type session struct {
	Client, Subject string
	Expires         time.Time
	Tokens          tokens
}

// Profile is a local label for a single user and workspace ChatGPT OAuth registration.
type Profile struct {
	dir, file string
}

// DefaultDir returns $EULER_CHATGPT_DIR if set, else ~/.euler/chatgpt.
func DefaultDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_CHATGPT_DIR")); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "chatgpt"), nil
}

// Open opens a ChatGPT OAuth profile under DefaultDir() (~/.euler/chatgpt).
func Open(label string) (*Profile, error) {
	dir, err := DefaultDir()
	if err != nil {
		return nil, err
	}
	return OpenInDir(dir, label)
}

// OpenInDir opens a ChatGPT OAuth profile inside dir (ensuring 0700 private permissions).
func OpenInDir(dir, label string) (*Profile, error) {
	if !validProfileRe.MatchString(label) {
		return nil, errors.New("use 1–48 lowercase letters, digits, - or _ for the profile")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := secureDir(dir); err != nil {
		return nil, err
	}
	return &Profile{dir: dir, file: filepath.Join(dir, "profile-"+label+".dat")}, nil
}

// File returns the local credential file path for this profile.
func (p *Profile) File() string {
	return p.file
}

// IsLoggedIn reports whether this profile currently holds a stored plan-scoped OAuth token
// without making any network requests.
func (p *Profile) IsLoggedIn() bool {
	if p == nil || p.file == "" {
		return false
	}
	b, err := os.ReadFile(p.file)
	if err != nil {
		return false
	}
	b, err = unprotect(b)
	if err != nil {
		return false
	}
	var s session
	if json.Unmarshal(b, &s) != nil {
		return false
	}
	return s.Client != "" && s.Subject != "" && s.Tokens.Access != "" && hasPlan(s.Tokens)
}

func (p *Profile) locked(ctx context.Context, fn func(*session) error) error {
	lock := flock.New(filepath.Join(p.dir, "session.lock"))
	ok, err := lock.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("profile busy")
	}
	defer lock.Unlock()

	s := new(session)
	b, err := os.ReadFile(p.file)
	if err == nil {
		b, err = unprotect(b)
		if err != nil || json.Unmarshal(b, s) != nil || s.Client == "" || s.Subject == "" {
			return errors.New("could not open the stored registration")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return fn(s)
}

func (p *Profile) save(s *session) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	b, err = protect(b)
	if err != nil {
		return err
	}
	return writeAtomic(p.file, b)
}

func writeAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err = f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// hostID returns (or creates) the persistent UUID installation identifier.
// Called only under the installation lock.
func (p *Profile) hostID() (string, error) {
	path := filepath.Join(p.dir, "host-id")
	b, err := os.ReadFile(path)
	if err == nil {
		if !validHostIDRe.Match(b) {
			return "", errors.New("invalid local host ID")
		}
		return string(b), nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	b = make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	id := fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	return id, writeAtomic(path, []byte(id))
}
