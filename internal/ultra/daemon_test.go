package ultra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitForDaemonReady(t *testing.T, dir string, errCh <-chan error) Call {
	t.Helper()
	client := Connect(dir)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("daemon exited prematurely before ready: %v", err)
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := client(ctx, Request{Op: "status"})
		cancel()
		if err == nil {
			return client
		}
		if !errors.Is(err, ErrOffline) {
			t.Fatalf("unexpected non-offline error while waiting for daemon: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for daemon in %s", dir)
	return nil
}

func startTestDaemon(t *testing.T, dir string, call Call) (Call, context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		errCh <- Serve(ctx, dir, call)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	client := waitForDaemonReady(t, dir, errCh)
	return client, cancel, errCh
}

func TestDaemonServeAndConnectRoundTrip(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dir := filepath.Join(base, "data")
	// Pre-create with overly permissive mode to verify Serve tightens to 0700.
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	var gotReq atomic.Value
	wantSnap := Snapshot{
		Project: "/work/demo",
		Agents: []Agent{
			{
				ID:      Leader,
				Name:    "Leader",
				Role:    "leader",
				Status:  "running",
				Project: "/work/demo",
				Path:    "/work/demo",
				Transcript: []Line{
					{Kind: "user", Text: "hello", At: 1700000000000},
					{Kind: "assistant", Text: "hi", At: 1700000000100},
				},
				Inbox: []Envelope{
					{ID: "e1", From: "s1", To: Leader, Kind: "peer", Text: "update", At: 1700000000200},
				},
				Pending: &Envelope{ID: "e2", From: "user", To: Leader, Text: "next", At: 1700000000300},
			},
		},
		Tasks: []Task{
			{
				ID:       "t1",
				Title:    "Build daemon",
				Owner:    Leader,
				Project:  "/work/demo",
				Status:   "running",
				ReadOnly: true,
				Started:  1700000000000,
				Members:  []string{Leader, "s1"},
				Handoffs: map[string]string{"s1": "done"},
				Board:    []Entry{{ID: "b1", Author: Leader, Kind: "note", Text: "ok", At: 1700000000400}},
			},
		},
		Questions: []Question{
			{ID: "q1", AgentID: Leader, TaskID: "t1", Text: "Proceed?", Options: []string{"yes", "no"}, At: 1700000000500},
		},
		Leases: []Lease{
			{Owner: "s1", Path: "/work/demo", Host: "local", Job: "j1", Status: "running", PID: 42, Updated: 1700000000600},
		},
	}

	client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		if req.Op != "status" {
			gotReq.Store(req)
		}
		return wantSnap, nil
	})
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("Serve returned error: %v", err)
		}
	}()

	// Verify directory 0700 and socket 0600 permissions.
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir perm = %04o, want 0700", perm)
	}
	sockInfo, err := os.Lstat(filepath.Join(dir, daemonSockName))
	if err != nil {
		t.Fatalf("lstat sock: %v", err)
	}
	if sockInfo.Mode()&os.ModeSocket == 0 {
		t.Fatalf("expected unix socket, got mode %v", sockInfo.Mode())
	}
	if perm := sockInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("sock perm = %04o, want 0600", perm)
	}

	sendReq := Request{
		Op:       "prompt",
		AgentID:  Leader,
		Text:     "inspect repo",
		ID:       "req-1",
		Project:  "/work/demo",
		Path:     "/work/demo",
		Host:     "box-1",
		Parent:   Leader,
		Name:     "senior-1",
		ReadOnly: true,
	}
	snap, err := client(context.Background(), sendReq)
	if err != nil {
		t.Fatalf("client call: %v", err)
	}

	got, ok := gotReq.Load().(Request)
	if !ok {
		t.Fatalf("handler did not receive request")
	}
	if got != sendReq {
		t.Fatalf("request mismatch:\ngot:  %+v\nwant: %+v", got, sendReq)
	}
	if snap.Project != wantSnap.Project || len(snap.Agents) != 1 || len(snap.Tasks) != 1 || len(snap.Questions) != 1 || len(snap.Leases) != 1 {
		t.Fatalf("snapshot mismatch:\ngot:  %+v\nwant: %+v", snap, wantSnap)
	}
	if snap.Agents[0].Pending == nil || snap.Agents[0].Pending.ID != "e2" {
		t.Fatalf("pending envelope lost: %+v", snap.Agents[0].Pending)
	}
}

