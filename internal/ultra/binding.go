package ultra

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	bindingPrefixGit   = "git:"
	bindingPrefixNoGit = "nogit:"

	bindingMaxFileBytes = 64 * 1024
)

var (
	// ErrBindingInvalid indicates a malformed or corrupt persisted binding in Agent.Branch.
	ErrBindingInvalid = errors.New("ultra binding: invalid persisted binding")
	// ErrCheckoutMissing indicates the bound workspace path or checkout no longer exists.
	ErrCheckoutMissing = errors.New("ultra binding: checkout missing")
	// ErrCheckoutBroken indicates a corrupt or unreadable git directory, gitfile, or HEAD.
	ErrCheckoutBroken = errors.New("ultra binding: checkout broken")
	// ErrCheckoutMismatch indicates the canonical git directory or checkout root changed.
	ErrCheckoutMismatch = errors.New("ultra binding: checkout mismatch")
	// ErrBranchMismatch indicates the checked-out symbolic branch or detached HEAD changed.
	ErrBranchMismatch = errors.New("ultra binding: branch mismatch")
	// ErrWorkspaceIdentity indicates the bound directory was replaced or repointed via symlink.
	ErrWorkspaceIdentity = errors.New("ultra binding: workspace directory identity changed")
)

// BindingKind identifies the kind of local checkout or workspace pinned in Agent.Branch.
type BindingKind string

const (
	BindingNonGit      BindingKind = "nogit"
	BindingGitBranch   BindingKind = "branch"
	BindingGitRef      BindingKind = "ref"
	BindingGitDetached BindingKind = "detached"
)

// CheckoutBinding represents the canonical local execution identity of an agent's workspace.
// It is encoded losslessly into Agent.Branch so subsequent executions fail closed if the
// checkout is missing, broken, switched to another branch/commit, replaced, or repointed.
type CheckoutBinding struct {
	Kind         BindingKind
	Ref          string // branch name (without refs/heads/), full symbolic ref, or lowercase detached OID
	GitDir       string // canonical git directory (empty for BindingNonGit)
	WorktreeRoot string // canonical checkout root containing .git (populated on Inspect, not persisted)
	RealPath     string // canonical resolved path of Agent.Path
	Dev          uint64 // POSIX device ID of RealPath
	Ino          uint64 // POSIX inode number of RealPath
	legacy       bool   // true when parsed from a pre-existing bare branch/OID string
}

// IsGit reports whether the binding represents a git checkout.
func (b CheckoutBinding) IsGit() bool {
	return b.Kind == BindingGitBranch || b.Kind == BindingGitRef || b.Kind == BindingGitDetached
}

// Encode serializes the binding into its deterministic string representation for Agent.Branch.
func (b CheckoutBinding) Encode() string {
	id := strconv.FormatUint(b.Dev, 10) + ":" + strconv.FormatUint(b.Ino, 10)
	if !b.IsGit() {
		return bindingPrefixNoGit +
			"path=" + bindingEscape(b.RealPath) +
			";id=" + id
	}
	return bindingPrefixGit +
		string(b.Kind) + "=" + bindingEscape(b.Ref) +
		";gitdir=" + bindingEscape(b.GitDir) +
		";path=" + bindingEscape(b.RealPath) +
		";id=" + id
}

// ParseCheckoutBinding decodes a persisted Agent.Branch value into a CheckoutBinding.
// Structured bindings ("git:..." and "nogit:...") are parsed strictly. Bare branch names
// or detached hashes without a prefix are accepted as legacy git expectations and upgraded
// on successful verification.
func ParseCheckoutBinding(raw string) (CheckoutBinding, error) {
	if raw == "" {
		return CheckoutBinding{}, fmt.Errorf("%w: empty binding", ErrBindingInvalid)
	}
	if strings.ContainsRune(raw, 0) {
		return CheckoutBinding{}, fmt.Errorf("%w: binding contains NUL byte", ErrBindingInvalid)
	}
	if strings.HasPrefix(raw, bindingPrefixGit) {
		return parseStructuredGitBinding(strings.TrimPrefix(raw, bindingPrefixGit))
	}
	if strings.HasPrefix(raw, bindingPrefixNoGit) {
		return parseStructuredNoGitBinding(strings.TrimPrefix(raw, bindingPrefixNoGit))
	}
	return parseLegacyGitBinding(raw)
}

