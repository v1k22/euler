package ultra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	sandboxHelperEnv     = "EULER_ULTRA_SANDBOX_HELPER"
	sandboxConfigMaxSize = 2 * 1024 * 1024 // 2 MiB max config payload over pipe
	sandboxErrMaxSize    = 8 * 1024

	shellMaxOutputBytes = 64 * 1024

	// Landlock UAPI constants (Linux 5.13+ ABI v1 through v4).
	landlockCreateRulesetVersion = 1 << 0

	landlockAccessFSExecute    uint64 = 1 << 0
	landlockAccessFSWriteFile  uint64 = 1 << 1
	landlockAccessFSReadFile   uint64 = 1 << 2
	landlockAccessFSReadDir    uint64 = 1 << 3
	landlockAccessFSRemoveDir  uint64 = 1 << 4
	landlockAccessFSRemoveFile uint64 = 1 << 5
	landlockAccessFSMakeChar   uint64 = 1 << 6
	landlockAccessFSMakeDir    uint64 = 1 << 7
	landlockAccessFSMakeReg    uint64 = 1 << 8
	landlockAccessFSMakeSock   uint64 = 1 << 9
	landlockAccessFSMakeFifo   uint64 = 1 << 10
	landlockAccessFSMakeBlock  uint64 = 1 << 11
	landlockAccessFSMakeSym    uint64 = 1 << 12
	landlockAccessFSRefer      uint64 = 1 << 13 // ABI v2 (Linux 5.19+)
	landlockAccessFSTruncate   uint64 = 1 << 14 // ABI v3 (Linux 6.2+)

	landlockAccessNetBindTCP    uint64 = 1 << 0 // ABI v4 (Linux 6.7+)
	landlockAccessNetConnectTCP uint64 = 1 << 1 // ABI v4 (Linux 6.7+)

	// Seccomp-BPF UAPI constants.
	bpfLD  = 0x00
	bpfW   = 0x00
	bpfABS = 0x20
	bpfJMP = 0x05
	bpfJEQ = 0x10
	bpfK   = 0x00
	bpfRET = 0x06

	seccompRetAllow = 0x7fff0000
	seccompRetErrno = 0x00050000

	seccompDataOffsetNr      = 0
	seccompDataOffsetArch    = 4
	seccompDataOffsetArg0Lo  = 16
	seccompDataOffsetArg0Hi  = 20
	seccompAuditArchX86_64   = 0xc000003e
	seccompAuditArchAArch64  = 0xc00000b7
	seccompSysIOUringSetup64 = 425
)

// Test-overridable execution parameters (production defaults are safe and bounded).
var (
	shellCommandTimeout = 60 * time.Second
	shellKillGrace      = 500 * time.Millisecond
	shellReapGrace      = 2 * time.Second
	shellSandboxProbeFn = sandboxCheckSupport
	shellRemoteCmdFn    = shellBuildSSHCommand
)

type sandboxConfig struct {
	BashPath   string   `json:"bash_path"`
	WorkDir    string   `json:"work_dir"`
	ScratchDir string   `json:"scratch_dir"`
	Command    string   `json:"command"`
	Env        []string `json:"env"`
	ReadOnly   bool     `json:"read_only"`
}

func init() {
	if os.Getenv(sandboxHelperEnv) == "1" {
		runSandboxHelperAndExit()
	}
}