func TestDaemonOfflineErrors(t *testing.T) {
	t.Parallel()

	t.Run("absent directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "does-not-exist")
		_, err := Connect(dir)(context.Background(), Request{Op: "status"})
		if !errors.Is(err, ErrOffline) {
			t.Fatalf("err = %v, want ErrOffline", err)
		}
	})

	t.Run("absent socket in existing dir", func(t *testing.T) {
		dir := t.TempDir()
		_, err := Connect(dir)(context.Background(), Request{Op: "status"})
		if !errors.Is(err, ErrOffline) {
			t.Fatalf("err = %v, want ErrOffline", err)
		}
	})

	t.Run("refused stale private socket", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}
		sock := filepath.Join(dir, daemonSockName)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := os.Chmod(sock, 0o600); err != nil {
			_ = ln.Close()
			t.Fatalf("chmod: %v", err)
		}
		_ = ln.Close()

		_, err = Connect(dir)(context.Background(), Request{Op: "status"})
		if !errors.Is(err, ErrOffline) {
			t.Fatalf("err = %v, want ErrOffline", err)
		}
	})

	t.Run("empty dir is not ErrOffline", func(t *testing.T) {
		_, err := Connect("   ")(context.Background(), Request{Op: "status"})
		if err == nil {
			t.Fatal("expected error for empty dir")
		}
		if errors.Is(err, ErrOffline) {
			t.Fatalf("unexpected ErrOffline for invalid dir: %v", err)
		}
	})
}

func TestDaemonGracefulStop(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var stopForwarded atomic.Int32
	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})

	client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		if req.Op == "stop" {
			stopForwarded.Add(1)
			return Snapshot{}, errors.New("stop should never reach engine")
		}
		if req.Op == "prompt" {
			close(inFlightStarted)
			<-releaseInFlight
			return Snapshot{Project: "finished-before-stop"}, nil
		}
		return Snapshot{Project: "ok"}, nil
	})
	defer cancel()

	// Start an in-flight request before issuing stop.
	inFlightRes := make(chan Snapshot, 1)
	inFlightErr := make(chan error, 1)
	go func() {
		snap, err := client(context.Background(), Request{Op: "prompt", Text: "slow"})
		inFlightRes <- snap
		inFlightErr <- err
	}()
	<-inFlightStarted

	// Send stop: must ack cleanly without calling engine handler.
	if _, err := client(context.Background(), Request{Op: "stop"}); err != nil {
		t.Fatalf("stop call failed: %v", err)
	}
	if stopForwarded.Load() != 0 {
		t.Fatalf("stop was forwarded to engine %d times", stopForwarded.Load())
	}

	// Serve must still be waiting for the in-flight prompt to finish.
	select {
	case err := <-errCh:
		t.Fatalf("Serve exited before in-flight handler finished: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	// New connections after stop ack must see ErrOffline.
	if _, err := client(context.Background(), Request{Op: "status"}); !errors.Is(err, ErrOffline) {
		t.Fatalf("post-stop call err = %v, want ErrOffline", err)
	}

	// Allow in-flight handler to finish and confirm it succeeds cleanly.
	close(releaseInFlight)
	if err := <-inFlightErr; err != nil {
		t.Fatalf("in-flight request failed during stop: %v", err)
	}
	if snap := <-inFlightRes; snap.Project != "finished-before-stop" {
		t.Fatalf("in-flight snapshot = %+v", snap)
	}

	// Now Serve must exit cleanly with nil and remove socket.
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned error on stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Serve to exit after stop")
	}

	if _, err := os.Lstat(filepath.Join(dir, daemonSockName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket removed after stop, lstat err = %v", err)
	}
}

func TestDaemonCancelJoinsHandlers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	handlerEntered := make(chan struct{})
	var handlerFinished atomic.Bool

	client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		if req.Op == "prompt" {
			close(handlerEntered)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond)
			handlerFinished.Store(true)
			return Snapshot{}, ctx.Err()
		}
		return Snapshot{}, nil
	})

	// Also open a stalled client connection that never writes a newline to
	// verify cancel unblocks reading connections cleanly.
	stalledConn, err := net.Dial("unix", filepath.Join(dir, daemonSockName))
	if err != nil {
		t.Fatalf("dial stalled conn: %v", err)
	}
	defer func() { _ = stalledConn.Close() }()

	reqDone := make(chan error, 1)
	go func() {
		_, err := client(context.Background(), Request{Op: "prompt", Text: "wait"})
		reqDone <- err
	}()
	<-handlerEntered

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned error on cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Serve to join handlers on cancel")
	}

	if !handlerFinished.Load() {
		t.Fatal("Serve returned before in-flight handler finished")
	}
	select {
	case <-reqDone:
	case <-time.After(2 * time.Second):
		t.Fatal("client call did not unblock after server cancel")
	}
	if _, err := os.Lstat(filepath.Join(dir, daemonSockName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket removed on cancel, lstat err = %v", err)
	}
}

