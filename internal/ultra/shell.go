package ultra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"euler/internal/skills"
	"golang.org/x/sys/unix"
)

const (
	sandboxHelperEnv     = "EULER_ULTRA_SANDBOX_HELPER"
	sandboxConfigMaxSize = 2 * 1024 * 1024 // 2 MiB max config payload over pipe
	sandboxErrMaxSize    = 8 * 1024

	shellMaxOutputBytes     = 64 * 1024
	shellRemoteMaxJSONBytes = 4 * 1024 * 1024 // 4 MiB bounded JSON parse cap for remote CLI stdout
	shellRemoteMaxErrBytes  = 64 * 1024       // 64 KiB bounded diagnostic stderr for remote CLI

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

	// Landlock access rights valid on non-directory inodes (files/devices).
	// Passing directory-only rights on a non-directory fails with EINVAL on ABI v1+.
	landlockFileAccessMask uint64 = landlockAccessFSExecute |
		landlockAccessFSWriteFile |
		landlockAccessFSReadFile |
		landlockAccessFSTruncate

	landlockReadOnlyDirMask uint64 = landlockAccessFSReadFile |
		landlockAccessFSReadDir

	landlockReadExecDirMask uint64 = landlockAccessFSReadFile |
		landlockAccessFSReadDir |
		landlockAccessFSExecute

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
	shellCommandTimeout   = 60 * time.Second
	shellRemoteWaitGrace  = 5 * time.Second
	shellKillGrace        = 500 * time.Millisecond
	shellReapGrace        = 2 * time.Second
	shellSandboxProbeFn   = sandboxCheckSupport
	shellDiscoverSkillsFn = func(workDir string) []skills.Skill {
		return skills.DiscoverAll(workDir, os.Getenv("EULER_SKILLS_DIR"), false)
	}
	shellRemoteBinary = "remote"
	shellRemoteCmdFn  = shellBuildRemoteCommand
)

type sandboxConfig struct {
	BashPath       string   `json:"bash_path"`
	WorkDir        string   `json:"work_dir"`
	ScratchDir     string   `json:"scratch_dir"`
	ReadOnlyPaths  []string `json:"read_only_paths,omitempty"`
	ToolchainPaths []string `json:"toolchain_paths,omitempty"`
	Command        string   `json:"command"`
	Env            []string `json:"env"`
	ReadOnly       bool     `json:"read_only"`
}

func init() {
	if os.Getenv(sandboxHelperEnv) == "1" {
		runSandboxHelperAndExit()
	}
}

// runSandboxHelperAndExit executes inside the re-exec'd child process before
// execve'ing bash. It locks the OS thread, opens the canonical workspace
// directory without following a final symlink, applies Linux Landlock read/write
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

	// Open the canonical workspace directory once with O_NOFOLLOW and reuse that
	// exact fd for both fchdir and the Landlock workspace rule.
	workFd, err := unix.Open(cfg.WorkDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		fail("open workspace: %v", err)
	}
	if err := unix.Fchdir(workFd); err != nil {
		_ = unix.Close(workFd)
		fail("fchdir workspace: %v", err)
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		_ = unix.Close(workFd)
		fail("prctl(PR_SET_NO_NEW_PRIVS): %v", err)
	}

	if err := sandboxApplyLandlock(cfg, workFd); err != nil {
		_ = unix.Close(workFd)
		fail("landlock confinement failed: %v", err)
	}
	_ = unix.Close(workFd)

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
		return fmt.Errorf("linux landlock confinement unavailable (abi=%d err=%v)", abi, err)
	}
	return nil
}