// runSandboxHelperAndExit executes inside the re-exec'd child process before
// execve'ing bash. It locks the OS thread, applies Linux Landlock write
// confinement and Seccomp-BPF network/read-only syscall filtering, and then
// replaces the process image with bash. Any setup failure reports an error over
// the CLOEXEC error pipe (fd 4) and exits fail-closed without running bash.
func runSandboxHelperAndExit() {
	_ = os.Unsetenv(sandboxHelperEnv)

	cfgFile := os.NewFile(3, "sandbox-cfg")
	errFile := os.NewFile(4, "sandbox-err")
	if errFile != nil {
		unix.CloseOnExec(int(errFile.Fd()))
	}

	fail := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		if errFile != nil {
			_, _ = io.WriteString(errFile, msg)
			_ = errFile.Close()
		} else {
			_, _ = fmt.Fprintln(os.Stderr, msg)
		}
		os.Exit(126)
	}

	if cfgFile == nil {
		fail("missing sandbox configuration pipe")
	}
	rawCfg, err := io.ReadAll(io.LimitReader(cfgFile, sandboxConfigMaxSize+1))
	_ = cfgFile.Close()
	if err != nil {
		fail("read sandbox config: %v", err)
	}
	if len(rawCfg) > sandboxConfigMaxSize {
		fail("sandbox config exceeds maximum size")
	}

	var cfg sandboxConfig
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		fail("decode sandbox config: %v", err)
	}
	if cfg.BashPath == "" || cfg.WorkDir == "" || cfg.Command == "" {
		fail("incomplete sandbox config")
	}

	// Pin this goroutine to one OS thread so PR_SET_NO_NEW_PRIVS, Landlock,
	// Seccomp, and unix.Exec all apply to the exact thread that becomes bash.
	runtime.LockOSThread()

	if err := unix.Chdir(cfg.WorkDir); err != nil {
		fail("chdir workspace: %v", err)
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fail("prctl(PR_SET_NO_NEW_PRIVS): %v", err)
	}

	if err := sandboxApplyLandlock(cfg); err != nil {
		fail("landlock confinement failed: %v", err)
	}

	if err := sandboxApplySeccomp(cfg.ReadOnly); err != nil {
		fail("seccomp confinement failed: %v", err)
	}

	argv := []string{"bash", "--noprofile", "--norc", "-c", cfg.Command}
	if err := unix.Exec(cfg.BashPath, argv, cfg.Env); err != nil {
		fail("exec %s: %v", cfg.BashPath, err)
	}
	fail("exec unexpectedly returned")
}

func sandboxLandlockABI() (int, error) {
	r1, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		0,
		0,
		landlockCreateRulesetVersion,
	)
	if errno != 0 {
		return 0, errno
	}
	return int(r1), nil
}

func sandboxCheckSupport() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("sandbox requires linux (got %s)", runtime.GOOS)
	}
	if _, err := sandboxNativeAuditArch(); err != nil {
		return err
	}
	abi, err := sandboxLandlockABI()
	if err != nil || abi < 1 {
		return fmt.Errorf("linux landlock write confinement unavailable (abi=%d err=%v)", abi, err)
	}
	return nil
}

func sandboxHandledFSMask(abi int) uint64 {
	// Handle all write/mutation access rights while leaving read/execute open so
	// system binaries and shared libraries remain runnable.
	mask := landlockAccessFSWriteFile |
		landlockAccessFSRemoveDir |
		landlockAccessFSRemoveFile |
		landlockAccessFSMakeChar |
		landlockAccessFSMakeDir |
		landlockAccessFSMakeReg |
		landlockAccessFSMakeSock |
		landlockAccessFSMakeFifo |
		landlockAccessFSMakeBlock |
		landlockAccessFSMakeSym
	if abi >= 2 {
		mask |= landlockAccessFSRefer
	}
	if abi >= 3 {
		mask |= landlockAccessFSTruncate
	}
	return mask
}