func parseStructuredGitBinding(body string) (CheckoutBinding, error) {
	fields, err := parseBindingFields(body)
	if err != nil {
		return CheckoutBinding{}, err
	}

	var kind BindingKind
	var ref string
	var refCount int
	for _, k := range []BindingKind{BindingGitBranch, BindingGitRef, BindingGitDetached} {
		if v, ok := fields[string(k)]; ok {
			kind = k
			ref = v
			refCount++
		}
	}
	if refCount != 1 {
		return CheckoutBinding{}, fmt.Errorf("%w: git binding must specify exactly one of branch, ref, or detached", ErrBindingInvalid)
	}
	if err := validateBindingRef(kind, ref); err != nil {
		return CheckoutBinding{}, err
	}

	gitDir, ok := fields["gitdir"]
	if !ok || gitDir == "" || !filepath.IsAbs(gitDir) {
		return CheckoutBinding{}, fmt.Errorf("%w: git binding requires absolute gitdir", ErrBindingInvalid)
	}
	realPath, ok := fields["path"]
	if !ok || realPath == "" || !filepath.IsAbs(realPath) {
		return CheckoutBinding{}, fmt.Errorf("%w: git binding requires absolute path", ErrBindingInvalid)
	}
	dev, ino, err := parseBindingDevIno(fields["id"])
	if err != nil {
		return CheckoutBinding{}, err
	}
	if len(fields) != 4 {
		return CheckoutBinding{}, fmt.Errorf("%w: unexpected fields in git binding", ErrBindingInvalid)
	}

	if kind == BindingGitDetached {
		ref = strings.ToLower(ref)
	}
	return CheckoutBinding{
		Kind:     kind,
		Ref:      ref,
		GitDir:   filepath.Clean(gitDir),
		RealPath: filepath.Clean(realPath),
		Dev:      dev,
		Ino:      ino,
	}, nil
}

func parseStructuredNoGitBinding(body string) (CheckoutBinding, error) {
	fields, err := parseBindingFields(body)
	if err != nil {
		return CheckoutBinding{}, err
	}
	realPath, ok := fields["path"]
	if !ok || realPath == "" || !filepath.IsAbs(realPath) {
		return CheckoutBinding{}, fmt.Errorf("%w: non-git binding requires absolute path", ErrBindingInvalid)
	}
	dev, ino, err := parseBindingDevIno(fields["id"])
	if err != nil {
		return CheckoutBinding{}, err
	}
	if len(fields) != 2 {
		return CheckoutBinding{}, fmt.Errorf("%w: unexpected fields in non-git binding", ErrBindingInvalid)
	}
	return CheckoutBinding{
		Kind:     BindingNonGit,
		RealPath: filepath.Clean(realPath),
		Dev:      dev,
		Ino:      ino,
	}, nil
}

func parseLegacyGitBinding(raw string) (CheckoutBinding, error) {
	if isGitObjectID(raw) {
		return CheckoutBinding{
			Kind:   BindingGitDetached,
			Ref:    strings.ToLower(raw),
			legacy: true,
		}, nil
	}
	if strings.HasPrefix(raw, "refs/") {
		if !isValidGitRefName(raw) {
			return CheckoutBinding{}, fmt.Errorf("%w: invalid git ref %q", ErrBindingInvalid, raw)
		}
		if strings.HasPrefix(raw, "refs/heads/") {
			branch := strings.TrimPrefix(raw, "refs/heads/")
			if branch == "" {
				return CheckoutBinding{}, fmt.Errorf("%w: empty branch ref %q", ErrBindingInvalid, raw)
			}
			return CheckoutBinding{
				Kind:   BindingGitBranch,
				Ref:    branch,
				legacy: true,
			}, nil
		}
		return CheckoutBinding{
			Kind:   BindingGitRef,
			Ref:    raw,
			legacy: true,
		}, nil
	}
	if !isValidGitRefName("refs/heads/" + raw) {
		return CheckoutBinding{}, fmt.Errorf("%w: invalid branch name %q", ErrBindingInvalid, raw)
	}
	return CheckoutBinding{
		Kind:   BindingGitBranch,
		Ref:    raw,
		legacy: true,
	}, nil
}