func sandboxHandledFSMask(abi int) uint64 {
	// Handle read, execute, and all write/mutation rights so local children can
	// access only explicitly allowlisted workspace, runtime/toolchain, and skill paths.
	// On ABI v1 this stays strictly within bits 0..12 so ordinary reads and writes work.
	mask := landlockAccessFSExecute |
		landlockAccessFSWriteFile |
		landlockAccessFSReadFile |
		landlockAccessFSReadDir |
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

func sandboxApplyLandlock(cfg sandboxConfig, workFd int) error {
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

	readOnlyAccess := handledFS & landlockReadOnlyDirMask
	readExecAccess := handledFS & landlockReadExecDirMask
	rwDirAccess := handledFS &^ (landlockAccessFSMakeChar | landlockAccessFSMakeBlock)

	// 1. Safe device nodes (required /dev/null supports both </dev/null and >/dev/null).
	nullAccess := handledFS & (landlockAccessFSReadFile | landlockAccessFSWriteFile | landlockAccessFSTruncate)
	if err := sandboxAddPathRule(rulesetFd, "/dev/null", nullAccess, true); err != nil {
		return fmt.Errorf("landlock rule /dev/null: %w", err)
	}
	for _, dev := range []struct {
		path   string
		access uint64
	}{
		{"/dev/zero", handledFS & landlockAccessFSReadFile},
		{"/dev/urandom", handledFS & landlockAccessFSReadFile},
		{"/dev/random", handledFS & landlockAccessFSReadFile},
		{"/dev/full", handledFS & (landlockAccessFSReadFile | landlockAccessFSWriteFile | landlockAccessFSTruncate)},
		{"/dev/tty", handledFS & (landlockAccessFSReadFile | landlockAccessFSWriteFile)},
	} {
		if err := sandboxAddPathRule(rulesetFd, dev.path, dev.access, false); err != nil {
			return fmt.Errorf("landlock rule %s: %w", dev.path, err)
		}
	}

	// 2. Runtime and toolchain hierarchies (read + execute only).
	for _, sysDir := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/libx32"} {
		if err := sandboxAddPathRule(rulesetFd, sysDir, readExecAccess, false); err != nil {
			return fmt.Errorf("landlock rule %s: %w", sysDir, err)
		}
	}
	if err := sandboxAddPathRule(rulesetFd, cfg.BashPath, readExecAccess, true); err != nil {
		return fmt.Errorf("landlock rule bash %s: %w", cfg.BashPath, err)
	}
	for _, tcPath := range cfg.ToolchainPaths {
		if err := sandboxAddPathRule(rulesetFd, tcPath, readExecAccess, false); err != nil {
			return fmt.Errorf("landlock rule toolchain %s: %w", tcPath, err)
		}
	}

	// 3. Minimal non-sensitive /etc config needed by glibc, dynamic linker, TLS, and git/go.
	// Deliberately excludes /etc/environment, /etc/profile*, /etc/shadow, /etc/ssh, etc.
	for _, etcPath := range []string{
		"/etc/ld.so.cache",
		"/etc/ld.so.conf",
		"/etc/ld.so.conf.d",
		"/etc/ld.so.preload",
		"/etc/localtime",
		"/etc/timezone",
		"/etc/nsswitch.conf",
		"/etc/passwd",
		"/etc/group",
		"/etc/hosts",
		"/etc/protocols",
		"/etc/services",
		"/etc/resolv.conf",
		"/etc/gai.conf",
		"/etc/ssl",
		"/etc/ca-certificates",
		"/etc/ca-certificates.conf",
		"/etc/pki",
		"/etc/alternatives",
		"/etc/terminfo",
		"/etc/mime.types",
		"/etc/magic",
		"/etc/magic.mime",
	} {
		if err := sandboxAddPathRule(rulesetFd, etcPath, readOnlyAccess, false); err != nil {
			return fmt.Errorf("landlock rule %s: %w", etcPath, err)
		}
	}

	// 4. Safe non-secret kernel/CPU metadata needed by Go/Python/coreutils runtimes.
	// Deliberately excludes /proc root and /proc/<pid>/environ.
	for _, metaPath := range []string{
		"/proc/cpuinfo",
		"/proc/meminfo",
		"/proc/stat",
		"/proc/version",
		"/proc/filesystems",
		"/proc/sys/kernel/osrelease",
		"/proc/sys/kernel/ngroups_max",
		"/proc/sys/vm/overcommit_memory",
		"/sys/devices/system/cpu",
		"/sys/kernel/mm/transparent_hugepage",
		"/sys/fs/cgroup",
	} {
		if err := sandboxAddPathRule(rulesetFd, metaPath, readOnlyAccess, false); err != nil {
			return fmt.Errorf("landlock rule %s: %w", metaPath, err)
		}
	}

	// 5. Explicit read-only skill files and skill directories.
	for _, skillPath := range cfg.ReadOnlyPaths {
		if err := sandboxAddPathRule(rulesetFd, skillPath, readOnlyAccess, false); err != nil {
			return fmt.Errorf("landlock rule skill %s: %w", skillPath, err)
		}
	}

	// 6. Bound workspace directory (exact fd used for fchdir).
	workAccess := rwDirAccess
	if cfg.ReadOnly {
		workAccess = readExecAccess
	}
	if err := sandboxAddFdRule(rulesetFd, workFd, workAccess, true); err != nil {
		return fmt.Errorf("landlock rule workspace: %w", err)
	}

	// 7. Private per-command scratch directory.
	if cfg.ScratchDir != "" {
		scratchAccess := rwDirAccess
		if cfg.ReadOnly {
			scratchAccess = readOnlyAccess
		}
		if err := sandboxAddPathRule(rulesetFd, cfg.ScratchDir, scratchAccess, true); err != nil {
			return fmt.Errorf("landlock rule scratch: %w", err)
		}
	}

	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(rulesetFd), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

func sandboxAddPathRule(rulesetFd int, targetPath string, allowedAccess uint64, required bool) error {
	if targetPath == "" || allowedAccess == 0 {
		return nil
	}
	fd, err := unix.Open(targetPath, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if !required && (errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)) {
			return nil
		}
		return err
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	isDir := (st.Mode & unix.S_IFMT) == unix.S_IFDIR
	return sandboxAddFdRule(rulesetFd, fd, allowedAccess, isDir)
}

func sandboxAddFdRule(rulesetFd, fd int, allowedAccess uint64, isDir bool) error {
	if !isDir {
		allowedAccess &= landlockFileAccessMask
	}
	if allowedAccess == 0 {
		return nil
	}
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
	// Block local child network connections/listening, host Unix socket connections,
	// io_uring bypass, and namespace/ptrace escape primitives.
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

	// Defense-in-depth for READONLY mode (closes Landlock ABI v1's missing
	// truncate(2) interception and blocks metadata/fs mutation syscalls).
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

// shellLimitedBuffer captures output up to a strict byte limit.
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

func (b *shellLimitedBuffer) snapshotBytes() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out, b.truncated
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
		"PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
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
		"GOTOOLCHAIN=local",
		"XDG_CONFIG_HOME=" + filepath.Join(homeDir, "xdg-config"),
		"XDG_CACHE_HOME=" + filepath.Join(homeDir, "xdg-cache"),
		"XDG_DATA_HOME=" + filepath.Join(homeDir, "xdg-data"),
		"XDG_STATE_HOME=" + filepath.Join(homeDir, "xdg-state"),
		"GOCACHE=" + filepath.Join(homeDir, "gocache"),
		"GOPATH=" + filepath.Join(homeDir, "gopath"),
	}
	return env
}