func sandboxApplyLandlock(cfg sandboxConfig) error {
	abi, err := sandboxLandlockABI()
	if err != nil || abi < 1 {
		return fmt.Errorf("landlock unsupported on kernel (abi=%d err=%v)", abi, err)
	}

	handledFS := sandboxHandledFSMask(abi)
	var handledNet uint64
	if abi >= 4 {
		handledNet = landlockAccessNetBindTCP | landlockAccessNetConnectTCP
	}

	attr := unix.LandlockRulesetAttr{
		Access_fs:  handledFS,
		Access_net: handledNet,
	}
	attrSize := uintptr(8)
	if handledNet != 0 {
		attrSize = 16
	}

	r1, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)),
		attrSize,
		0,
	)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	rulesetFd := int(r1)
	defer unix.Close(rulesetFd)

	// Allow writing to /dev/null in both RW and READONLY modes so `2>/dev/null`
	// works without permitting any filesystem writes.
	fileWriteAccess := handledFS & (landlockAccessFSWriteFile | landlockAccessFSTruncate)
	if err := sandboxAddPathRule(rulesetFd, "/dev/null", fileWriteAccess); err != nil {
		return fmt.Errorf("landlock rule /dev/null: %w", err)
	}

	if !cfg.ReadOnly {
		dirWriteAccess := handledFS &^ (landlockAccessFSMakeChar | landlockAccessFSMakeBlock)
		if err := sandboxAddPathRule(rulesetFd, cfg.WorkDir, dirWriteAccess); err != nil {
			return fmt.Errorf("landlock rule workspace: %w", err)
		}
		if cfg.ScratchDir != "" {
			if err := sandboxAddPathRule(rulesetFd, cfg.ScratchDir, dirWriteAccess); err != nil {
				return fmt.Errorf("landlock rule scratch: %w", err)
			}
		}
	}

	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(rulesetFd), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