// Guard enforces stable local git checkout and non-git workspace execution bindings
// backed by Agent.Branch without spawning any external git binary.
type Guard struct{}

// Bind verifies an agent's persisted checkout binding before local execution,
// pinning Agent.Branch via store.Update on first local execution or on an
// intentional git init at the exact same bound path. Remote host agents skip
// local checkout validation completely.
func (g Guard) Bind(store *Store, agentID string) error {
	if store == nil {
		return errors.New("ultra binding: nil store")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return errors.New("ultra binding: empty agent id")
	}

	var (
		host      string
		path      string
		persisted string
	)
	if err := store.View(func(st *State) error {
		a := st.Agents[agentID]
		if a == nil {
			return fmt.Errorf("ultra binding: agent %q not found", agentID)
		}
		host = a.Host
		path = a.Path
		persisted = a.Branch
		return nil
	}); err != nil {
		return err
	}

	// Host mode delegates execution to a remote inventory machine; do not inspect local paths.
	if strings.TrimSpace(host) != "" {
		return nil
	}

	_, changed, err := g.Verify(path, persisted)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}

	// Re-verify inside the write transaction to prevent races with concurrent updates.
	return store.Update(func(st *State) error {
		a := st.Agents[agentID]
		if a == nil {
			return fmt.Errorf("ultra binding: agent %q not found", agentID)
		}
		if strings.TrimSpace(a.Host) != "" {
			return nil
		}
		next, stillChanged, err := g.Verify(a.Path, a.Branch)
		if err != nil {
			return err
		}
		if stillChanged {
			a.Branch = next.Encode()
			a.Updated = now()
		}
		return nil
	})
}

// Inspect resolves path to its real directory identity and nearest enclosing git
// checkout (supporting normal .git directories and worktree/submodule .git files)
// without spawning external git.
func (g Guard) Inspect(path string) (CheckoutBinding, error) {
	realPath, dev, ino, err := inspectRealDir(path)
	if err != nil {
		return CheckoutBinding{}, err
	}

	wtRoot, gitDir, found, err := findNearestCheckout(realPath)
	if err != nil {
		return CheckoutBinding{}, err
	}
	if !found {
		return CheckoutBinding{
			Kind:     BindingNonGit,
			RealPath: realPath,
			Dev:      dev,
			Ino:      ino,
		}, nil
	}

	if realPath == gitDir || strings.HasPrefix(realPath, gitDir+string(filepath.Separator)) {
		return CheckoutBinding{}, fmt.Errorf("%w: workspace path %q is inside git metadata directory %q", ErrCheckoutBroken, realPath, gitDir)
	}

	kind, ref, err := readGitHead(gitDir)
	if err != nil {
		return CheckoutBinding{}, err
	}

	return CheckoutBinding{
		Kind:         kind,
		Ref:          ref,
		GitDir:       gitDir,
		WorktreeRoot: wtRoot,
		RealPath:     realPath,
		Dev:          dev,
		Ino:          ino,
	}, nil
}

