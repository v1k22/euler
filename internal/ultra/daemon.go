package ultra

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// ErrOffline indicates that no ultra daemon is currently listening for the target directory.
var ErrOffline = errors.New("ultra daemon offline")

const (
	daemonSockName           = "daemon.sock"
	daemonLockName           = "daemon.lock"
	daemonMaxUnixPath        = 96
	daemonDialTimeout        = 5 * time.Second
	daemonReadTimeout        = 10 * time.Second
	daemonWriteTimeout       = 10 * time.Second
	daemonDefaultCallTimeout = 30 * time.Second
	daemonProbeTimeout       = 1 * time.Second
	daemonMaxRequestBytes    = 8 << 20
	daemonMaxResponseBytes   = 32 << 20
)

type daemonWireResponse struct {
	Snapshot Snapshot `json:"snapshot"`
	Error    string   `json:"error,omitempty"`
}

type daemonServer struct {
	call     Call
	ln       *net.UnixListener
	uid      uint32
	stopping atomic.Bool

	mu       sync.Mutex
	canceled bool
	reading  map[net.Conn]struct{}
}

// Serve runs the local Unix-socket JSON daemon for dir until a stop request is
// acknowledged or ctx is cancelled. It enforces a 0700 private directory,
// single-instance locking, stale socket cleanup, and graceful handler draining.
func Serve(ctx context.Context, dir string, call Call) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if call == nil {
		return errors.New("ultra daemon handler is required")
	}
	if strings.TrimSpace(dir) == "" {
		return errors.New("ultra daemon directory is required")
	}
	if ctx.Err() != nil {
		return nil
	}

	dirfd, absDir, err := daemonOpenPrivateDirForServe(dir)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirfd) }()

	lockFD, err := daemonAcquireLock(dirfd)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(lockFD) }()

	if err := daemonCleanupStaleSocket(dirfd, absDir); err != nil {
		return err
	}

	ln, err := daemonListenSocket(dirfd, absDir)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Unlinkat(dirfd, daemonSockName, 0) }()
	defer func() { _ = ln.Close() }()

	srv := &daemonServer{
		call:    call,
		ln:      ln,
		uid:     uint32(os.Geteuid()),
		reading: make(map[net.Conn]struct{}),
	}

	serveDone := make(chan struct{})
	defer close(serveDone)
	go func() {
		select {
		case <-ctx.Done():
			srv.shutdownOnCancel()
		case <-serveDone:
		}
	}()

	var wg sync.WaitGroup
	var acceptErr error
	for {
		conn, err := ln.Accept()
		if err != nil {
			if srv.stopping.Load() || ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			acceptErr = fmt.Errorf("accept daemon connection: %w", err)
			break
		}

		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			srv.handleConn(ctx, c)
		}(conn)
	}

	wg.Wait()
	return acceptErr
}