func sandboxAddPathRule(rulesetFd int, targetPath string, allowedAccess uint64) error {
	fd, err := unix.Open(targetPath, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	rule := unix.LandlockPathBeneathAttr{
		Allowed_access: allowedAccess,
		Parent_fd:      int32(fd),
	}
	_, _, errno := unix.Syscall6(
		unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFd),
		unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafe.Pointer(&rule)),
		0,
		0,
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func sandboxNativeAuditArch() (uint32, error) {
	switch runtime.GOARCH {
	case "amd64":
		return seccompAuditArchX86_64, nil
	case "arm64":
		return seccompAuditArchAArch64, nil
	default:
		return 0, fmt.Errorf("unsupported seccomp architecture %q", runtime.GOARCH)
	}
}

func sandboxDenySyscalls(readOnly bool) []uint32 {
	// Block all network connection/serving, host Unix socket connections, io_uring
	// bypass, and namespace/ptrace escape primitives for local child commands.
	deny := []uint32{
		unix.SYS_CONNECT,
		unix.SYS_BIND,
		unix.SYS_LISTEN,
		unix.SYS_ACCEPT,
		unix.SYS_ACCEPT4,
		seccompSysIOUringSetup64,
		unix.SYS_PTRACE,
		unix.SYS_PROCESS_VM_READV,
		unix.SYS_PROCESS_VM_WRITEV,
		unix.SYS_MOUNT,
		unix.SYS_UMOUNT2,
		unix.SYS_PIVOT_ROOT,
		unix.SYS_UNSHARE,
		unix.SYS_SETNS,
	}

	if !readOnly {
		return deny
	}

	// Defense-in-depth for READONLY mode (notably closes Landlock ABI v1's
	// missing truncate(2) interception and blocks all metadata/fs mutation syscalls).
	deny = append(deny,
		unix.SYS_TRUNCATE,
		unix.SYS_FTRUNCATE,
		unix.SYS_UNLINKAT,
		unix.SYS_MKDIRAT,
		unix.SYS_RENAMEAT,
		unix.SYS_RENAMEAT2,
		unix.SYS_LINKAT,
		unix.SYS_SYMLINKAT,
		unix.SYS_MKNODAT,
		unix.SYS_FCHMOD,
		unix.SYS_FCHMODAT,
		unix.SYS_FCHOWN,
		unix.SYS_FCHOWNAT,
		unix.SYS_UTIMENSAT,
		unix.SYS_SETXATTR,
		unix.SYS_LSETXATTR,
		unix.SYS_FSETXATTR,
		unix.SYS_REMOVEXATTR,
		unix.SYS_LREMOVEXATTR,
		unix.SYS_FREMOVEXATTR,
	)

	if runtime.GOARCH == "amd64" {
		deny = append(deny, sandboxLegacyAMD64MutatingSyscalls()...)
	}
	return deny
}

func sandboxLegacyAMD64MutatingSyscalls() []uint32 {
	// Numeric x86_64 syscall numbers avoid arch-specific compile mismatches while
	// still blocking legacy non-*at filesystem mutation syscalls on amd64.
	return []uint32{
		82,  // rename
		83,  // mkdir
		84,  // rmdir
		85,  // creat
		86,  // link
		87,  // unlink
		88,  // symlink
		90,  // chmod
		92,  // chown
		94,  // lchown
		132, // utime
		133, // mknod
		235, // utimes
		261, // futimesat
	}
}

func sandboxBuildSeccompBPF(readOnly bool) ([]unix.SockFilter, error) {
	arch, err := sandboxNativeAuditArch()
	if err != nil {
		return nil, err
	}
	deny := sandboxDenySyscalls(readOnly)
	if len(deny) > 250 {
		return nil, errors.New("seccomp filter exceeds BPF jump range")
	}

	retAllow := uint32(seccompRetAllow)
	retEperm := uint32(seccompRetErrno | uint32(unix.EPERM))
	retEacces := uint32(seccompRetErrno | uint32(unix.EACCES))

	insns := make([]unix.SockFilter, 0, 13+len(deny))
	// [0] Verify native architecture to block 32-bit/compat syscall table bypass.
	insns = append(insns,
		unix.SockFilter{Code: bpfLD | bpfW | bpfABS, K: seccompDataOffsetArch},
		unix.SockFilter{Code: bpfJMP | bpfJEQ | bpfK, Jt: 1, Jf: 0, K: arch},
		unix.SockFilter{Code: bpfRET | bpfK, K: retEperm},
		// [3] Load syscall number.
		unix.SockFilter{Code: bpfLD | bpfW | bpfABS, K: seccompDataOffsetNr},
		// [4] Special-case SYS_SOCKET: allow AF_UNIX only; deny AF_INET/AF_INET6/AF_PACKET/etc.
		unix.SockFilter{Code: bpfJMP | bpfJEQ | bpfK, Jt: 0, Jf: 6, K: uint32(unix.SYS_SOCKET)},
		unix.SockFilter{Code: bpfLD | bpfW | bpfABS, K: seccompDataOffsetArg0Hi},
		unix.SockFilter{Code: bpfJMP | bpfJEQ | bpfK, Jt: 0, Jf: 3, K: 0},
		unix.SockFilter{Code: bpfLD | bpfW | bpfABS, K: seccompDataOffsetArg0Lo},
		unix.SockFilter{Code: bpfJMP | bpfJEQ | bpfK, Jt: 0, Jf: 1, K: uint32(unix.AF_UNIX)},
		unix.SockFilter{Code: bpfRET | bpfK, K: retAllow},
		unix.SockFilter{Code: bpfRET | bpfK, K: retEacces},
	)

	n := len(deny)
	for i, sc := range deny {
		insns = append(insns, unix.SockFilter{
			Code: bpfJMP | bpfJEQ | bpfK,
			Jt:   uint8(n - i),
			Jf:   0,
			K:    sc,
		})
	}
	insns = append(insns,
		unix.SockFilter{Code: bpfRET | bpfK, K: retAllow},
		unix.SockFilter{Code: bpfRET | bpfK, K: retEacces},
	)
	return insns, nil
}

func sandboxApplySeccomp(readOnly bool) error {
	insns, err := sandboxBuildSeccompBPF(readOnly)
	if err != nil {
		return err
	}
	prog := unix.SockFprog{
		Len:    uint16(len(insns)),
		Filter: &insns[0],
	}
	if err := unix.Prctl(
		unix.PR_SET_SECCOMP,
		unix.SECCOMP_MODE_FILTER,
		uintptr(unsafe.Pointer(&prog)),
		0,
		0,
	); err != nil {
		return fmt.Errorf("prctl(PR_SET_SECCOMP): %w", err)
	}
	return nil
}

// shellLimitedBuffer captures combined stdout/stderr up to a strict byte limit.
type shellLimitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *shellLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	orig := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return orig, nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return orig, nil
	}
	b.buf.Write(p)
	return orig, nil
}