// shellBuildRemoteEnv builds a minimal environment for the local `remote` CLI
// client without passing LLM API keys, cloud tokens, or unrelated user env vars.
func shellBuildRemoteEnv() []string {
	env := []string{
		"PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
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

// shellWrapRemoteWorkdir ensures that changing into remotePath succeeds before
// any line of an arbitrary multiline command can execute.
func shellWrapRemoteWorkdir(remotePath, command string) string {
	return fmt.Sprintf("cd -- %s || exit $?\n%s", shellPOSIXQuote(remotePath), command)
}

func shellEffectiveTimeout(ctx context.Context) time.Duration {
	timeout := shellCommandTimeout
	if timeout <= 0 {
		timeout = time.Second
	}
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline)
			if rem < timeout {
				timeout = rem
			}
		}
	}
	if timeout < time.Second {
		return time.Second
	}
	return timeout
}

// shellBuildRemoteCommand builds the installed `remote exec <host> <command> <timeout>`
// inventory CLI invocation for a single allowlisted machine.
// NOTE: Remote execution provides exclusive host leasing only; it provides NO
// remote filesystem sandbox, READONLY enforcement, or remote network isolation.
func shellBuildRemoteCommand(host, remotePath, command string, timeout time.Duration) (*exec.Cmd, error) {
	if err := leaseValidateHostSyntax(host); err != nil {
		return nil, err
	}
	if strings.TrimSpace(remotePath) == "" || !filepath.IsAbs(remotePath) || strings.ContainsAny(remotePath, "\x00\r\n") {
		return nil, fmt.Errorf("ultra shell: invalid remote workdir %q", remotePath)
	}
	remoteBin, err := exec.LookPath(shellRemoteBinary)
	if err != nil {
		return nil, fmt.Errorf("ultra shell: remote CLI %q not found: %w", shellRemoteBinary, err)
	}

	timeoutSecs := int(math.Ceil(timeout.Seconds()))
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}

	remoteScript := shellWrapRemoteWorkdir(filepath.Clean(remotePath), command)
	args := []string{
		"exec",
		host,
		remoteScript,
		strconv.Itoa(timeoutSecs),
	}
	cmd := exec.Command(remoteBin, args...)
	cmd.Env = shellBuildRemoteEnv()
	return cmd, nil
}

