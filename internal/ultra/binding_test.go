package ultra

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openBindingTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return store
}

func seedBindingAgent(t *testing.T, store *Store, a *Agent) {
	t.Helper()
	if err := store.Update(func(st *State) error {
		cp := *a
		st.Agents[cp.ID] = &cp
		return nil
	}); err != nil {
		t.Fatalf("seed agent %q: %v", a.ID, err)
	}
}

func readBindingAgentBranch(t *testing.T, store *Store, id string) string {
	t.Helper()
	var branch string
	if err := store.View(func(st *State) error {
		a := st.Agents[id]
		if a == nil {
			t.Fatalf("agent %q missing from store", id)
		}
		branch = a.Branch
		return nil
	}); err != nil {
		t.Fatalf("store.View: %v", err)
	}
	return branch
}

func bindingMustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
}

func bindingMustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	bindingMustMkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

// initFakeGitRepo creates a standard .git directory without spawning external git.
func initFakeGitRepo(t *testing.T, root, headContent string) string {
	t.Helper()
	gitDir := filepath.Join(root, ".git")
	bindingMustMkdirAll(t, filepath.Join(gitDir, "refs", "heads"))
	bindingMustMkdirAll(t, filepath.Join(gitDir, "objects"))
	bindingMustWriteFile(t, filepath.Join(gitDir, "HEAD"), headContent)
	return gitDir
}

// initFakeWorktree creates a linked worktree .git file and matching metadata directory
// under mainGitDir/worktrees/<name> without spawning external git.
func initFakeWorktree(t *testing.T, mainGitDir, name, wtRoot, headContent string, relativeGitFile bool) string {
	t.Helper()
	wtGitDir := filepath.Join(mainGitDir, "worktrees", name)
	bindingMustMkdirAll(t, wtGitDir)
	bindingMustMkdirAll(t, wtRoot)
	bindingMustWriteFile(t, filepath.Join(wtGitDir, "HEAD"), headContent)
	bindingMustWriteFile(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
	bindingMustWriteFile(t, filepath.Join(wtGitDir, "gitdir"), filepath.Join(wtRoot, ".git")+"\n")

	target := wtGitDir
	if relativeGitFile {
		rel, err := filepath.Rel(wtRoot, wtGitDir)
		if err != nil {
			t.Fatalf("filepath.Rel: %v", err)
		}
		target = rel
	}
	bindingMustWriteFile(t, filepath.Join(wtRoot, ".git"), "gitdir: "+target+"\n")
	return wtGitDir
}

func bindingCanonicalPath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", p, err)
	}
	return filepath.Clean(resolved)
}

func TestBindCheckoutNormalRepoAndSwitchAfterInitialBinding(t *testing.T) {
	store := openBindingTestStore(t)
	repo := filepath.Join(t.TempDir(), "repo")
	gitDir := initFakeGitRepo(t, repo, "ref: refs/heads/main\n")

	seedBindingAgent(t, store, &Agent{
		ID:      "senior-1",
		Role:    "senior",
		Project: repo,
		Path:    repo,
	})

	// First local execution pins symbolic branch and canonical gitdir via store.Update.
	if err := bindCheckout(store, "senior-1"); err != nil {
		t.Fatalf("first bindCheckout: %v", err)
	}
	persisted := readBindingAgentBranch(t, store, "senior-1")
	parsed, err := ParseCheckoutBinding(persisted)
	if err != nil {
		t.Fatalf("ParseCheckoutBinding(%q): %v", persisted, err)
	}
	if parsed.Kind != BindingGitBranch || parsed.Ref != "main" {
		t.Fatalf("unexpected branch binding: %+v", parsed)
	}
	if want := bindingCanonicalPath(t, gitDir); parsed.GitDir != want {
		t.Fatalf("gitdir mismatch: got %q want %q", parsed.GitDir, want)
	}

	// Second execution on the same branch succeeds and leaves Agent.Branch unchanged.
	if err := bindCheckout(store, "senior-1"); err != nil {
		t.Fatalf("second bindCheckout on same branch: %v", err)
	}
	if got := readBindingAgentBranch(t, store, "senior-1"); got != persisted {
		t.Fatalf("persisted branch changed unexpectedly: got %q want %q", got, persisted)
	}

	// Switching branch after initial binding must fail closed without mutating Agent.Branch.
	bindingMustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/feat/other\n")
	err = bindCheckout(store, "senior-1")
	if !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch after branch switch, got %v", err)
	}
	if got := readBindingAgentBranch(t, store, "senior-1"); got != persisted {
		t.Fatalf("Agent.Branch mutated on failed verification: got %q want %q", got, persisted)
	}

	// Switching to detached HEAD after pinning a symbolic branch must also fail.
	bindingMustWriteFile(t, filepath.Join(gitDir, "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
	err = bindCheckout(store, "senior-1")
	if !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch on branch->detached switch, got %v", err)
	}
}