func (b *shellLimitedBuffer) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}

// shellBuildLocalEnv constructs a clean allowlisted environment for local
// sandboxed child processes. It NEVER inherits os.Environ(), ensuring zero user
// API keys, tokens, SSH sockets, or host credentials reach child commands, and
// locks down git config/alias/parent-repo traversal.
func shellBuildLocalEnv(workDir, scratchDir string, readOnly bool) []string {
	homeDir := scratchDir
	tmpDir := scratchDir
	if readOnly && homeDir == "" {
		homeDir = "/nonexistent"
		tmpDir = "/nonexistent"
	}

	parentDir := filepath.Dir(workDir)
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"TEMP=" + tmpDir,
		"TMP=" + tmpDir,
		"PWD=" + workDir,
		"SHELL=/bin/bash",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
		"PAGER=cat",
		"GIT_PAGER=cat",
		"GIT_CEILING_DIRECTORIES=" + parentDir,
		"GIT_DISCOVERY_ACROSS_FILESYSTEM=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=/bin/false",
		"SSH_ASKPASS=/bin/false",
		"GIT_SSH=/bin/false",
		"GIT_SSH_COMMAND=/bin/false",
		"XDG_CONFIG_HOME=" + filepath.Join(homeDir, "xdg-config"),
		"XDG_CACHE_HOME=" + filepath.Join(homeDir, "xdg-cache"),
		"XDG_DATA_HOME=" + filepath.Join(homeDir, "xdg-data"),
		"XDG_STATE_HOME=" + filepath.Join(homeDir, "xdg-state"),
		"GOCACHE=" + filepath.Join(homeDir, "gocache"),
		"GOPATH=" + filepath.Join(homeDir, "gopath"),
	}
	return env
}

// shellBuildRemoteEnv builds a minimal environment for the remote CLI client
// (ssh) without passing LLM API keys, cloud tokens, or unrelated user env vars.
func shellBuildRemoteEnv() []string {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TERM=dumb",
	}
	if home := os.Getenv("HOME"); home != "" {
		env = append(env, "HOME="+home)
	}
	if user := os.Getenv("USER"); user != "" {
		env = append(env, "USER="+user)
	}
	return env
}

func shellPOSIXQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellBuildSSHCommand(host, remotePath, command string) (*exec.Cmd, error) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("ultra shell: remote CLI exec requires ssh: %w", err)
	}
	remoteScript := command
	if remotePath != "" {
		remoteScript = fmt.Sprintf("cd -- %s && %s", shellPOSIXQuote(remotePath), command)
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "RequestTTY=no",
		"--",
		host,
		remoteScript,
	}
	cmd := exec.Command(sshPath, args...)
	cmd.Env = shellBuildRemoteEnv()
	return cmd, nil
}

func shellFormatOutput(exitCode int, output string, truncated, timedOut bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", exitCode)
	if timedOut {
		b.WriteString("status: timed out\n")
	}
	if truncated {
		fmt.Fprintf(&b, "note: output truncated to %d bytes\n", shellMaxOutputBytes)
	}
	if strings.TrimSpace(output) == "" {
		b.WriteString("(no output)")
	} else {
		b.WriteString(output)
	}
	return b.String()
}