func TestDaemonDoubleStart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		return Snapshot{Project: "primary"}, nil
	})

	// Second Serve on same dir must fail immediately with single-instance lock error.
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := Serve(ctx2, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		return Snapshot{Project: "secondary"}, nil
	}); err == nil {
		t.Fatal("expected second Serve to fail due to single-instance lock")
	}

	// Primary daemon must remain healthy and unaffected.
	snap, err := client(context.Background(), Request{Op: "status"})
	if err != nil || snap.Project != "primary" {
		t.Fatalf("primary unhealthy after double-start attempt: snap=%+v err=%v", snap, err)
	}

	// Stop primary and verify restart succeeds on the same dir.
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("primary Serve error: %v", err)
	}

	client2, cancel3, errCh3 := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		return Snapshot{Project: "restarted"}, nil
	})
	defer func() {
		cancel3()
		if err := <-errCh3; err != nil {
			t.Errorf("restarted Serve error: %v", err)
		}
	}()

	snap, err = client2(context.Background(), Request{Op: "status"})
	if err != nil || snap.Project != "restarted" {
		t.Fatalf("restarted daemon failed: snap=%+v err=%v", snap, err)
	}
}

func TestDaemonConcurrentDoubleStartRace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const n = 6
	errCh := make(chan error, n)
	for range n {
		go func() {
			errCh <- Serve(ctx, dir, func(ctx context.Context, req Request) (Snapshot, error) {
				return Snapshot{Project: "winner"}, nil
			})
		}()
	}

	// Wait until N-1 contenders fail with lock errors and 1 is serving.
	failures := 0
	deadline := time.After(3 * time.Second)
	for failures < n-1 {
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("contender exited nil before cancel")
			}
			failures++
		case <-deadline:
			t.Fatalf("expected %d lock failures, got %d", n-1, failures)
		}
	}

	client := waitForDaemonReady(t, dir, errCh)
	snap, err := client(context.Background(), Request{Op: "status"})
	if err != nil || snap.Project != "winner" {
		t.Fatalf("winner unhealthy: snap=%+v err=%v", snap, err)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("winner Serve error: %v", err)
	}
}