type remoteExecResult struct {
	System   string `json:"system"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// shellParseRemoteOutput strictly parses the `remote exec` CLI stdout format:
//
//	SUMMARY: {"host":"ok"}
//	[{"system":"host","status":"ok"|"timeout"|"failed"|"error","exit_code":0,"stdout":"...","stderr":"..."}]
//
// It verifies that exactly expectedHost appears in both the SUMMARY line and the
// JSON result array, and that both statuses are valid and agree.
func shellParseRemoteOutput(expectedHost string, rawStdout []byte) (remoteExecResult, error) {
	text := strings.TrimSpace(string(rawStdout))
	if text == "" {
		return remoteExecResult{}, errors.New("empty remote CLI output")
	}
	firstLine := text
	rest := ""
	if nl := strings.IndexByte(text, '\n'); nl >= 0 {
		firstLine = text[:nl]
		rest = strings.TrimSpace(text[nl+1:])
	}
	firstLine = strings.TrimSpace(firstLine)
	if !strings.HasPrefix(firstLine, "SUMMARY:") {
		return remoteExecResult{}, fmt.Errorf("unexpected remote CLI header %q (want SUMMARY: ...)", firstLine)
	}
	if rest == "" {
		return remoteExecResult{}, errors.New("missing JSON result array after SUMMARY line")
	}
	summaryRaw := strings.TrimSpace(strings.TrimPrefix(firstLine, "SUMMARY:"))

	var summary map[string]string
	if err := shellDecodeSingleJSON([]byte(summaryRaw), &summary); err != nil {
		return remoteExecResult{}, fmt.Errorf("invalid remote SUMMARY JSON: %w", err)
	}
	if len(summary) != 1 {
		return remoteExecResult{}, fmt.Errorf("remote SUMMARY reported %d hosts, expected exactly 1 (%q)", len(summary), expectedHost)
	}
	summaryStatusRaw, ok := summary[expectedHost]
	if !ok {
		return remoteExecResult{}, fmt.Errorf("remote SUMMARY host mismatch (expected %q)", expectedHost)
	}
	summaryStatus := strings.ToLower(strings.TrimSpace(summaryStatusRaw))

	var results []remoteExecResult
	if err := shellDecodeSingleJSON([]byte(rest), &results); err != nil {
		return remoteExecResult{}, fmt.Errorf("invalid remote result JSON array: %w", err)
	}
	if len(results) != 1 {
		return remoteExecResult{}, fmt.Errorf("remote CLI returned %d host results, expected exactly 1 (%q)", len(results), expectedHost)
	}

	res := results[0]
	if res.System != expectedHost {
		return remoteExecResult{}, fmt.Errorf("remote result host %q does not match leased host %q", res.System, expectedHost)
	}
	res.Status = strings.ToLower(strings.TrimSpace(res.Status))
	switch res.Status {
	case "ok", "timeout", "failed", "error":
	default:
		return remoteExecResult{}, fmt.Errorf("unsupported remote status %q for host %q", res.Status, expectedHost)
	}
	if summaryStatus != res.Status {
		return remoteExecResult{}, fmt.Errorf("remote SUMMARY status %q disagrees with result status %q for host %q", summaryStatus, res.Status, expectedHost)
	}
	return res, nil
}

func shellDecodeSingleJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data after JSON payload")
	}
	return nil
}

func shellCombineRemoteStreams(stdout, stderr string) (string, bool) {
	buf := &shellLimitedBuffer{limit: shellMaxOutputBytes}
	if stdout != "" {
		_, _ = io.WriteString(buf, stdout)
	}
	if stderr != "" {
		if stdout != "" && !strings.HasSuffix(stdout, "\n") {
			_, _ = io.WriteString(buf, "\n")
		}
		_, _ = io.WriteString(buf, stderr)
	}
	return buf.snapshot()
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

// shell validates the agent, active task, project/workspace/host bindings, and
// resource leases, revalidates bindings after lease acquisition, and executes:
//   - Local commands under Linux Landlock (read+write) and Seccomp-BPF confinement.
//   - Remote commands via the installed `remote exec` inventory CLI under exclusive
//     host leasing (with NO claimed remote filesystem sandbox or network isolation).
func (e *Engine) shell(ctx context.Context, a Agent, command string) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("ultra shell: engine store is nil")
	}
	return shellExecute(ctx, e.store, e.policy, a, command)
}

type shellValidatedTarget struct {
	agentID     string
	taskID      string
	readOnly    bool
	host        string
	projectRoot string
	workDir     string
}

func shellResolveProjectRoot(policy Policy, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	var rawRoot string
	if mapped, ok := policy.Projects[projectID]; ok && strings.TrimSpace(mapped) != "" {
		rawRoot = strings.TrimSpace(mapped)
	} else if filepath.IsAbs(projectID) {
		rawRoot = projectID
	} else {
		return "", fmt.Errorf("ultra shell: unknown project %q", projectID)
	}

	canonRoot, err := leaseCanonicalPath(rawRoot)
	if err != nil {
		return "", fmt.Errorf("ultra shell: invalid project root %q: %w", projectID, err)
	}
	if canonRoot == "/" {
		return "", errors.New("ultra shell: refusing filesystem root / as project root")
	}
	fi, err := os.Stat(canonRoot)
	if err != nil {
		return "", fmt.Errorf("ultra shell: project root unavailable: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("ultra shell: project root %q is not a directory", canonRoot)
	}
	return canonRoot, nil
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
		ag           Agent
		task         Task
		stateProject string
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
		stateProject = strings.TrimSpace(st.Project)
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
			return shellValidatedTarget{}, fmt.Errorf("ultra shell: remote host %q does not provide safe READONLY confinement; refusing remote execution", host)
		}
		if rawPath == "" {
			return shellValidatedTarget{}, errors.New("ultra shell: remote workspace path is required")
		}
		if strings.ContainsAny(rawPath, "\x00\r\n") {
			return shellValidatedTarget{}, errors.New("ultra shell: remote path contains unsafe control characters")
		}
		if !filepath.IsAbs(rawPath) {
			return shellValidatedTarget{}, fmt.Errorf("ultra shell: remote workspace path %q must be absolute", rawPath)
		}
		cleanRemote := filepath.Clean(rawPath)
		if cleanRemote == "/" {
			return shellValidatedTarget{}, errors.New("ultra shell: refusing to bind filesystem root / as remote workspace")
		}
		return shellValidatedTarget{
			agentID:  agentID,
			taskID:   task.ID,
			readOnly: false,
			host:     host,
			workDir:  cleanRemote,
		}, nil
	}

	// Local execution: resolve authoritative project root and prevent canonical
	// symlink escapes from the active/bound project.
	var agRoot, taskRoot string
	if p := strings.TrimSpace(ag.Project); p != "" {
		var err error
		agRoot, err = shellResolveProjectRoot(policy, p)
		if err != nil {
			return shellValidatedTarget{}, err
		}
	}
	if p := strings.TrimSpace(task.Project); p != "" {
		var err error
		taskRoot, err = shellResolveProjectRoot(policy, p)
		if err != nil {
			return shellValidatedTarget{}, err
		}
	}
	if agRoot != "" && taskRoot != "" && agRoot != taskRoot {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: agent project root %q disagrees with task project root %q", agRoot, taskRoot)
	}

	projectRoot := taskRoot
	if projectRoot == "" {
		projectRoot = agRoot
	}
	if projectRoot == "" && stateProject != "" {
		var err error
		projectRoot, err = shellResolveProjectRoot(policy, stateProject)
		if err != nil {
			return shellValidatedTarget{}, err
		}
	}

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
	if projectRoot != "" && !leasePathWithin(projectRoot, canonPath) {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: workspace path %q resolves to %q outside active project root %q", rawPath, canonPath, projectRoot)
	}

	// Fail closed before acquiring leases if kernel sandbox isolation is unavailable.
	if err := shellSandboxProbeFn(); err != nil {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: safe local isolation unavailable: %w", err)
	}

	return shellValidatedTarget{
		agentID:     agentID,
		taskID:      task.ID,
		readOnly:    task.ReadOnly,
		projectRoot: projectRoot,
		workDir:     canonPath,
	}, nil
}

func shellVerifyTargetUnchanged(before, after shellValidatedTarget) error {
	if before.agentID != after.agentID {
		return errors.New("ultra shell: agent binding changed while acquiring lease")
	}
	if before.taskID != after.taskID {
		return fmt.Errorf("ultra shell: task binding changed while acquiring lease (%q -> %q)", before.taskID, after.taskID)
	}
	if before.readOnly != after.readOnly {
		return fmt.Errorf("ultra shell: READONLY binding changed while acquiring lease (%v -> %v)", before.readOnly, after.readOnly)
	}
	if before.host != after.host {
		return fmt.Errorf("ultra shell: host binding changed while acquiring lease (%q -> %q)", before.host, after.host)
	}
	if before.projectRoot != after.projectRoot {
		return fmt.Errorf("ultra shell: project binding changed while acquiring lease (%q -> %q)", before.projectRoot, after.projectRoot)
	}
	if before.workDir != after.workDir {
		return fmt.Errorf("ultra shell: canonical workspace path changed while acquiring lease (%q -> %q)", before.workDir, after.workDir)
	}
	return nil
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
	// release happens ONLY after completion/termination rules are satisfied.
	launched := false
	defer func() {
		if !launched {
			_ = lease.release()
		}
	}()

	// Post-acquisition revalidation catches TOCTOU changes to task status,
	// task ID, READONLY mode, agent status, host, project root, or symlinked paths.
	freshTarget, err := shellValidateContext(store, policy, a, command)
	if err != nil {
		return "", err
	}
	if err := shellVerifyTargetUnchanged(target, freshTarget); err != nil {
		return "", err
	}

	if target.host != "" {
		launched = true
		return shellRunRemote(ctx, lease, freshTarget, command)
	}

	if err := bindCheckout(store, freshTarget.agentID); err != nil {
		return "", err
	}

	launched = true
	return shellRunLocal(ctx, lease, freshTarget, command)
}

func shellCollectSkillReadPaths(workDir, projectRoot string) []string {
	homeRaw, _ := os.UserHomeDir()
	var homeCanon, eulerCanon string
	if homeRaw != "" {
		if cp, err := leaseCanonicalPath(homeRaw); err == nil {
			homeCanon = cp
			if ep, err := leaseCanonicalPath(filepath.Join(homeRaw, ".euler")); err == nil {
				eulerCanon = ep
			}
		}
	}

	isUnsafeRoot := func(canon string) bool {
		switch canon {
		case "/", "/etc", "/root", "/home", "/tmp", "/var", "/proc", "/sys":
			return true
		}
		if homeCanon != "" && canon == homeCanon {
			return true
		}
		if eulerCanon != "" && canon == eulerCanon {
			return true
		}
		return false
	}

	// Build canonical trusted skill root directories (global skills dirs and
	// ancestor project .euler/skills dirs within projectRoot).
	var trustedSkillRoots []string
	addTrustedRoot := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || !filepath.IsAbs(raw) {
			return
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil {
			return
		}
		canon := filepath.Clean(resolved)
		if isUnsafeRoot(canon) {
			return
		}
		fi, err := os.Stat(canon)
		if err != nil || !fi.IsDir() {
			return
		}
		trustedSkillRoots = append(trustedSkillRoots, canon)
	}

	if homeRaw != "" {
		addTrustedRoot(filepath.Join(homeRaw, ".euler", "skills"))
	}
	if override := strings.TrimSpace(os.Getenv("EULER_SKILLS_DIR")); override != "" && filepath.IsAbs(override) {
		addTrustedRoot(override)
	}
	if projectRoot != "" {
		addTrustedRoot(filepath.Join(projectRoot, ".euler", "skills"))
	}

	isWithinTrustedRoot := func(canon string) bool {
		for _, root := range trustedSkillRoots {
			if leasePathWithin(root, canon) {
				return true
			}
		}
		if projectRoot != "" && leasePathWithin(projectRoot, canon) {
			return true
		}
		return false
	}

	seen := make(map[string]struct{})
	var out []string

	addCandidate := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || !filepath.IsAbs(raw) {
			return
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil {
			return
		}
		canon := filepath.Clean(resolved)
		if isUnsafeRoot(canon) {
			return
		}
		// Never follow a symlink out of trusted skill roots / project root into
		// arbitrary host files (e.g. ~/.euler/auth.json or ~/.bashrc).
		if !isWithinTrustedRoot(canon) {
			return
		}
		if workDir != "" && leasePathWithin(workDir, canon) {
			return
		}
		if _, dup := seen[canon]; dup {
			return
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}

	for _, root := range trustedSkillRoots {
		addCandidate(root)
	}
	for _, sk := range shellDiscoverSkillsFn(workDir) {
		addCandidate(sk.BaseDir)
		addCandidate(sk.FilePath)
	}

	sort.Strings(out)
	return out
}

func shellCollectToolchainPaths(bashPath string) []string {
	homeRaw, _ := os.UserHomeDir()
	var homeCanon string
	if homeRaw != "" {
		if cp, err := leaseCanonicalPath(homeRaw); err == nil {
			homeCanon = cp
		}
	}

	seen := make(map[string]struct{})
	var out []string

	addDir := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || !filepath.IsAbs(raw) {
			return
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil {
			return
		}
		canon := filepath.Clean(resolved)
		if canon == "/" || leasePathWithin("/usr", canon) || leasePathWithin("/bin", canon) {
			return
		}
		// Never expose user home directories as toolchain paths.
		if leasePathWithin("/root", canon) || leasePathWithin("/home", canon) {
			return
		}
		if homeCanon != "" && leasePathWithin(homeCanon, canon) {
			return
		}
		if _, dup := seen[canon]; dup {
			return
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}

	if goroot := runtime.GOROOT(); goroot != "" {
		addDir(goroot)
	}
	if bashPath != "" {
		addDir(filepath.Dir(bashPath))
	}
	sort.Strings(out)
	return out
}

func shellRunLocal(ctx context.Context, lease *leaseHandle, target shellValidatedTarget, command string) (string, error) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: bash not found: %w", err)
	}
	if resolvedBash, err := filepath.EvalSymlinks(bashPath); err == nil {
		bashPath = filepath.Clean(resolvedBash)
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
	if canonScratch, err := leaseCanonicalPath(scratchDir); err == nil {
		scratchDir = canonScratch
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
		BashPath:       bashPath,
		WorkDir:        target.workDir,
		ScratchDir:     scratchDir,
		ReadOnlyPaths:  shellCollectSkillReadPaths(target.workDir, target.projectRoot),
		ToolchainPaths: shellCollectToolchainPaths(bashPath),
		Command:        command,
		Env:            shellBuildLocalEnv(target.workDir, scratchDir, target.readOnly),
		ReadOnly:       target.readOnly,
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

	return shellWaitAndRelinquishLocal(ctx, cmd, lease, outBuf, sandboxErrCh)
}

// shellRunRemote executes a command on a single allowlisted remote host via the
// installed `remote exec` inventory CLI while holding an exclusive host lease.
// Remote execution provides NO remote filesystem sandbox or remote network
// isolation guarantees; interrupted or uncertain remote jobs retain their host
// lease in "recovery" status rather than silently releasing or reassigning it.
func shellRunRemote(ctx context.Context, lease *leaseHandle, target shellValidatedTarget, command string) (string, error) {
	remoteTimeout := shellEffectiveTimeout(ctx)
	cmd, err := shellRemoteCmdFn(target.host, target.workDir, command, remoteTimeout)
	if err != nil {
		_ = lease.release()
		return "", err
	}
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	stdoutBuf := &shellLimitedBuffer{limit: shellRemoteMaxJSONBytes}
	stderrBuf := &shellLimitedBuffer{limit: shellRemoteMaxErrBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if err := lease.markLaunching(); err != nil {
		_ = lease.release()
		return "", err
	}

	if err := cmd.Start(); err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: start remote CLI exec for host %q: %w", target.host, err)
	}

	pid := cmd.Process.Pid
	if err := lease.markRunning(pid); err != nil {
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		_ = cmd.Wait()
		_ = lease.markRecovery(fmt.Sprintf("remote host %q job failed to persist running pid %d: %v", target.host, pid, err))
		return "", err
	}

	waitTimeout := remoteTimeout + shellRemoteWaitGrace
	runCtx, cancel := context.WithTimeout(ctx, waitTimeout)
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

	pgDead := leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)

	// Interrupted local wait or lingering local CLI process leaves remote state uncertain.
	if canceled {
		reason := fmt.Sprintf("remote job on host %q interrupted by cancellation; lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		return "", fmt.Errorf("ultra shell: %s: %w", reason, ctx.Err())
	}
	if timedOut {
		reason := fmt.Sprintf("remote CLI wait for host %q timed out; remote job state uncertain, lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		return "", fmt.Errorf("ultra shell: %s: %w", reason, context.DeadlineExceeded)
	}
	if !pgDead {
		reason := fmt.Sprintf("remote CLI process group %d for host %q did not terminate cleanly; lease retained in recovery", pid, target.host)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	rawStdout, stdoutTruncated := stdoutBuf.snapshotBytes()
	rawStderr, _ := stderrBuf.snapshot()
	if stdoutTruncated {
		reason := fmt.Sprintf("remote CLI output for host %q exceeded %d-byte JSON limit; remote state uncertain, lease retained in recovery", target.host, shellRemoteMaxJSONBytes)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	res, parseErr := shellParseRemoteOutput(target.host, rawStdout)
	if parseErr != nil {
		detail := strings.TrimSpace(rawStderr)
		if detail != "" {
			if len(detail) > 512 {
				detail = detail[:512] + "..."
			}
			parseErr = fmt.Errorf("%w (stderr: %s)", parseErr, detail)
		}
		reason := fmt.Sprintf("remote CLI output for host %q could not be verified (%v); lease retained in recovery", target.host, parseErr)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	combined, truncated := shellCombineRemoteStreams(res.Stdout, res.Stderr)

	switch res.Status {
	case "ok":
		if waitErr != nil {
			reason := fmt.Sprintf("remote CLI for host %q exited with error (%v) despite ok result; lease retained in recovery", target.host, waitErr)
			_ = lease.markRecovery(reason)
			return "", errors.New("ultra shell: " + reason)
		}
		exitCode := 0
		if res.ExitCode != nil {
			exitCode = *res.ExitCode
		}
		if err := lease.release(); err != nil {
			return "", fmt.Errorf("ultra shell: release lease: %w", err)
		}
		formatted := shellFormatOutput(exitCode, combined, truncated, false)
		if exitCode != 0 {
			return formatted, fmt.Errorf("ultra shell: remote command on %q exited with status %d", target.host, exitCode)
		}
		return formatted, nil

	case "failed":
		exitCode := 1
		if res.ExitCode != nil && *res.ExitCode != 0 {
			exitCode = *res.ExitCode
		}
		if err := lease.release(); err != nil {
			return "", fmt.Errorf("ultra shell: release lease: %w", err)
		}
		formatted := shellFormatOutput(exitCode, combined, truncated, false)
		return formatted, fmt.Errorf("ultra shell: remote command on %q failed with status %d", target.host, exitCode)

	case "timeout":
		exitCode := 124
		if res.ExitCode != nil && *res.ExitCode != 0 {
			exitCode = *res.ExitCode
		}
		reason := fmt.Sprintf("remote command on host %q timed out; remote process may still be running, lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		formatted := shellFormatOutput(exitCode, combined, truncated, true)
		return formatted, fmt.Errorf("ultra shell: %s: %w", reason, context.DeadlineExceeded)

	case "error":
		exitCode := 1
		if res.ExitCode != nil && *res.ExitCode != 0 {
			exitCode = *res.ExitCode
		}
		reason := fmt.Sprintf("remote execution error on host %q; remote job state uncertain, lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		formatted := shellFormatOutput(exitCode, combined, truncated, false)
		return formatted, errors.New("ultra shell: " + reason)

	default:
		reason := fmt.Sprintf("unexpected remote status %q on host %q; lease retained in recovery", res.Status, target.host)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}
}

func shellWaitAndRelinquishLocal(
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