// recoverShellJobs reconciles persisted shell leases on startup without
// retrying jobs where an orphan process might exist.
func (e *Engine) recoverShellJobs() error {
	if e == nil || e.store == nil {
		return errors.New("ultra shell: engine store is nil")
	}
	return recoverPersistedJobs(e.store)
}

// shell validates the agent, active task, workspace/host bindings, and leases,
// then executes command under Linux Landlock + Seccomp confinement (local) or
// allowlisted exclusive-lease remote CLI exec (remote).
func (e *Engine) shell(ctx context.Context, a Agent, command string) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("ultra shell: engine store is nil")
	}
	return shellExecute(ctx, e.store, e.policy, a, command)
}

type shellValidatedTarget struct {
	agentID  string
	taskID   string
	readOnly bool
	host     string
	workDir  string
}

func shellValidateContext(store *Store, policy Policy, a Agent, command string) (shellValidatedTarget, error) {
	if strings.TrimSpace(command) == "" {
		return shellValidatedTarget{}, errors.New("ultra shell: command is required")
	}
	if strings.ContainsRune(command, 0) {
		return shellValidatedTarget{}, errors.New("ultra shell: command contains NUL byte")
	}
	agentID := strings.TrimSpace(a.ID)
	if agentID == "" {
		return shellValidatedTarget{}, errors.New("ultra shell: agent ID is required")
	}

	var (
		ag   Agent
		task Task
	)
	if err := store.View(func(st *State) error {
		if st.Agents == nil || st.Agents[agentID] == nil {
			return fmt.Errorf("ultra shell: agent %q not found", agentID)
		}
		ag = *st.Agents[agentID]
		if ag.Role != "senior" && ag.Role != "junior" {
			return fmt.Errorf("ultra shell: role %q is not permitted to execute bash", ag.Role)
		}
		switch ag.Status {
		case "paused", "cancelled", "failed", "completed", "recovery", "waiting_user":
			return fmt.Errorf("ultra shell: agent %q cannot run commands in status %q", agentID, ag.Status)
		}
		if strings.TrimSpace(ag.TaskID) == "" {
			return fmt.Errorf("ultra shell: agent %q has no active task", agentID)
		}
		if st.Tasks == nil || st.Tasks[ag.TaskID] == nil {
			return fmt.Errorf("ultra shell: task %q not found for agent %q", ag.TaskID, agentID)
		}
		task = *st.Tasks[ag.TaskID]
		switch task.Status {
		case "completed", "failed", "cancelled", "paused", "recovery":
			return fmt.Errorf("ultra shell: task %q is not active (status=%q)", task.ID, task.Status)
		}
		return nil
	}); err != nil {
		return shellValidatedTarget{}, err
	}

	host := strings.TrimSpace(ag.Host)
	rawPath := strings.TrimSpace(ag.Path)

	if host != "" {
		if err := leaseValidateHost(host, policy.Hosts); err != nil {
			return shellValidatedTarget{}, err
		}
		if task.ReadOnly {
			return shellValidatedTarget{}, fmt.Errorf("ultra shell: remote host %q does not support safe READONLY confinement; refusing remote execution", host)
		}
		if strings.ContainsAny(rawPath, "\x00\r\n") {
			return shellValidatedTarget{}, errors.New("ultra shell: remote path contains unsafe control characters")
		}
		return shellValidatedTarget{
			agentID:  agentID,
			taskID:   task.ID,
			readOnly: false,
			host:     host,
			workDir:  rawPath,
		}, nil
	}

	// Local execution: strictly bind to an existing canonical directory checkout.
	canonPath, err := leaseCanonicalPath(rawPath)
	if err != nil {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: invalid workspace path: %w", err)
	}
	if canonPath == "/" {
		return shellValidatedTarget{}, errors.New("ultra shell: refusing to bind filesystem root / as workspace")
	}
	fi, err := os.Stat(canonPath)
	if err != nil {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: workspace path unavailable: %w", err)
	}
	if !fi.IsDir() {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: workspace path %q is not a directory", canonPath)
	}

	// Fail closed before acquiring leases if kernel sandbox isolation is unavailable.
	if err := shellSandboxProbeFn(); err != nil {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: safe local isolation unavailable: %w", err)
	}

	return shellValidatedTarget{
		agentID:  agentID,
		taskID:   task.ID,
		readOnly: task.ReadOnly,
		workDir:  canonPath,
	}, nil
}