func TestBindCheckoutDetachedHead(t *testing.T) {
	store := openBindingTestStore(t)
	sha1Upper := "ABCDEF0123456789ABCDEF0123456789ABCDEF01"
	sha1Other := "1111111111111111111111111111111111111111"
	sha256 := strings.Repeat("a1b2c3d4", 8)

	repo1 := filepath.Join(t.TempDir(), "detached-sha1")
	gitDir1 := initFakeGitRepo(t, repo1, sha1Upper+"\n")
	seedBindingAgent(t, store, &Agent{ID: "det-1", Role: "senior", Path: repo1})

	if err := bindCheckout(store, "det-1"); err != nil {
		t.Fatalf("bindCheckout detached sha1: %v", err)
	}
	parsed, err := ParseCheckoutBinding(readBindingAgentBranch(t, store, "det-1"))
	if err != nil {
		t.Fatalf("ParseCheckoutBinding: %v", err)
	}
	if parsed.Kind != BindingGitDetached || parsed.Ref != strings.ToLower(sha1Upper) {
		t.Fatalf("unexpected detached binding: %+v", parsed)
	}
	if err := bindCheckout(store, "det-1"); err != nil {
		t.Fatalf("re-verify detached sha1: %v", err)
	}

	// Moving detached HEAD to a different commit must fail.
	bindingMustWriteFile(t, filepath.Join(gitDir1, "HEAD"), sha1Other+"\n")
	if err := bindCheckout(store, "det-1"); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch on detached commit move, got %v", err)
	}

	// Switching from detached HEAD to a symbolic branch must fail.
	bindingMustWriteFile(t, filepath.Join(gitDir1, "HEAD"), "ref: refs/heads/main\n")
	if err := bindCheckout(store, "det-1"); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch on detached->branch switch, got %v", err)
	}

	// SHA-256 detached HEAD is also supported.
	repo2 := filepath.Join(t.TempDir(), "detached-sha256")
	initFakeGitRepo(t, repo2, sha256+"\n")
	seedBindingAgent(t, store, &Agent{ID: "det-2", Role: "senior", Path: repo2})
	if err := bindCheckout(store, "det-2"); err != nil {
		t.Fatalf("bindCheckout detached sha256: %v", err)
	}
}