func TestDaemonStaleSocketCleanup(t *testing.T) {
	t.Parallel()

	t.Run("removes stale private socket", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}
		sock := filepath.Join(dir, daemonSockName)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen stale: %v", err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := os.Chmod(sock, 0o600); err != nil {
			_ = ln.Close()
			t.Fatalf("chmod sock: %v", err)
		}
		_ = ln.Close()

		client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
			return Snapshot{Project: "cleaned-private"}, nil
		})
		defer func() {
			cancel()
			if err := <-errCh; err != nil {
				t.Errorf("Serve error: %v", err)
			}
		}()

		snap, err := client(context.Background(), Request{Op: "status"})
		if err != nil || snap.Project != "cleaned-private" {
			t.Fatalf("got snap=%+v err=%v", snap, err)
		}
	})

	t.Run("removes stale socket with default perms", func(t *testing.T) {
		dir := t.TempDir()
		sock := filepath.Join(dir, daemonSockName)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen stale: %v", err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- Serve(ctx, dir, func(ctx context.Context, req Request) (Snapshot, error) {
				return Snapshot{Project: "cleaned"}, nil
			})
		}()
		defer func() {
			cancel()
			if err := <-errCh; err != nil {
				t.Errorf("Serve error: %v", err)
			}
		}()

		client := Connect(dir)
		deadline := time.Now().Add(3 * time.Second)
		var snap Snapshot
		for time.Now().Before(deadline) {
			select {
			case err := <-errCh:
				t.Fatalf("Serve exited prematurely: %v", err)
			default:
			}
			callCtx, callCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			snap, err = client(callCtx, Request{Op: "status"})
			callCancel()
			if err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil || snap.Project != "cleaned" {
			t.Fatalf("got snap=%+v err=%v", snap, err)
		}
	})

	t.Run("refuses actively listening foreign socket", func(t *testing.T) {
		dir := t.TempDir()
		sock := filepath.Join(dir, daemonSockName)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen active: %v", err)
		}
		defer func() { _ = ln.Close() }()

		err = Serve(context.Background(), dir, func(ctx context.Context, req Request) (Snapshot, error) {
			return Snapshot{}, nil
		})
		if err == nil {
			t.Fatal("expected Serve to reject actively listening socket")
		}
	})
}