// Connect returns a Call client that sends JSON requests over the local Unix
// socket inside dir. It rejects unsafe directories/sockets and returns an error
// wrapping ErrOffline when the daemon is absent or refusing connections.
func Connect(dir string) Call {
	return func(ctx context.Context, req Request) (Snapshot, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		if strings.TrimSpace(dir) == "" {
			return Snapshot{}, errors.New("ultra daemon directory is required")
		}

		payload, err := json.Marshal(req)
		if err != nil {
			return Snapshot{}, fmt.Errorf("encode request: %w", err)
		}
		payload = append(payload, '\n')
		if int64(len(payload)) > daemonMaxRequestBytes {
			return Snapshot{}, errors.New("request exceeds maximum size")
		}

		dirfd, absDir, dirStat, err := daemonOpenDirForConnect(dir)
		if err != nil {
			return Snapshot{}, err
		}
		defer func() { _ = unix.Close(dirfd) }()

		euid := uint32(os.Geteuid())
		if dirStat.Uid != euid {
			return Snapshot{}, fmt.Errorf("unsafe daemon directory: owned by uid %d", dirStat.Uid)
		}

		var sockStat unix.Stat_t
		if err := unix.Fstatat(dirfd, daemonSockName, &sockStat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				return Snapshot{}, fmt.Errorf("%w: socket absent", ErrOffline)
			}
			return Snapshot{}, fmt.Errorf("stat daemon socket: %w", err)
		}
		if dirStat.Mode&0o077 != 0 {
			return Snapshot{}, fmt.Errorf("unsafe daemon directory permissions %04o: must be 0700", dirStat.Mode&0o777)
		}
		if err := daemonValidateSocketStat(sockStat, euid, true); err != nil {
			return Snapshot{}, err
		}

		dialCtx := ctx
		var dialCancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			dialCtx, dialCancel = context.WithTimeout(ctx, daemonDialTimeout)
		}
		dialPath := daemonSocketAddr(dirfd, absDir, daemonSockName)
		rawConn, dialErr := (&net.Dialer{}).DialContext(dialCtx, "unix", dialPath)
		if dialCancel != nil {
			dialCancel()
		}
		if dialErr != nil {
			if ctx.Err() != nil {
				return Snapshot{}, ctx.Err()
			}
			if daemonIsOfflineErr(dialErr) {
				return Snapshot{}, fmt.Errorf("%w: %v", ErrOffline, dialErr)
			}
			return Snapshot{}, fmt.Errorf("dial daemon socket: %w", dialErr)
		}
		defer func() { _ = rawConn.Close() }()

		uconn, ok := rawConn.(*net.UnixConn)
		if !ok {
			return Snapshot{}, errors.New("unexpected non-unix connection")
		}
		if err := daemonCheckPeerUID(uconn, euid); err != nil {
			return Snapshot{}, err
		}

		callDeadline, hasDeadline := ctx.Deadline()
		if !hasDeadline {
			callDeadline = time.Now().Add(daemonDefaultCallTimeout)
		}
		writeDeadline := time.Now().Add(daemonWriteTimeout)
		if callDeadline.Before(writeDeadline) {
			writeDeadline = callDeadline
		}

		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = uconn.SetDeadline(time.Unix(1, 0))
			case <-done:
			}
		}()

		if err := uconn.SetWriteDeadline(writeDeadline); err != nil {
			return Snapshot{}, fmt.Errorf("set write deadline: %w", err)
		}
		if _, err := uconn.Write(payload); err != nil {
			if ctx.Err() != nil {
				return Snapshot{}, ctx.Err()
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if hasDeadline {
					return Snapshot{}, context.DeadlineExceeded
				}
				return Snapshot{}, fmt.Errorf("write request: %w", context.DeadlineExceeded)
			}
			return Snapshot{}, fmt.Errorf("write request: %w", err)
		}

		if err := uconn.SetReadDeadline(callDeadline); err != nil {
			return Snapshot{}, fmt.Errorf("set read deadline: %w", err)
		}
		line, err := daemonReadLine(uconn, daemonMaxResponseBytes)
		if err != nil {
			if ctx.Err() != nil {
				return Snapshot{}, ctx.Err()
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if hasDeadline {
					return Snapshot{}, context.DeadlineExceeded
				}
				return Snapshot{}, fmt.Errorf("read response: %w", context.DeadlineExceeded)
			}
			return Snapshot{}, fmt.Errorf("read response: %w", err)
		}

		var resp daemonWireResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			return Snapshot{}, fmt.Errorf("decode response: %w", err)
		}
		if resp.Error != "" {
			return resp.Snapshot, errors.New(resp.Error)
		}
		return resp.Snapshot, nil
	}
}

func (s *daemonServer) requestStop() {
	s.stopping.Store(true)
	_ = s.ln.Close()
}

func (s *daemonServer) shutdownOnCancel() {
	s.stopping.Store(true)
	_ = s.ln.Close()

	s.mu.Lock()
	s.canceled = true
	for c := range s.reading {
		_ = c.SetReadDeadline(time.Unix(1, 0))
	}
	s.mu.Unlock()
}

func (s *daemonServer) beginRead(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canceled {
		return false
	}
	s.reading[c] = struct{}{}
	return true
}

func (s *daemonServer) endRead(c net.Conn) {
	s.mu.Lock()
	delete(s.reading, c)
	s.mu.Unlock()
}

func (s *daemonServer) handleConn(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	if err := daemonCheckPeerUID(uconn, s.uid); err != nil {
		return
	}

	if !s.beginRead(uconn) {
		return
	}
	_ = uconn.SetReadDeadline(time.Now().Add(daemonReadTimeout))
	line, err := daemonReadLine(uconn, daemonMaxRequestBytes)
	s.endRead(uconn)
	_ = uconn.SetReadDeadline(time.Time{})

	if err != nil {
		if ctx.Err() != nil || errors.Is(err, io.EOF) {
			return
		}
		_ = daemonWriteResponse(uconn, daemonWireResponse{
			Error: fmt.Sprintf("read request: %v", err),
		})
		return
	}

	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		_ = daemonWriteResponse(uconn, daemonWireResponse{
			Error: fmt.Sprintf("invalid request: %v", err),
		})
		return
	}

	if req.Op == "stop" {
		s.requestStop()
		_ = daemonWriteResponse(uconn, daemonWireResponse{})
		return
	}

	snap, callErr := daemonInvokeCall(ctx, s.call, req)
	resp := daemonWireResponse{Snapshot: snap}
	if callErr != nil {
		resp.Error = callErr.Error()
	}
	_ = daemonWriteResponse(uconn, resp)
}