func TestBindCheckoutNonGitWorkspaceReplacementSymlinkAndGitInit(t *testing.T) {
	t.Run("non-git steady state and directory replacement refused", func(t *testing.T) {
		store := openBindingTestStore(t)
		base := t.TempDir()
		ws := filepath.Join(base, "plain-ws")
		bindingMustMkdirAll(t, ws)

		seedBindingAgent(t, store, &Agent{ID: "ng-1", Role: "senior", Path: ws})
		if err := bindCheckout(store, "ng-1"); err != nil {
			t.Fatalf("initial non-git bindCheckout: %v", err)
		}
		persisted := readBindingAgentBranch(t, store, "ng-1")
		parsed, err := ParseCheckoutBinding(persisted)
		if err != nil {
			t.Fatalf("ParseCheckoutBinding: %v", err)
		}
		if parsed.Kind != BindingNonGit || parsed.RealPath != bindingCanonicalPath(t, ws) {
			t.Fatalf("unexpected non-git binding: %+v", parsed)
		}

		// Steady-state validation succeeds.
		if err := bindCheckout(store, "ng-1"); err != nil {
			t.Fatalf("repeat non-git bindCheckout: %v", err)
		}

		// Replace directory at the same path (keep old dir alive via rename so inode cannot be reused).
		backup := filepath.Join(base, "plain-ws-old")
		if err := os.Rename(ws, backup); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		bindingMustMkdirAll(t, ws)

		if err := bindCheckout(store, "ng-1"); !errors.Is(err, ErrWorkspaceIdentity) {
			t.Fatalf("expected ErrWorkspaceIdentity after directory replacement, got %v", err)
		}
	})

	t.Run("non-git replaced by symlink to other or moved dir refused", func(t *testing.T) {
		store := openBindingTestStore(t)
		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		other := filepath.Join(base, "other")
		bindingMustMkdirAll(t, ws)
		bindingMustMkdirAll(t, other)

		seedBindingAgent(t, store, &Agent{ID: "ng-sym", Role: "senior", Path: ws})
		if err := bindCheckout(store, "ng-sym"); err != nil {
			t.Fatalf("initial bindCheckout: %v", err)
		}

		// Move original directory aside and symlink ws -> moved (same inode via Stat, different RealPath).
		moved := filepath.Join(base, "ws-moved")
		if err := os.Rename(ws, moved); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		if err := os.Symlink(moved, ws); err != nil {
			t.Fatalf("Symlink(moved): %v", err)
		}
		if err := bindCheckout(store, "ng-sym"); !errors.Is(err, ErrWorkspaceIdentity) {
			t.Fatalf("expected ErrWorkspaceIdentity after move+symlink, got %v", err)
		}

		// Repoint symlink to completely different directory.
		if err := os.Remove(ws); err != nil {
			t.Fatalf("Remove symlink: %v", err)
		}
		if err := os.Symlink(other, ws); err != nil {
			t.Fatalf("Symlink(other): %v", err)
		}
		if err := bindCheckout(store, "ng-sym"); !errors.Is(err, ErrWorkspaceIdentity) {
			t.Fatalf("expected ErrWorkspaceIdentity after symlink to other dir, got %v", err)
		}
	})

	t.Run("symlink workspace retargeting refused", func(t *testing.T) {
		store := openBindingTestStore(t)
		base := t.TempDir()
		dirA := filepath.Join(base, "dir-a")
		dirB := filepath.Join(base, "dir-b")
		link := filepath.Join(base, "link")
		bindingMustMkdirAll(t, dirA)
		bindingMustMkdirAll(t, dirB)
		if err := os.Symlink(dirA, link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		seedBindingAgent(t, store, &Agent{ID: "ng-retarget", Role: "senior", Path: link})
		if err := bindCheckout(store, "ng-retarget"); err != nil {
			t.Fatalf("initial bind via symlink: %v", err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if err := os.Symlink(dirB, link); err != nil {
			t.Fatalf("Symlink(dirB): %v", err)
		}
		if err := bindCheckout(store, "ng-retarget"); !errors.Is(err, ErrWorkspaceIdentity) {
			t.Fatalf("expected ErrWorkspaceIdentity after retargeting symlink, got %v", err)
		}
	})

	t.Run("intentional git init transitions only at exact same path", func(t *testing.T) {
		store := openBindingTestStore(t)
		base := t.TempDir()
		ws := filepath.Join(base, "fresh")
		bindingMustMkdirAll(t, ws)

		seedBindingAgent(t, store, &Agent{ID: "ng-init", Role: "senior", Path: ws})
		if err := bindCheckout(store, "ng-init"); err != nil {
			t.Fatalf("initial non-git bind: %v", err)
		}

		// Simulate `git init` in the exact same directory.
		gitDir := initFakeGitRepo(t, ws, "ref: refs/heads/main\n")
		if err := bindCheckout(store, "ng-init"); err != nil {
			t.Fatalf("transition after git init at same path: %v", err)
		}

		parsed, err := ParseCheckoutBinding(readBindingAgentBranch(t, store, "ng-init"))
		if err != nil {
			t.Fatalf("ParseCheckoutBinding after transition: %v", err)
		}
		if parsed.Kind != BindingGitBranch || parsed.Ref != "main" || parsed.GitDir != bindingCanonicalPath(t, gitDir) {
			t.Fatalf("unexpected transitioned binding: %+v", parsed)
		}

		// Once transitioned to git, subsequent branch switches must be refused.
		bindingMustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/other\n")
		if err := bindCheckout(store, "ng-init"); !errors.Is(err, ErrBranchMismatch) {
			t.Fatalf("expected ErrBranchMismatch after post-init branch switch, got %v", err)
		}
	})

	t.Run("non-git refuses parent git init, replaced git repo, or external gitfile", func(t *testing.T) {
		store := openBindingTestStore(t)

		// 1. Parent directory runs git init -> must NOT transition child non-git workspace.
		parentBase := t.TempDir()
		parentDir := filepath.Join(parentBase, "parent")
		childWS := filepath.Join(parentDir, "sub")
		bindingMustMkdirAll(t, childWS)
		seedBindingAgent(t, store, &Agent{ID: "ng-parent-init", Role: "senior", Path: childWS})
		if err := bindCheckout(store, "ng-parent-init"); err != nil {
			t.Fatalf("initial child non-git bind: %v", err)
		}
		initFakeGitRepo(t, parentDir, "ref: refs/heads/main\n")
		if err := bindCheckout(store, "ng-parent-init"); !errors.Is(err, ErrCheckoutMismatch) {
			t.Fatalf("expected ErrCheckoutMismatch when parent initialized git, got %v", err)
		}

		// 2. Directory replaced with a fresh git repo at same path -> inode changed -> refused.
		replBase := t.TempDir()
		replWS := filepath.Join(replBase, "ws")
		bindingMustMkdirAll(t, replWS)
		seedBindingAgent(t, store, &Agent{ID: "ng-replaced-repo", Role: "senior", Path: replWS})
		if err := bindCheckout(store, "ng-replaced-repo"); err != nil {
			t.Fatalf("initial bind: %v", err)
		}
		if err := os.Rename(replWS, filepath.Join(replBase, "ws-old")); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		initFakeGitRepo(t, replWS, "ref: refs/heads/main\n")
		if err := bindCheckout(store, "ng-replaced-repo"); !errors.Is(err, ErrWorkspaceIdentity) {
			t.Fatalf("expected ErrWorkspaceIdentity when replaced by fresh repo, got %v", err)
		}

		// 3. External .git pointer file planted inside non-git workspace -> refused.
		extBase := t.TempDir()
		extRepo := filepath.Join(extBase, "ext-repo")
		extGitDir := initFakeGitRepo(t, extRepo, "ref: refs/heads/main\n")
		plantedWS := filepath.Join(extBase, "planted")
		bindingMustMkdirAll(t, plantedWS)
		seedBindingAgent(t, store, &Agent{ID: "ng-planted", Role: "senior", Path: plantedWS})
		if err := bindCheckout(store, "ng-planted"); err != nil {
			t.Fatalf("initial bind: %v", err)
		}
		bindingMustWriteFile(t, filepath.Join(plantedWS, ".git"), "gitdir: "+extGitDir+"\n")
		if err := bindCheckout(store, "ng-planted"); !errors.Is(err, ErrCheckoutMismatch) {
			t.Fatalf("expected ErrCheckoutMismatch for planted external gitfile, got %v", err)
		}
	})
}

func TestBindCheckoutMissingAndBrokenCheckouts(t *testing.T) {
	store := openBindingTestStore(t)
	base := t.TempDir()

	// Missing directory on first bind.
	missingPath := filepath.Join(base, "does-not-exist")
	seedBindingAgent(t, store, &Agent{ID: "miss-1", Role: "senior", Path: missingPath})
	if err := bindCheckout(store, "miss-1"); !errors.Is(err, ErrCheckoutMissing) {
		t.Fatalf("expected ErrCheckoutMissing for missing dir, got %v", err)
	}

	// Regular file as Agent.Path.
	filePath := filepath.Join(base, "file.txt")
	bindingMustWriteFile(t, filePath, "not a dir")
	seedBindingAgent(t, store, &Agent{ID: "file-1", Role: "senior", Path: filePath})
	if err := bindCheckout(store, "file-1"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken for file path, got %v", err)
	}

	// Bound repo deleted after initial binding.
	vanish := filepath.Join(base, "vanish")
	initFakeGitRepo(t, vanish, "ref: refs/heads/main\n")
	seedBindingAgent(t, store, &Agent{ID: "vanish-1", Role: "senior", Path: vanish})
	if err := bindCheckout(store, "vanish-1"); err != nil {
		t.Fatalf("initial bind: %v", err)
	}
	if err := os.RemoveAll(vanish); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if err := bindCheckout(store, "vanish-1"); !errors.Is(err, ErrCheckoutMissing) {
		t.Fatalf("expected ErrCheckoutMissing after checkout deleted, got %v", err)
	}

	// .git removed after initial git binding (never silently downgrade git -> non-git).
	stripped := filepath.Join(base, "stripped")
	strippedGit := initFakeGitRepo(t, stripped, "ref: refs/heads/main\n")
	seedBindingAgent(t, store, &Agent{ID: "strip-1", Role: "senior", Path: stripped})
	if err := bindCheckout(store, "strip-1"); err != nil {
		t.Fatalf("initial bind: %v", err)
	}
	if err := os.RemoveAll(strippedGit); err != nil {
		t.Fatalf("RemoveAll(.git): %v", err)
	}
	if err := bindCheckout(store, "strip-1"); !errors.Is(err, ErrCheckoutMissing) {
		t.Fatalf("expected ErrCheckoutMissing when .git removed, got %v", err)
	}

	// Missing HEAD.
	noHead := filepath.Join(base, "no-head")
	bindingMustMkdirAll(t, filepath.Join(noHead, ".git"))
	seedBindingAgent(t, store, &Agent{ID: "broken-nohead", Role: "senior", Path: noHead})
	if err := bindCheckout(store, "broken-nohead"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken for missing HEAD, got %v", err)
	}

	// Garbage HEAD.
	badHead := filepath.Join(base, "bad-head")
	initFakeGitRepo(t, badHead, "not-a-valid-ref-or-hash\n")
	seedBindingAgent(t, store, &Agent{ID: "broken-badhead", Role: "senior", Path: badHead})
	if err := bindCheckout(store, "broken-badhead"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken for garbage HEAD, got %v", err)
	}

	// Broken worktree .git file (bad prefix and missing target).
	badGitFile := filepath.Join(base, "bad-gitfile")
	bindingMustMkdirAll(t, badGitFile)
	bindingMustWriteFile(t, filepath.Join(badGitFile, ".git"), "wrong: /tmp\n")
	seedBindingAgent(t, store, &Agent{ID: "broken-gitfile", Role: "senior", Path: badGitFile})
	if err := bindCheckout(store, "broken-gitfile"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken for bad gitfile, got %v", err)
	}

	// Workspace pointing inside .git metadata dir itself.
	metaRepo := filepath.Join(base, "meta-repo")
	metaGit := initFakeGitRepo(t, metaRepo, "ref: refs/heads/main\n")
	seedBindingAgent(t, store, &Agent{ID: "broken-inside-git", Role: "senior", Path: filepath.Join(metaGit, "objects")})
	if err := bindCheckout(store, "broken-inside-git"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken when Agent.Path is inside .git, got %v", err)
	}

	// Corrupt persisted binding.
	okRepo := filepath.Join(base, "ok-repo")
	initFakeGitRepo(t, okRepo, "ref: refs/heads/main\n")
	seedBindingAgent(t, store, &Agent{ID: "corrupt-persisted", Role: "senior", Path: okRepo, Branch: "git:branch=main;broken"})
	if err := bindCheckout(store, "corrupt-persisted"); !errors.Is(err, ErrBindingInvalid) {
		t.Fatalf("expected ErrBindingInvalid for corrupt persisted binding, got %v", err)
	}
}

func TestBindCheckoutGitWorktree(t *testing.T) {
	store := openBindingTestStore(t)
	base := t.TempDir()

	mainRepo := filepath.Join(base, "main")
	mainGitDir := initFakeGitRepo(t, mainRepo, "ref: refs/heads/main\n")

	// Worktree with absolute gitdir pointer.
	wtAbs := filepath.Join(base, "wt-abs")
	wtAbsGitDir := initFakeWorktree(t, mainGitDir, "wt-abs", wtAbs, "ref: refs/heads/feat/wt-abs\n", false)

	// Worktree with relative gitdir pointer and agent bound to a nested subdir inside it.
	wtRel := filepath.Join(base, "wt-rel")
	wtRelGitDir := initFakeWorktree(t, mainGitDir, "wt-rel", wtRel, "ref: refs/heads/feat/wt-rel\n", true)
	wtRelSub := filepath.Join(wtRel, "cmd", "app")
	bindingMustMkdirAll(t, wtRelSub)

	seedBindingAgent(t, store, &Agent{ID: "wt-1", Role: "senior", Path: wtAbs})
	seedBindingAgent(t, store, &Agent{ID: "wt-2", Role: "junior", Path: wtRelSub})

	if err := bindCheckout(store, "wt-1"); err != nil {
		t.Fatalf("bind wt-1: %v", err)
	}
	if err := bindCheckout(store, "wt-2"); err != nil {
		t.Fatalf("bind wt-2: %v", err)
	}

	b1, err := ParseCheckoutBinding(readBindingAgentBranch(t, store, "wt-1"))
	if err != nil {
		t.Fatalf("ParseCheckoutBinding(wt-1): %v", err)
	}
	if b1.Kind != BindingGitBranch || b1.Ref != "feat/wt-abs" || b1.GitDir != bindingCanonicalPath(t, wtAbsGitDir) {
		t.Fatalf("unexpected wt-1 binding: %+v", b1)
	}

	b2, err := ParseCheckoutBinding(readBindingAgentBranch(t, store, "wt-2"))
	if err != nil {
		t.Fatalf("ParseCheckoutBinding(wt-2): %v", err)
	}
	if b2.Kind != BindingGitBranch || b2.Ref != "feat/wt-rel" || b2.GitDir != bindingCanonicalPath(t, wtRelGitDir) {
		t.Fatalf("unexpected wt-2 binding: %+v", b2)
	}

	// Switching main repo branch does not affect either linked worktree.
	bindingMustWriteFile(t, filepath.Join(mainGitDir, "HEAD"), "ref: refs/heads/main-other\n")
	if err := bindCheckout(store, "wt-1"); err != nil {
		t.Fatalf("wt-1 should remain valid after main repo branch switch: %v", err)
	}
	if err := bindCheckout(store, "wt-2"); err != nil {
		t.Fatalf("wt-2 should remain valid after main repo branch switch: %v", err)
	}

	// Switching wt-1's own HEAD must fail.
	bindingMustWriteFile(t, filepath.Join(wtAbsGitDir, "HEAD"), "ref: refs/heads/other\n")
	if err := bindCheckout(store, "wt-1"); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch after worktree branch switch, got %v", err)
	}

	// Repointing wt-2's .git file to another gitdir (even with identical branch name!) must fail.
	altRepo := filepath.Join(base, "alt")
	altGitDir := initFakeGitRepo(t, altRepo, "ref: refs/heads/feat/wt-rel\n")
	bindingMustWriteFile(t, filepath.Join(wtRel, ".git"), "gitdir: "+altGitDir+"\n")
	if err := bindCheckout(store, "wt-2"); !errors.Is(err, ErrCheckoutMismatch) {
		t.Fatalf("expected ErrCheckoutMismatch when worktree gitdir changes, got %v", err)
	}

	// Broken commondir inside worktree metadata must be refused.
	brokenWT := filepath.Join(base, "wt-broken-common")
	brokenWTGitDir := initFakeWorktree(t, mainGitDir, "wt-broken-common", brokenWT, "ref: refs/heads/wt-bad\n", false)
	bindingMustWriteFile(t, filepath.Join(brokenWTGitDir, "commondir"), "/nonexistent/commondir\n")
	seedBindingAgent(t, store, &Agent{ID: "wt-3", Role: "senior", Path: brokenWT})
	if err := bindCheckout(store, "wt-3"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken for broken commondir, got %v", err)
	}
}

func TestBindCheckoutParentRepo(t *testing.T) {
	store := openBindingTestStore(t)
	base := t.TempDir()

	parentRepo := filepath.Join(base, "monorepo")
	parentGitDir := initFakeGitRepo(t, parentRepo, "ref: refs/heads/release/v1\n")
	subDir := filepath.Join(parentRepo, "services", "billing")
	bindingMustMkdirAll(t, subDir)

	seedBindingAgent(t, store, &Agent{ID: "sub-1", Role: "junior", Path: subDir})
	if err := bindCheckout(store, "sub-1"); err != nil {
		t.Fatalf("initial bind in subdir of parent repo: %v", err)
	}

	parsed, err := ParseCheckoutBinding(readBindingAgentBranch(t, store, "sub-1"))
	if err != nil {
		t.Fatalf("ParseCheckoutBinding: %v", err)
	}
	if parsed.Kind != BindingGitBranch || parsed.Ref != "release/v1" {
		t.Fatalf("unexpected parent repo binding: %+v", parsed)
	}
	if parsed.GitDir != bindingCanonicalPath(t, parentGitDir) {
		t.Fatalf("expected parent gitdir %q, got %q", bindingCanonicalPath(t, parentGitDir), parsed.GitDir)
	}
	if parsed.RealPath != bindingCanonicalPath(t, subDir) {
		t.Fatalf("expected bound subdir realpath %q, got %q", bindingCanonicalPath(t, subDir), parsed.RealPath)
	}

	// Steady-state check succeeds.
	if err := bindCheckout(store, "sub-1"); err != nil {
		t.Fatalf("re-verify subdir binding: %v", err)
	}

	// Switching parent repo branch fails closed.
	bindingMustWriteFile(t, filepath.Join(parentGitDir, "HEAD"), "ref: refs/heads/main\n")
	if err := bindCheckout(store, "sub-1"); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch after parent repo branch switch, got %v", err)
	}

	// A broken .git file in a subdirectory must fail closed and NOT fall through to parent repo.
	brokenSub := filepath.Join(parentRepo, "services", "corrupt")
	bindingMustMkdirAll(t, brokenSub)
	bindingMustWriteFile(t, filepath.Join(brokenSub, ".git"), "not-a-gitdir-directive\n")
	seedBindingAgent(t, store, &Agent{ID: "sub-broken", Role: "junior", Path: brokenSub})
	if err := bindCheckout(store, "sub-broken"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken (no fallback to parent repo), got %v", err)
	}
}

func TestBindCheckoutNestedWorkspace(t *testing.T) {
	store := openBindingTestStore(t)
	base := t.TempDir()

	// Outer parent repo.
	outer := filepath.Join(base, "outer")
	outerGit := initFakeGitRepo(t, outer, "ref: refs/heads/outer-main\n")

	// 1. Nested standalone repo inside outer repo.
	nested := filepath.Join(outer, "nested-repo")
	nestedGit := initFakeGitRepo(t, nested, "ref: refs/heads/nested-feat\n")
	nestedDeep := filepath.Join(nested, "pkg", "core")
	bindingMustMkdirAll(t, nestedDeep)

	seedBindingAgent(t, store, &Agent{ID: "nested-1", Role: "senior", Path: nestedDeep})
	if err := bindCheckout(store, "nested-1"); err != nil {
		t.Fatalf("bind nested repo subdir: %v", err)
	}
	parsed, err := ParseCheckoutBinding(readBindingAgentBranch(t, store, "nested-1"))
	if err != nil {
		t.Fatalf("ParseCheckoutBinding: %v", err)
	}
	if parsed.Ref != "nested-feat" || parsed.GitDir != bindingCanonicalPath(t, nestedGit) {
		t.Fatalf("expected nearest nested checkout, got %+v", parsed)
	}

	// Switching outer repo branch must not disturb the nested repo binding.
	bindingMustWriteFile(t, filepath.Join(outerGit, "HEAD"), "ref: refs/heads/outer-dev\n")
	if err := bindCheckout(store, "nested-1"); err != nil {
		t.Fatalf("nested repo should remain valid after outer branch switch: %v", err)
	}

	// Switching nested repo branch must be refused.
	bindingMustWriteFile(t, filepath.Join(nestedGit, "HEAD"), "ref: refs/heads/nested-other\n")
	if err := bindCheckout(store, "nested-1"); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch after nested repo branch switch, got %v", err)
	}

	// 2. Subdirectory initially bound to outer repo; initializing a nested .git inside it
	//    (even on the exact same branch name!) must be refused because canonical gitdir changed.
	subBoundOuter := filepath.Join(outer, "workspace-sub")
	bindingMustMkdirAll(t, subBoundOuter)
	seedBindingAgent(t, store, &Agent{ID: "nested-2", Role: "junior", Path: subBoundOuter})
	if err := bindCheckout(store, "nested-2"); err != nil {
		t.Fatalf("initial bind to outer repo: %v", err)
	}
	initFakeGitRepo(t, subBoundOuter, "ref: refs/heads/outer-dev\n")
	if err := bindCheckout(store, "nested-2"); !errors.Is(err, ErrCheckoutMismatch) {
		t.Fatalf("expected ErrCheckoutMismatch when nested repo shadows outer repo, got %v", err)
	}
}