// Verify inspects path and validates it against the previously persisted Agent.Branch value.
// It returns the authoritative binding, whether Agent.Branch should be persisted/updated,
// and an error if validation fails.
func (g Guard) Verify(path, persisted string) (CheckoutBinding, bool, error) {
	cur, err := g.Inspect(path)
	if err != nil {
		return CheckoutBinding{}, false, err
	}

	if persisted == "" {
		return cur, true, nil
	}

	prev, err := ParseCheckoutBinding(persisted)
	if err != nil {
		return CheckoutBinding{}, false, err
	}

	if prev.legacy {
		if !cur.IsGit() {
			return CheckoutBinding{}, false, fmt.Errorf("%w: expected git %s %q, found non-git workspace at %q", ErrBranchMismatch, prev.Kind, prev.Ref, cur.RealPath)
		}
		if cur.Kind != prev.Kind || cur.Ref != prev.Ref {
			return CheckoutBinding{}, false, fmt.Errorf("%w: expected %s %q, got %s %q", ErrBranchMismatch, prev.Kind, prev.Ref, cur.Kind, cur.Ref)
		}
		return cur, true, nil
	}

	// Verify real directory identity first for both git and non-git workspaces to protect
	// against directory replacement or symlink repointing.
	if cur.RealPath != prev.RealPath || cur.Dev != prev.Dev || cur.Ino != prev.Ino {
		return CheckoutBinding{}, false, fmt.Errorf(
			"%w: expected %q (id=%d:%d), got %q (id=%d:%d)",
			ErrWorkspaceIdentity, prev.RealPath, prev.Dev, prev.Ino, cur.RealPath, cur.Dev, cur.Ino,
		)
	}

	if !prev.IsGit() {
		if !cur.IsGit() {
			return cur, false, nil
		}
		// Allow an intentional `git init` transition ONLY when initialized directly inside
		// the exact same bound workspace directory (not inherited from a parent repo and
		// not pointed elsewhere via an external gitfile).
		expectedGitDir := filepath.Join(prev.RealPath, ".git")
		if cur.WorktreeRoot != prev.RealPath || cur.GitDir != expectedGitDir {
			return CheckoutBinding{}, false, fmt.Errorf(
				"%w: non-git workspace %q cannot transition to external/parent checkout %q (gitdir=%q)",
				ErrCheckoutMismatch, prev.RealPath, cur.WorktreeRoot, cur.GitDir,
			)
		}
		return cur, true, nil
	}

	// Previously bound to a git checkout: never allow silent downgrade to non-git.
	if !cur.IsGit() {
		return CheckoutBinding{}, false, fmt.Errorf("%w: git checkout %q is no longer present at %q", ErrCheckoutMissing, prev.GitDir, cur.RealPath)
	}
	if cur.GitDir != prev.GitDir {
		return CheckoutBinding{}, false, fmt.Errorf("%w: expected gitdir %q, got %q", ErrCheckoutMismatch, prev.GitDir, cur.GitDir)
	}
	if cur.Kind != prev.Kind || cur.Ref != prev.Ref {
		return CheckoutBinding{}, false, fmt.Errorf("%w: expected %s %q, got %s %q", ErrBranchMismatch, prev.Kind, prev.Ref, cur.Kind, cur.Ref)
	}

	return cur, false, nil
}

// bindCheckout verifies an agent's persisted checkout binding before local writes
// and pins Agent.Branch on first local execution via store.Update.
func bindCheckout(store *Store, agentID string) error {
	return (Guard{}).Bind(store, agentID)
}

func inspectRealDir(rawPath string) (string, uint64, uint64, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", 0, 0, fmt.Errorf("%w: empty workspace path", ErrCheckoutMissing)
	}
	if strings.ContainsRune(rawPath, 0) {
		return "", 0, 0, fmt.Errorf("%w: workspace path contains NUL byte", ErrCheckoutMissing)
	}
	if !filepath.IsAbs(rawPath) {
		return "", 0, 0, fmt.Errorf("%w: workspace path %q must be absolute", ErrCheckoutMissing, rawPath)
	}

	cleaned := filepath.Clean(rawPath)
	if cleaned == "/" {
		return "", 0, 0, fmt.Errorf("%w: refusing to bind filesystem root /", ErrCheckoutBroken)
	}

	realPath, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, 0, fmt.Errorf("%w: workspace path %q does not exist", ErrCheckoutMissing, cleaned)
		}
		return "", 0, 0, fmt.Errorf("%w: resolve workspace path %q: %v", ErrCheckoutBroken, cleaned, err)
	}
	realPath = filepath.Clean(realPath)
	if realPath == "/" {
		return "", 0, 0, fmt.Errorf("%w: refusing to bind filesystem root /", ErrCheckoutBroken)
	}

	fi, err := os.Lstat(realPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, 0, fmt.Errorf("%w: workspace path %q does not exist", ErrCheckoutMissing, realPath)
		}
		return "", 0, 0, fmt.Errorf("%w: stat workspace path %q: %v", ErrCheckoutBroken, realPath, err)
	}
	if !fi.IsDir() {
		return "", 0, 0, fmt.Errorf("%w: workspace path %q is not a directory", ErrCheckoutBroken, realPath)
	}

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return "", 0, 0, fmt.Errorf("%w: unable to read directory identity for %q", ErrCheckoutBroken, realPath)
	}

	return realPath, uint64(st.Dev), uint64(st.Ino), nil
}

