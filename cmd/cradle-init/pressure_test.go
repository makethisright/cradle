package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/agent"
)

func startTestAgentWithPressure(t *testing.T, proc, cfgPath string, pcfg pressureConfig) string {
	t.Helper()
	uds := startTestAgentHandler(t, newAgentHandlerWithPressure(proc, cfgPath, func() error { return nil }, pcfg))
	return uds
}

func startTestAgentHandler(t *testing.T, h http.Handler) string {
	t.Helper()
	uds := filepath.Join(t.TempDir(), "vsock")
	ln, err := startConnectSocket(t, uds)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return uds
}

func startConnectSocket(t *testing.T, uds string) (*connectListener, error) {
	t.Helper()
	ln, err := (&connectSocketFactory{}).listen(uds)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { ln.Close() })
	return ln, nil
}

type connectSocketFactory struct{}

func (*connectSocketFactory) listen(uds string) (*connectListener, error) {
	// Reuse net.Listen via agent_test.go's connectListener.
	ln, err := listenUnix(uds)
	if err != nil {
		return nil, err
	}
	return &connectListener{ln: ln}, nil
}

func writeMeminfo(t *testing.T, path string, availKB, balloonKB uint64) {
	t.Helper()
	content := fmt.Sprintf("MemTotal:        4194304 kB\nMemFree:          100000 kB\nMemAvailable:    %d kB\nBalloon:         %d kB\n", availKB, balloonKB)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPressurePSITriggersAndCancel(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	writeMeminfo(t, meminfo, 180000, 524288)

	var mu sync.Mutex
	writers := map[string]int{}
	pcfg := pressureConfig{
		psiPath:     filepath.Join(dir, "psi"),
		meminfoPath: meminfo,
		pollFast:    50 * time.Millisecond,
		pollIdle:    100 * time.Millisecond,
		psiEvents:   unix.POLLIN,
		openPSI: func(_, trigger string) (int, error) {
			var p [2]int
			if err := unix.Pipe2(p[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
				return -1, err
			}
			mu.Lock()
			writers[trigger] = p[1]
			mu.Unlock()
			t.Cleanup(func() { _ = unix.Close(p[1]) })
			return p[0], nil
		},
		drainPSI: func(fd int) {
			var b [16]byte
			_, _ = unix.Read(fd, b[:])
		},
	}

	uds := startTestAgentWithPressure(t, dir, configPath, pcfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events := make(chan agent.PressureEvent, 8)
	done := make(chan error, 1)
	go func() {
		done <- agent.WatchPressure(ctx, uds, 0, func(ev agent.PressureEvent) {
			events <- ev
		})
	}()

	// Wait until the handler has registered both PSI triggers.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		ready := len(writers) == 2
		mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for PSI triggers to open")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Trigger "some".
	mu.Lock()
	someW := writers[psiTriggerSome]
	fullW := writers[psiTriggerFull]
	mu.Unlock()

	if _, err := unix.Write(someW, []byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Level != "some" || ev.MemAvailable != 180000<<10 {
			t.Fatalf("got %+v, want some with mem_available=%d", ev, uint64(180000<<10))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for some event")
	}

	// Trigger "full".
	writeMeminfo(t, meminfo, 50000, 524288)
	if _, err := unix.Write(fullW, []byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Level != "full" || ev.MemAvailable != 50000<<10 {
			t.Fatalf("got %+v, want full with mem_available=%d", ev, uint64(50000<<10))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for full event")
	}

	// Cancelling the client context closes the stream and PSI fds cleanly.
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchPressure returned %v, want nil or context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchPressure to exit after cancel")
	}

	// Verify the server handler exited and closed its PSI read fds (writing
	// to the peer write end must fail with EPIPE).
	closedDeadline := time.Now().Add(2 * time.Second)
	for {
		_, err := unix.Write(someW, []byte{1})
		if errors.Is(err, unix.EPIPE) {
			break
		}
		if time.Now().After(closedDeadline) {
			t.Fatalf("PSI read fd not closed after client disconnect (last write err=%v)", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPressureFullPrecedenceAndErrorCleanup(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	writeMeminfo(t, meminfo, 90000, 524288)

	var mu sync.Mutex
	writers := map[string]int{}
	pcfg := pressureConfig{
		psiPath:     filepath.Join(dir, "psi"),
		meminfoPath: meminfo,
		pollFast:    50 * time.Millisecond,
		pollIdle:    100 * time.Millisecond,
		psiEvents:   unix.POLLIN,
		openPSI: func(_, trigger string) (int, error) {
			var p [2]int
			if err := unix.Pipe2(p[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
				return -1, err
			}
			mu.Lock()
			writers[trigger] = p[1]
			mu.Unlock()
			return p[0], nil
		},
		drainPSI: func(fd int) {
			var b [16]byte
			_, _ = unix.Read(fd, b[:])
		},
	}

	uds := startTestAgentWithPressure(t, dir, configPath, pcfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events := make(chan agent.PressureEvent, 8)
	go func() {
		_ = agent.WatchPressure(ctx, uds, 0, func(ev agent.PressureEvent) {
			events <- ev
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		ready := len(writers) == 2
		mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for PSI triggers to open")
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	someW := writers[psiTriggerSome]
	fullW := writers[psiTriggerFull]
	mu.Unlock()
	defer func() {
		if someW >= 0 {
			_ = unix.Close(someW)
		}
		if fullW >= 0 {
			_ = unix.Close(fullW)
		}
	}()

	// Closing fullW triggers POLLHUP on fullFd; handler must drop fullFd
	// without spinning and continue serving someFd.
	_ = unix.Close(fullW)
	fullW = -1
	select {
	case ev := <-events:
		t.Fatalf("unexpected event after POLLHUP on full fd: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}

	if _, err := unix.Write(someW, []byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Level != "some" {
			t.Fatalf("got %+v, want some", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for some event after full fd closed")
	}
}

func TestPressureMissingBalloonLine(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	// Pre-6.16 kernel meminfo without a Balloon: line.
	if err := os.WriteFile(meminfo, []byte("MemTotal:        4194304 kB\nMemAvailable:    100000 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pcfg := pressureConfig{
		psiPath:     filepath.Join(dir, "missing-psi"),
		meminfoPath: meminfo,
		pollFast:    20 * time.Millisecond,
		pollIdle:    20 * time.Millisecond,
		openPSI:     func(string, string) (int, error) { return -1, unix.ENOENT },
	}
	uds := startTestAgentWithPressure(t, dir, configPath, pcfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events := make(chan agent.PressureEvent, 4)
	go func() {
		_ = agent.WatchPressure(ctx, uds, 256<<20, func(ev agent.PressureEvent) {
			events <- ev
		})
	}()

	select {
	case ev := <-events:
		if ev.Level != "low" || ev.MemAvailable != 100000<<10 {
			t.Fatalf("got %+v, want low with mem_available=%d", ev, uint64(100000<<10))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for low event without Balloon: line")
	}
}

func TestPressurePSIFallbackAndLowMemAvailable(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	// Start with balloon=0 and low MemAvailable: should NOT emit "low".
	writeMeminfo(t, meminfo, 100000, 0)

	pcfg := pressureConfig{
		psiPath:     filepath.Join(dir, "missing-psi"),
		meminfoPath: meminfo,
		pollFast:    20 * time.Millisecond,
		pollIdle:    20 * time.Millisecond,
		openPSI: func(string, string) (int, error) {
			return -1, unix.ENOENT
		},
	}

	uds := startTestAgentWithPressure(t, dir, configPath, pcfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events := make(chan agent.PressureEvent, 8)
	go func() {
		_ = agent.WatchPressure(ctx, uds, 256<<20, func(ev agent.PressureEvent) {
			events <- ev
		})
	}()

	// With balloon=0, no "low" event should fire.
	select {
	case ev := <-events:
		t.Fatalf("unexpected event with balloon=0: %+v", ev)
	case <-time.After(80 * time.Millisecond):
	}

	// Once balloon > 0 and MemAvailable < headroom, "low" should fire promptly.
	writeMeminfo(t, meminfo, 100000, 262144)
	select {
	case ev := <-events:
		if ev.Level != "low" || ev.MemAvailable != 100000<<10 {
			t.Fatalf("got %+v, want low with mem_available=%d", ev, uint64(100000<<10))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for low event")
	}
	cancel()
}

func TestPressureBadHeadroom(t *testing.T) {
	h := handlePressure(defaultPressureConfig(t.TempDir()))
	req := httptest.NewRequest(http.MethodGet, "/pressure?headroom=notanumber", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}