func TestBindCheckoutHostModeSkipsValidation(t *testing.T) {
	store := openBindingTestStore(t)
	seedBindingAgent(t, store, &Agent{
		ID:     "remote-1",
		Role:   "senior",
		Host:   "gpu-box-01",
		Path:   "/nonexistent/remote/workspace",
		Branch: "",
	})

	if err := bindCheckout(store, "remote-1"); err != nil {
		t.Fatalf("host mode should skip local validation, got %v", err)
	}
	if got := readBindingAgentBranch(t, store, "remote-1"); got != "" {
		t.Fatalf("host mode should not mutate Agent.Branch, got %q", got)
	}
}

func TestBindCheckoutLegacyBranchAndSpecialCharacters(t *testing.T) {
	store := openBindingTestStore(t)
	base := t.TempDir()

	// Path containing spaces, semicolon, equals, and percent must encode/decode losslessly.
	weirdRepo := filepath.Join(base, "my repo;v=1%test")
	weirdGit := initFakeGitRepo(t, weirdRepo, "ref: refs/heads/feat/v1=a;b%20\n")

	// Pre-existing bare branch mismatch fails cleanly.
	seedBindingAgent(t, store, &Agent{
		ID:     "legacy-mismatch",
		Role:   "senior",
		Path:   weirdRepo,
		Branch: "main",
	})
	if err := bindCheckout(store, "legacy-mismatch"); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch for mismatched legacy branch, got %v", err)
	}

	// Pre-existing matching bare branch validates and upgrades to canonical pinned binding.
	seedBindingAgent(t, store, &Agent{
		ID:     "legacy-ok",
		Role:   "senior",
		Path:   weirdRepo,
		Branch: "feat/v1=a;b%20",
	})
	if err := bindCheckout(store, "legacy-ok"); err != nil {
		t.Fatalf("legacy matching branch should succeed and upgrade: %v", err)
	}
	upgraded := readBindingAgentBranch(t, store, "legacy-ok")
	if !strings.HasPrefix(upgraded, bindingPrefixGit) {
		t.Fatalf("expected upgraded structured binding, got %q", upgraded)
	}
	parsed, err := ParseCheckoutBinding(upgraded)
	if err != nil {
		t.Fatalf("ParseCheckoutBinding(%q): %v", upgraded, err)
	}
	if parsed.Ref != "feat/v1=a;b%20" || parsed.GitDir != bindingCanonicalPath(t, weirdGit) || parsed.RealPath != bindingCanonicalPath(t, weirdRepo) {
		t.Fatalf("round-trip mismatch for special characters: %+v", parsed)
	}
	if err := bindCheckout(store, "legacy-ok"); err != nil {
		t.Fatalf("re-verify upgraded special-char binding: %v", err)
	}
}

func TestBindCheckoutInputErrors(t *testing.T) {
	if err := bindCheckout(nil, "leader"); err == nil {
		t.Fatal("expected error for nil store")
	}

	store := openBindingTestStore(t)
	if err := bindCheckout(store, ""); err == nil {
		t.Fatal("expected error for empty agent id")
	}
	if err := bindCheckout(store, "unknown-agent"); err == nil {
		t.Fatal("expected error for unknown agent id")
	}

	seedBindingAgent(t, store, &Agent{ID: "rel", Role: "senior", Path: "relative/path"})
	if err := bindCheckout(store, "rel"); !errors.Is(err, ErrCheckoutMissing) {
		t.Fatalf("expected ErrCheckoutMissing for relative path, got %v", err)
	}

	seedBindingAgent(t, store, &Agent{ID: "root", Role: "senior", Path: "/"})
	if err := bindCheckout(store, "root"); !errors.Is(err, ErrCheckoutBroken) {
		t.Fatalf("expected ErrCheckoutBroken for root path /, got %v", err)
	}
}