func TestDaemonRejectUnsafeSocketAndDir(t *testing.T) {
	t.Parallel()

	noop := func(ctx context.Context, req Request) (Snapshot, error) { return Snapshot{}, nil }

	t.Run("symlink dir rejected", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		if err := Serve(context.Background(), linkDir, noop); err == nil {
			t.Fatal("Serve accepted symlink dir")
		}
		_, err := Connect(linkDir)(context.Background(), Request{Op: "status"})
		if err == nil || errors.Is(err, ErrOffline) {
			t.Fatalf("Connect symlink dir err = %v, want non-offline error", err)
		}
	})

	t.Run("regular file as dir rejected", func(t *testing.T) {
		filePath := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := Serve(context.Background(), filePath, noop); err == nil {
			t.Fatal("Serve accepted regular file as dir")
		}
		_, err := Connect(filePath)(context.Background(), Request{Op: "status"})
		if err == nil || errors.Is(err, ErrOffline) {
			t.Fatalf("Connect file dir err = %v, want non-offline error", err)
		}
	})

	t.Run("symlink socket rejected and preserved", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "other")
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		sock := filepath.Join(dir, daemonSockName)
		if err := os.Symlink(target, sock); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		if err := Serve(context.Background(), dir, noop); err == nil {
			t.Fatal("Serve accepted symlink socket")
		}
		if _, err := os.Lstat(sock); err != nil {
			t.Fatalf("Serve should not delete symlink socket: %v", err)
		}
		_, err := Connect(dir)(context.Background(), Request{Op: "status"})
		if err == nil || errors.Is(err, ErrOffline) {
			t.Fatalf("Connect symlink socket err = %v, want non-offline error", err)
		}
	})

	t.Run("regular file at socket path rejected and preserved", func(t *testing.T) {
		dir := t.TempDir()
		sock := filepath.Join(dir, daemonSockName)
		if err := os.WriteFile(sock, []byte("important"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		if err := Serve(context.Background(), dir, noop); err == nil {
			t.Fatal("Serve accepted regular file at socket path")
		}
		data, err := os.ReadFile(sock)
		if err != nil || string(data) != "important" {
			t.Fatalf("Serve altered regular file at socket path: data=%q err=%v", data, err)
		}
		_, err = Connect(dir)(context.Background(), Request{Op: "status"})
		if err == nil || errors.Is(err, ErrOffline) {
			t.Fatalf("Connect regular file socket err = %v, want non-offline error", err)
		}
	})

	t.Run("insecure socket permissions rejected on Connect", func(t *testing.T) {
		dir := t.TempDir()
		sock := filepath.Join(dir, daemonSockName)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		if err := os.Chmod(sock, 0o666); err != nil {
			t.Fatalf("chmod: %v", err)
		}

		_, err = Connect(dir)(context.Background(), Request{Op: "status"})
		if err == nil || errors.Is(err, ErrOffline) {
			t.Fatalf("Connect insecure socket err = %v, want non-offline error", err)
		}
	})

	t.Run("insecure directory permissions rejected on Connect when socket exists", func(t *testing.T) {
		dir := t.TempDir()
		sock := filepath.Join(dir, daemonSockName)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer func() { _ = ln.Close() }()
		if err := os.Chmod(sock, 0o600); err != nil {
			t.Fatalf("chmod sock: %v", err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}

		_, err = Connect(dir)(context.Background(), Request{Op: "status"})
		if err == nil || errors.Is(err, ErrOffline) {
			t.Fatalf("Connect insecure dir err = %v, want non-offline error", err)
		}
	})

	t.Run("symlink lock file rejected on Serve", func(t *testing.T) {
		dir := t.TempDir()
		lock := filepath.Join(dir, daemonLockName)
		if err := os.Symlink(filepath.Join(dir, "target"), lock); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := Serve(context.Background(), dir, noop); err == nil {
			t.Fatal("Serve accepted symlink lock file")
		}
	})
}

func TestDaemonLongPath(t *testing.T) {
	t.Parallel()

	// Exceed Linux sockaddr_un sun_path limit (108 bytes) comfortably.
	dir := filepath.Join(
		t.TempDir(),
		strings.Repeat("alpha_", 10),
		strings.Repeat("beta_", 12),
		strings.Repeat("gamma_", 10),
	)
	if full := filepath.Join(dir, daemonSockName); len(full) <= 150 {
		t.Fatalf("expected long socket path > 150 bytes, got %d (%s)", len(full), full)
	}

	client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		return Snapshot{Project: "long-path-ok"}, nil
	})
	defer cancel()

	snap, err := client(context.Background(), Request{Op: "status"})
	if err != nil || snap.Project != "long-path-ok" {
		t.Fatalf("long path call failed: snap=%+v err=%v", snap, err)
	}

	// Double start must still fail on long paths.
	if err := Serve(context.Background(), dir, func(ctx context.Context, req Request) (Snapshot, error) {
		return Snapshot{}, nil
	}); err == nil {
		t.Fatal("expected double start failure on long path")
	}

	// Graceful stop must work on long paths.
	if _, err := client(context.Background(), Request{Op: "stop"}); err != nil {
		t.Fatalf("long path stop failed: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("long path Serve error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for long path Serve shutdown")
	}

	if _, err := client(context.Background(), Request{Op: "status"}); !errors.Is(err, ErrOffline) {
		t.Fatalf("expected ErrOffline after stop on long path, got %v", err)
	}
}

func TestDaemonTimeoutsAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("invalid Serve arguments", func(t *testing.T) {
		if err := Serve(context.Background(), t.TempDir(), nil); err == nil {
			t.Fatal("expected error for nil handler")
		}
		if err := Serve(context.Background(), "", func(ctx context.Context, req Request) (Snapshot, error) {
			return Snapshot{}, nil
		}); err == nil {
			t.Fatal("expected error for empty dir")
		}
	})

	dir := t.TempDir()
	client, cancel, errCh := startTestDaemon(t, dir, func(ctx context.Context, req Request) (Snapshot, error) {
		switch req.Op {
		case "fail":
			return Snapshot{Project: "partial"}, errors.New("engine boom")
		case "soft":
			return Snapshot{Error: "soft error"}, nil
		case "panic":
			panic("unexpected boom")
		case "slow":
			select {
			case <-time.After(500 * time.Millisecond):
				return Snapshot{Project: "done"}, nil
			case <-ctx.Done():
				return Snapshot{}, ctx.Err()
			}
		default:
			return Snapshot{Project: "healthy"}, nil
		}
	})
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("Serve error: %v", err)
		}
	}()

	// Application error + partial snapshot round-trip.
	snap, err := client(context.Background(), Request{Op: "fail"})
	if err == nil || !strings.Contains(err.Error(), "engine boom") {
		t.Fatalf("err = %v, want engine boom", err)
	}
	if snap.Project != "partial" {
		t.Fatalf("partial snapshot lost: %+v", snap)
	}

	// Soft snapshot error with nil Go error.
	snap, err = client(context.Background(), Request{Op: "soft"})
	if err != nil || snap.Error != "soft error" {
		t.Fatalf("soft error mismatch: snap=%+v err=%v", snap, err)
	}

	// Handler panic is caught and does not crash daemon.
	if _, err := client(context.Background(), Request{Op: "panic"}); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("expected panic error, got %v", err)
	}

	// Client timeout aborts slow request cleanly.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if _, err := client(shortCtx, Request{Op: "slow"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow call err = %v, want DeadlineExceeded", err)
	}

	// Pre-cancelled context returns immediately.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, err := client(preCtx, Request{Op: "status"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled err = %v, want context.Canceled", err)
	}

	// Malformed JSON from raw socket gets error response without crashing server.
	rawConn, err := net.Dial("unix", filepath.Join(dir, daemonSockName))
	if err != nil {
		t.Fatalf("dial raw: %v", err)
	}
	if _, err := rawConn.Write([]byte("{not-json\n")); err != nil {
		_ = rawConn.Close()
		t.Fatalf("write raw: %v", err)
	}
	var wireResp daemonWireResponse
	if err := json.NewDecoder(rawConn).Decode(&wireResp); err != nil {
		_ = rawConn.Close()
		t.Fatalf("decode raw error resp: %v", err)
	}
	_ = rawConn.Close()
	if !strings.Contains(wireResp.Error, "invalid request") {
		t.Fatalf("expected invalid request error, got %+v", wireResp)
	}

	// Daemon remains healthy after all error scenarios.
	snap, err = client(context.Background(), Request{Op: "status"})
	if err != nil || snap.Project != "healthy" {
		t.Fatalf("daemon unhealthy after errors: snap=%+v err=%v", snap, err)
	}
}