func daemonInvokeCall(ctx context.Context, call Call, req Request) (snap Snapshot, err error) {
	defer func() {
		if r := recover(); r != nil {
			snap = Snapshot{}
			err = fmt.Errorf("daemon handler panic: %v", r)
		}
	}()
	return call(ctx, req)
}

func daemonOpenPrivateDirForServe(dir string) (int, string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return -1, "", fmt.Errorf("resolve daemon directory: %w", err)
	}

	if st, err := os.Lstat(absDir); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return -1, "", errors.New("unsafe daemon directory: symlink not allowed")
		}
		if !st.IsDir() {
			return -1, "", errors.New("unsafe daemon directory: not a directory")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return -1, "", fmt.Errorf("create daemon directory: %w", err)
		}
	} else {
		return -1, "", fmt.Errorf("stat daemon directory: %w", err)
	}

	dirfd, err := unix.Open(absDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return -1, "", errors.New("unsafe daemon directory: symlink not allowed")
		}
		if errors.Is(err, unix.ENOTDIR) {
			return -1, "", errors.New("unsafe daemon directory: not a directory")
		}
		return -1, "", fmt.Errorf("open daemon directory: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(dirfd, &st); err != nil {
		_ = unix.Close(dirfd)
		return -1, "", fmt.Errorf("fstat daemon directory: %w", err)
	}
	euid := uint32(os.Geteuid())
	if st.Uid != euid {
		_ = unix.Close(dirfd)
		return -1, "", fmt.Errorf("unsafe daemon directory: owned by uid %d", st.Uid)
	}
	if st.Mode&0o777 != 0o700 {
		if err := unix.Fchmod(dirfd, 0o700); err != nil {
			_ = unix.Close(dirfd)
			return -1, "", fmt.Errorf("chmod daemon directory to 0700: %w", err)
		}
		if err := unix.Fstat(dirfd, &st); err != nil {
			_ = unix.Close(dirfd)
			return -1, "", fmt.Errorf("verify daemon directory permissions: %w", err)
		}
		if st.Mode&0o077 != 0 {
			_ = unix.Close(dirfd)
			return -1, "", fmt.Errorf("unsafe daemon directory permissions %04o: must be 0700", st.Mode&0o777)
		}
	}

	return dirfd, absDir, nil
}

func daemonOpenDirForConnect(dir string) (int, string, unix.Stat_t, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return -1, "", unix.Stat_t{}, fmt.Errorf("resolve daemon directory: %w", err)
	}

	dirfd, err := unix.Open(absDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, "", unix.Stat_t{}, fmt.Errorf("%w: %v", ErrOffline, err)
		}
		if errors.Is(err, unix.ELOOP) {
			return -1, "", unix.Stat_t{}, errors.New("unsafe daemon directory: symlink not allowed")
		}
		if errors.Is(err, unix.ENOTDIR) {
			return -1, "", unix.Stat_t{}, errors.New("unsafe daemon directory: not a directory")
		}
		return -1, "", unix.Stat_t{}, fmt.Errorf("open daemon directory: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(dirfd, &st); err != nil {
		_ = unix.Close(dirfd)
		return -1, "", unix.Stat_t{}, fmt.Errorf("fstat daemon directory: %w", err)
	}
	return dirfd, absDir, st, nil
}

func daemonAcquireLock(dirfd int) (int, error) {
	lockFD, err := unix.Openat(dirfd, daemonLockName, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return -1, errors.New("unsafe daemon lock: symlink not allowed")
		}
		return -1, fmt.Errorf("open daemon lock: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Fstat(lockFD, &st); err != nil {
		_ = unix.Close(lockFD)
		return -1, fmt.Errorf("stat daemon lock: %w", err)
	}
	euid := uint32(os.Geteuid())
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(lockFD)
		return -1, errors.New("unsafe daemon lock: not a regular file")
	}
	if st.Uid != euid {
		_ = unix.Close(lockFD)
		return -1, fmt.Errorf("unsafe daemon lock: owned by uid %d", st.Uid)
	}
	if st.Mode&0o077 != 0 {
		if err := unix.Fchmod(lockFD, 0o600); err != nil {
			_ = unix.Close(lockFD)
			return -1, fmt.Errorf("chmod daemon lock: %w", err)
		}
	}

	if err := unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(lockFD)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return -1, errors.New("ultra daemon already running")
		}
		return -1, fmt.Errorf("lock daemon instance: %w", err)
	}
	return lockFD, nil
}