// findNearestCheckout walks upward from realPath looking for the nearest .git entry.
// If a .git entry exists but is unreadable or malformed, it fails closed instead of climbing further.
func findNearestCheckout(realPath string) (worktreeRoot string, gitDir string, found bool, err error) {
	dir := realPath
	for {
		gitEntry := filepath.Join(dir, ".git")
		_, lerr := os.Lstat(gitEntry)
		if lerr == nil {
			resolved, rerr := resolveGitEntry(dir, gitEntry)
			if rerr != nil {
				return "", "", false, rerr
			}
			return dir, resolved, true, nil
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return "", "", false, fmt.Errorf("%w: inspect %q: %v", ErrCheckoutBroken, gitEntry, lerr)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false, nil
		}
		dir = parent
	}
}

func resolveGitEntry(worktreeDir, gitEntry string) (string, error) {
	fi, err := os.Stat(gitEntry)
	if err != nil {
		return "", fmt.Errorf("%w: stat %q: %v", ErrCheckoutBroken, gitEntry, err)
	}

	var target string
	switch {
	case fi.IsDir():
		target = gitEntry
	case fi.Mode().IsRegular():
		target, err = parseGitFile(worktreeDir, gitEntry)
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("%w: %q is neither a git directory nor a gitfile", ErrCheckoutBroken, gitEntry)
	}

	canonGitDir, err := filepath.EvalSymlinks(filepath.Clean(target))
	if err != nil {
		return "", fmt.Errorf("%w: resolve gitdir %q: %v", ErrCheckoutBroken, target, err)
	}
	canonGitDir = filepath.Clean(canonGitDir)

	gfi, err := os.Stat(canonGitDir)
	if err != nil {
		return "", fmt.Errorf("%w: stat gitdir %q: %v", ErrCheckoutBroken, canonGitDir, err)
	}
	if !gfi.IsDir() {
		return "", fmt.Errorf("%w: gitdir %q is not a directory", ErrCheckoutBroken, canonGitDir)
	}

	// For linked worktrees, validate that commondir (if present) resolves to an existing directory.
	if err := validateCommonDir(canonGitDir); err != nil {
		return "", err
	}

	return canonGitDir, nil
}

func parseGitFile(worktreeDir, gitFile string) (string, error) {
	data, err := bindingReadBoundedFile(gitFile, bindingMaxFileBytes)
	if err != nil {
		return "", fmt.Errorf("%w: read gitfile %q: %v", ErrCheckoutBroken, gitFile, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%w: gitfile %q contains NUL byte", ErrCheckoutBroken, gitFile)
	}

	line := strings.TrimRight(string(data), "\r\n")
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return "", fmt.Errorf("%w: malformed gitfile %q", ErrCheckoutBroken, gitFile)
	}
	if !strings.HasPrefix(line, "gitdir:") {
		return "", fmt.Errorf("%w: gitfile %q missing gitdir: prefix", ErrCheckoutBroken, gitFile)
	}

	target := strings.TrimLeft(strings.TrimPrefix(line, "gitdir:"), " \t")
	if target == "" {
		return "", fmt.Errorf("%w: gitfile %q has empty gitdir target", ErrCheckoutBroken, gitFile)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(worktreeDir, target)
	}
	return filepath.Clean(target), nil
}

func validateCommonDir(gitDir string) error {
	commonFile := filepath.Join(gitDir, "commondir")
	data, err := bindingReadBoundedFile(commonFile, bindingMaxFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: read commondir %q: %v", ErrCheckoutBroken, commonFile, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("%w: commondir %q contains NUL byte", ErrCheckoutBroken, commonFile)
	}
	line := strings.TrimSpace(string(data))
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("%w: malformed commondir %q", ErrCheckoutBroken, commonFile)
	}
	target := line
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	fi, err := os.Stat(filepath.Clean(target))
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("%w: commondir target %q is unavailable", ErrCheckoutBroken, target)
	}
	return nil
}