func TestDaemonConcurrentReconnect(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	client := Connect(dir)

	var gen atomic.Int32
	gen.Store(1)

	startGen := func(g int32) (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- Serve(ctx, dir, func(ctx context.Context, req Request) (Snapshot, error) {
				return Snapshot{Project: fmt.Sprintf("gen-%d", g)}, nil
			})
		}()
		waitForDaemonReady(t, dir, errCh)
		return cancel, errCh
	}

	cancel1, errCh1 := startGen(1)

	const workers = 12
	stopWorkers := make(chan struct{})
	var sawGen1, sawGen2, sawGen3 atomic.Int64
	var unsafeErr atomic.Value
	var wg sync.WaitGroup

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopWorkers:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				snap, err := client(ctx, Request{Op: "status"})
				cancel()
				if err != nil {
					if strings.Contains(err.Error(), "unsafe") {
						unsafeErr.Store(err)
					}
					time.Sleep(5 * time.Millisecond)
					continue
				}
				switch snap.Project {
				case "gen-1":
					sawGen1.Add(1)
				case "gen-2":
					sawGen2.Add(1)
				case "gen-3":
					sawGen3.Add(1)
				}
			}
		}()
	}

	waitForCount := func(name string, counter *atomic.Int64, min int64) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if counter.Load() >= min {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s >= %d (got %d)", name, min, counter.Load())
	}

	waitForCount("gen-1", &sawGen1, 20)

	// Restart 1 -> 2 via graceful stop request.
	if _, err := client(context.Background(), Request{Op: "stop"}); err != nil && !errors.Is(err, ErrOffline) {
		t.Fatalf("stop gen-1: %v", err)
	}
	if err := <-errCh1; err != nil {
		t.Fatalf("gen-1 Serve error: %v", err)
	}
	cancel1()

	cancel2, errCh2 := startGen(2)
	waitForCount("gen-2", &sawGen2, 20)

	// Restart 2 -> 3 via ctx cancellation.
	cancel2()
	if err := <-errCh2; err != nil {
		t.Fatalf("gen-2 Serve error: %v", err)
	}

	cancel3, errCh3 := startGen(3)
	waitForCount("gen-3", &sawGen3, 20)

	close(stopWorkers)
	wg.Wait()

	cancel3()
	if err := <-errCh3; err != nil {
		t.Fatalf("gen-3 Serve error: %v", err)
	}

	if v := unsafeErr.Load(); v != nil {
		t.Fatalf("concurrent reconnect hit unexpected unsafe socket/dir error: %v", v)
	}
}