func daemonCleanupStaleSocket(dirfd int, absDir string) error {
	var st unix.Stat_t
	err := unix.Fstatat(dirfd, daemonSockName, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat existing daemon socket: %w", err)
	}

	if err := daemonValidateSocketStat(st, uint32(os.Geteuid()), false); err != nil {
		return err
	}

	probeCtx, probeCancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
	probePath := daemonSocketAddr(dirfd, absDir, daemonSockName)
	probeConn, probeErr := (&net.Dialer{}).DialContext(probeCtx, "unix", probePath)
	probeCancel()
	if probeErr == nil {
		_ = probeConn.Close()
		return errors.New("unsafe daemon socket: address already in use")
	}
	if !daemonIsOfflineErr(probeErr) {
		return fmt.Errorf("probe existing daemon socket: %w", probeErr)
	}

	if err := unix.Unlinkat(dirfd, daemonSockName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove stale daemon socket: %w", err)
	}
	return nil
}

func daemonListenSocket(dirfd int, absDir string) (*net.UnixListener, error) {
	token, err := daemonRandomToken()
	if err != nil {
		return nil, fmt.Errorf("generate temp socket name: %w", err)
	}
	tmpName := ".d." + token + ".sock"
	bindPath := daemonSocketAddr(dirfd, absDir, tmpName)

	rawLn, err := net.Listen("unix", bindPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix socket: %w", err)
	}
	uln, ok := rawLn.(*net.UnixListener)
	if !ok {
		_ = rawLn.Close()
		return nil, errors.New("unexpected non-unix listener")
	}
	uln.SetUnlinkOnClose(false)

	cleanupTmp := func() {
		_ = uln.Close()
		_ = unix.Unlinkat(dirfd, tmpName, 0)
	}

	if err := unix.Fchmodat(dirfd, tmpName, 0o600, 0); err != nil {
		cleanupTmp()
		return nil, fmt.Errorf("chmod daemon socket: %w", err)
	}

	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, tmpName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		cleanupTmp()
		return nil, fmt.Errorf("verify daemon socket: %w", err)
	}
	if err := daemonValidateSocketStat(st, uint32(os.Geteuid()), true); err != nil {
		cleanupTmp()
		return nil, err
	}

	if err := unix.Renameat2(dirfd, tmpName, dirfd, daemonSockName, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
			if err2 := unix.Renameat(dirfd, tmpName, dirfd, daemonSockName); err2 != nil {
				cleanupTmp()
				return nil, fmt.Errorf("publish daemon socket: %w", err2)
			}
		} else {
			cleanupTmp()
			return nil, fmt.Errorf("publish daemon socket: %w", err)
		}
	}

	return uln, nil
}

func daemonValidateSocketStat(st unix.Stat_t, wantUID uint32, requirePrivatePerm bool) error {
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return errors.New("unsafe daemon socket: symlink not allowed")
	case unix.S_IFSOCK:
	default:
		return errors.New("unsafe daemon socket: not a unix socket")
	}
	if st.Uid != wantUID {
		return fmt.Errorf("unsafe daemon socket: owned by uid %d", st.Uid)
	}
	if requirePrivatePerm && st.Mode&0o077 != 0 {
		return fmt.Errorf("unsafe daemon socket: insecure permissions %04o", st.Mode&0o777)
	}
	return nil
}

func daemonSocketAddr(dirfd int, absDir, name string) string {
	full := filepath.Join(absDir, name)
	if len(full) <= daemonMaxUnixPath {
		return full
	}
	return fmt.Sprintf("/proc/self/fd/%d/%s", dirfd, name)
}

func daemonRandomToken() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func daemonCheckPeerUID(conn *net.UnixConn, wantUID uint32) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("inspect unix peer credentials: %w", err)
	}
	var (
		ucred   *unix.Ucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		ucred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("control unix peer credentials: %w", err)
	}
	if sockErr != nil {
		return fmt.Errorf("get unix peer credentials: %w", sockErr)
	}
	if ucred.Uid != wantUID {
		return fmt.Errorf("unsafe unix socket peer uid %d (expected %d)", ucred.Uid, wantUID)
	}
	return nil
}

func daemonReadLine(r io.Reader, maxBytes int64) ([]byte, error) {
	br := bufio.NewReader(io.LimitReader(r, maxBytes+1))
	line, err := br.ReadBytes('\n')
	if int64(len(line)) > maxBytes {
		return nil, errors.New("message exceeds maximum size")
	}
	if err != nil {
		if errors.Is(err, io.EOF) && len(bytes.TrimSpace(line)) > 0 {
			return line, nil
		}
		return nil, err
	}
	return line, nil
}

func daemonWriteResponse(conn net.Conn, resp daemonWireResponse) error {
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := conn.SetWriteDeadline(time.Now().Add(daemonWriteTimeout)); err != nil {
		return err
	}
	_, err = conn.Write(data)
	return err
}

func daemonIsOfflineErr(err error) bool {
	return errors.Is(err, unix.ECONNREFUSED) ||
		errors.Is(err, unix.ENOENT) ||
		errors.Is(err, os.ErrNotExist)
}