func readGitHead(gitDir string) (BindingKind, string, error) {
	headPath := filepath.Join(gitDir, "HEAD")
	data, err := bindingReadBoundedFile(headPath, bindingMaxFileBytes)
	if err != nil {
		return "", "", fmt.Errorf("%w: read HEAD %q: %v", ErrCheckoutBroken, headPath, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", "", fmt.Errorf("%w: HEAD %q contains NUL byte", ErrCheckoutBroken, headPath)
	}

	line := strings.TrimRight(string(data), "\r\n")
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return "", "", fmt.Errorf("%w: malformed HEAD %q", ErrCheckoutBroken, headPath)
	}

	if strings.HasPrefix(line, "ref:") {
		ref := strings.TrimLeft(strings.TrimPrefix(line, "ref:"), " \t")
		if !isValidGitRefName(ref) {
			return "", "", fmt.Errorf("%w: invalid symbolic ref %q in %q", ErrCheckoutBroken, ref, headPath)
		}
		if strings.HasPrefix(ref, "refs/heads/") {
			branch := strings.TrimPrefix(ref, "refs/heads/")
			if branch == "" {
				return "", "", fmt.Errorf("%w: empty branch name in %q", ErrCheckoutBroken, headPath)
			}
			return BindingGitBranch, branch, nil
		}
		return BindingGitRef, ref, nil
	}

	if isGitObjectID(line) {
		return BindingGitDetached, strings.ToLower(line), nil
	}

	return "", "", fmt.Errorf("%w: unrecognized HEAD value in %q", ErrCheckoutBroken, headPath)
}

func bindingReadBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, errors.New("is a directory")
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d byte limit", maxBytes)
	}
	return data, nil
}

func isGitObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isValidGitRefName(ref string) bool {
	if ref == "" || ref == "@" {
		return false
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return false
	}
	if strings.Contains(ref, "//") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '~', '^', ':', '?', '*', '[', '\\':
			return false
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func validateBindingRef(kind BindingKind, ref string) error {
	switch kind {
	case BindingGitBranch:
		if ref == "" || !isValidGitRefName("refs/heads/"+ref) {
			return fmt.Errorf("%w: invalid branch %q", ErrBindingInvalid, ref)
		}
	case BindingGitRef:
		if !isValidGitRefName(ref) {
			return fmt.Errorf("%w: invalid ref %q", ErrBindingInvalid, ref)
		}
	case BindingGitDetached:
		if !isGitObjectID(ref) {
			return fmt.Errorf("%w: invalid detached commit hash %q", ErrBindingInvalid, ref)
		}
	default:
		return fmt.Errorf("%w: unknown binding kind %q", ErrBindingInvalid, kind)
	}
	return nil
}

func parseBindingFields(body string) (map[string]string, error) {
	if body == "" {
		return nil, fmt.Errorf("%w: empty binding payload", ErrBindingInvalid)
	}
	parts := strings.Split(body, ";")
	out := make(map[string]string, len(parts))
	for _, part := range parts {
		k, rawVal, ok := strings.Cut(part, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%w: malformed field %q", ErrBindingInvalid, part)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%w: duplicate field %q", ErrBindingInvalid, k)
		}
		val, err := bindingUnescape(rawVal)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid value for %q: %v", ErrBindingInvalid, k, err)
		}
		out[k] = val
	}
	return out, nil
}

func parseBindingDevIno(raw string) (uint64, uint64, error) {
	devStr, inoStr, ok := strings.Cut(raw, ":")
	if !ok || devStr == "" || inoStr == "" {
		return 0, 0, fmt.Errorf("%w: invalid directory id %q", ErrBindingInvalid, raw)
	}
	dev, err := strconv.ParseUint(devStr, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid device id %q", ErrBindingInvalid, devStr)
	}
	ino, err := strconv.ParseUint(inoStr, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid inode id %q", ErrBindingInvalid, inoStr)
	}
	return dev, ino, nil
}

// bindingEscape percent-encodes delimiters, whitespace, control characters, and non-ASCII
// bytes while preserving readable ASCII path and branch characters verbatim.
func bindingEscape(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x21 && c <= 0x7e && c != '%' && c != ';' && c != '=' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

func bindingUnescape(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", errors.New("truncated percent escape")
		}
		hi, ok1 := bindingUnhex(s[i+1])
		lo, ok2 := bindingUnhex(s[i+2])
		if !ok1 || !ok2 {
			return "", errors.New("invalid percent escape")
		}
		b.WriteByte((hi << 4) | lo)
		i += 2
	}
	return b.String(), nil
}

func bindingUnhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