func shellExecute(ctx context.Context, store *Store, policy Policy, a Agent, command string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	target, err := shellValidateContext(store, policy, a, command)
	if err != nil {
		return "", err
	}

	jobID := "job-" + newID()
	spec := leaseSpec{
		Owner: target.agentID,
		Job:   jobID,
	}
	if target.host != "" {
		spec.Hosts = []string{target.host}
	} else {
		spec.Paths = []string{target.workDir}
	}

	lease, err := leaseAcquire(ctx, store, spec)
	if err != nil {
		return "", err
	}

	// Ensure lease is always released on pre-launch errors. Once launched,
	// release happens ONLY after the child process group is confirmed dead.
	launched := false
	defer func() {
		if !launched {
			_ = lease.release()
		}
	}()

	if target.host != "" {
		launched = true
		return shellRunRemote(ctx, lease, target, command)
	}

	launched = true
	return shellRunLocal(ctx, lease, target, command)
}

func shellRunLocal(ctx context.Context, lease *leaseHandle, target shellValidatedTarget, command string) (string, error) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: bash not found: %w", err)
	}
	exePath, err := os.Executable()
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: resolve helper executable: %w", err)
	}

	// Create a private per-command scratch directory (0700 in RW, 0500 read-only in READONLY).
	scratchDir, err := os.MkdirTemp("", "euler-ultra-tmp-*")
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: create scratch dir: %w", err)
	}
	if target.readOnly {
		if err := os.Chmod(scratchDir, 0o500); err != nil {
			_ = os.RemoveAll(scratchDir)
			_ = lease.release()
			return "", fmt.Errorf("ultra shell: lock readonly scratch dir: %w", err)
		}
	} else {
		if err := os.Chmod(scratchDir, 0o700); err != nil {
			_ = os.RemoveAll(scratchDir)
			_ = lease.release()
			return "", fmt.Errorf("ultra shell: chmod scratch dir: %w", err)
		}
	}
	defer func() {
		_ = os.Chmod(scratchDir, 0o700)
		_ = os.RemoveAll(scratchDir)
	}()

	cfg := sandboxConfig{
		BashPath:   bashPath,
		WorkDir:    target.workDir,
		ScratchDir: scratchDir,
		Command:    command,
		Env:        shellBuildLocalEnv(target.workDir, scratchDir, target.readOnly),
		ReadOnly:   target.readOnly,
	}
	if target.readOnly {
		// In READONLY mode Landlock adds zero writable directory rules.
		cfg.ScratchDir = ""
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: marshal sandbox config: %w", err)
	}

	cfgRead, cfgWrite, err := os.Pipe()
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: create config pipe: %w", err)
	}
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		_ = cfgRead.Close()
		_ = cfgWrite.Close()
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: create error pipe: %w", err)
	}

	cmd := exec.Command(exePath)
	cmd.Dir = target.workDir
	// Pass ONLY the re-exec marker to the Go trampoline; bash gets cfg.Env via unix.Exec.
	cmd.Env = []string{sandboxHelperEnv + "=1"}
	cmd.ExtraFiles = []*os.File{cfgRead, errWrite}
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	outBuf := &shellLimitedBuffer{limit: shellMaxOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := lease.markLaunching(); err != nil {
		_ = cfgRead.Close()
		_ = cfgWrite.Close()
		_ = errRead.Close()
		_ = errWrite.Close()
		_ = lease.release()
		return "", err
	}

	if err := cmd.Start(); err != nil {
		_ = cfgRead.Close()
		_ = cfgWrite.Close()
		_ = errRead.Close()
		_ = errWrite.Close()
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: start sandboxed child: %w", err)
	}

	// Close child ends in parent so pipes reach EOF cleanly.
	_ = cfgRead.Close()
	_ = errWrite.Close()

	// Feed config payload asynchronously so large commands never deadlock on pipe capacity.
	go func() {
		_, _ = cfgWrite.Write(cfgBytes)
		_ = cfgWrite.Close()
	}()

	// Drain sandbox error pipe in parallel so it never blocks child exit.
	sandboxErrCh := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(io.LimitReader(errRead, sandboxErrMaxSize))
		_ = errRead.Close()
		sandboxErrCh <- strings.TrimSpace(string(data))
	}()

	return shellWaitAndRelinquish(ctx, cmd, lease, outBuf, sandboxErrCh)
}

func shellRunRemote(ctx context.Context, lease *leaseHandle, target shellValidatedTarget, command string) (string, error) {
	cmd, err := shellRemoteCmdFn(target.host, target.workDir, command)
	if err != nil {
		_ = lease.release()
		return "", err
	}
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	outBuf := &shellLimitedBuffer{limit: shellMaxOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := lease.markLaunching(); err != nil {
		_ = lease.release()
		return "", err
	}

	if err := cmd.Start(); err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: start remote CLI exec for host %q: %w", target.host, err)
	}

	return shellWaitAndRelinquish(ctx, cmd, lease, outBuf, nil)
}

func shellWaitAndRelinquish(
	ctx context.Context,
	cmd *exec.Cmd,
	lease *leaseHandle,
	outBuf *shellLimitedBuffer,
	sandboxErrCh <-chan string,
) (string, error) {
	pid := cmd.Process.Pid
	if err := lease.markRunning(pid); err != nil {
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		_ = cmd.Wait()
		_ = lease.markRecovery(fmt.Sprintf("failed to persist running pid %d: %v", pid, err))
		return "", err
	}

	runCtx, cancel := context.WithTimeout(ctx, shellCommandTimeout)
	defer cancel()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var (
		waitErr  error
		timedOut bool
		canceled bool
	)

	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			timedOut = true
		} else {
			canceled = true
		}
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		select {
		case waitErr = <-waitCh:
		case <-time.After(shellReapGrace):
			waitErr = runCtx.Err()
		}
	}

	// Sweep any lingering backgrounded grandchildren in the child process group
	// before relinquishing the lease so no stray process can mutate the workspace.
	pgDead := leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)

	var sandboxErr string
	if sandboxErrCh != nil {
		select {
		case sandboxErr = <-sandboxErrCh:
		case <-time.After(500 * time.Millisecond):
		}
	}

	if !pgDead {
		reason := fmt.Sprintf("child process group %d did not terminate cleanly; lease retained in recovery", pid)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	if err := lease.release(); err != nil {
		return "", fmt.Errorf("ultra shell: release lease: %w", err)
	}

	if sandboxErr != "" {
		return "", fmt.Errorf("ultra shell: sandbox failed: %s", sandboxErr)
	}

	output, truncated := outBuf.snapshot()

	if timedOut {
		formatted := shellFormatOutput(124, output, truncated, true)
		return formatted, fmt.Errorf("ultra shell: command timed out after %s: %w", shellCommandTimeout, context.DeadlineExceeded)
	}
	if canceled {
		formatted := shellFormatOutput(130, output, truncated, false)
		return formatted, fmt.Errorf("ultra shell: command cancelled: %w", ctx.Err())
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			if output == "" {
				output = waitErr.Error()
			}
		}
	}

	formatted := shellFormatOutput(exitCode, output, truncated, false)
	if exitCode != 0 {
		return formatted, fmt.Errorf("ultra shell: command exited with status %d", exitCode)
	}
	return formatted, nil
}
