package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/driver"
)

type execFakeRuntime struct {
	driver.Runtime
	cmd func([]string) *exec.Cmd
}

func (f execFakeRuntime) Running(*driver.Machine) bool { return true }
func (f execFakeRuntime) Command(_ *driver.Machine, a []string) (*exec.Cmd, error) {
	return f.cmd(a), nil
}

func TestExecDisconnectEndsHandler(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "silent command", args: []string{"sleep", "60"}},
		{name: "active output", args: []string{"sh", "-c", "while true; do echo hi; done"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := startFakeBox(t, execFakeRuntime{cmd: func(args []string) *exec.Cmd {
				return exec.Command(args[0], args[1:]...)
			}})
			done := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				handler(s).ServeHTTP(w, r)
			}))
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(api.Exec{Args: tt.args, Root: true})
			req, _ := http.NewRequest("POST", srv.URL+"/v1/boxes/a.default/exec", bytes.NewReader(body))
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", api.ExecUpgrade)
			if err := req.Write(conn); err != nil {
				conn.Close()
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil {
				conn.Close()
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				conn.Close()
				t.Fatalf("status = %d, want 101", resp.StatusCode)
			}
			conn.Close()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("exec handler did not exit after client disconnected")
			}
		})
	}
}

func TestFifoWriter(t *testing.T) {
	p := filepath.Join(t.TempDir(), "console.in")
	w := &fifoWriter{path: p}
	defer w.Close()

	// Stopped (no FIFO): discards without error.
	if n, err := w.Write([]byte("ignored")); err != nil || n != 7 {
		t.Fatalf("stopped write: n=%d err=%v", n, err)
	}

	// Box starts: FIFO created and reader opened.
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	r1, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatalf("first write: %v", err)
	}
	buf := make([]byte, 16)
	n, err := r1.Read(buf)
	if err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("first read: %q, %v", buf[:n], err)
	}

	// Box restarts: old FIFO reader closes, new FIFO created and opened.
	r1.Close()
	os.Remove(p)
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	r2, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if _, err := w.Write([]byte("again")); err != nil {
		t.Fatalf("after restart write: %v", err)
	}
	n, err = r2.Read(buf)
	if err != nil || string(buf[:n]) != "again" {
		t.Fatalf("after restart read: %q, %v", buf[:n], err)
	}

	// Box stops: reader closes, FIFO removed; writes discard without error.
	r2.Close()
	os.Remove(p)
	if n, err := w.Write([]byte("bye")); err != nil || n != 3 {
		t.Fatalf("after stop write: n=%d err=%v", n, err)
	}
}

func TestExecExitStatus(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantOut  string
		wantCode int
	}{
		{name: "zero", args: []string{"true"}, wantCode: 0},
		{name: "one", args: []string{"false"}, wantCode: 1},
		{name: "output and code", args: []string{"sh", "-c", "printf 'hi\\n'; exit 42"}, wantOut: "hi", wantCode: 42},
		{name: "signaled", args: []string{"sh", "-c", "kill -9 $$"}, wantCode: 128 + int(syscall.SIGKILL)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := startFakeBox(t, execFakeRuntime{cmd: func(args []string) *exec.Cmd {
				return exec.Command(args[0], args[1:]...)
			}})
			srv := httptest.NewServer(handler(s))
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			body, _ := json.Marshal(api.Exec{Args: tt.args, Root: true})
			req, _ := http.NewRequest("POST", srv.URL+"/v1/boxes/a.default/exec", bytes.NewReader(body))
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", api.ExecUpgrade)
			if err := req.Write(conn); err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("status = %d, want 101", resp.StatusCode)
			}

			var out bytes.Buffer
			var gotCode int
			gotExit := false
			for {
				kind, data, code, err := api.ReadExecFrame(br)
				if err != nil {
					t.Fatalf("ReadExecFrame: %v", err)
				}
				if kind == api.ExecData {
					out.Write(data)
					continue
				}
				if kind == api.ExecExit {
					gotCode = code
					gotExit = true
					break
				}
			}
			if !gotExit {
				t.Fatal("missing ExecExit frame")
			}
			if gotCode != tt.wantCode {
				t.Errorf("exit code = %d, want %d", gotCode, tt.wantCode)
			}
			if tt.wantOut != "" && !strings.Contains(out.String(), tt.wantOut) {
				t.Errorf("output = %q, want substring %q", out.String(), tt.wantOut)
			}
		})
	}
}

func TestExecRequiresUpgrade(t *testing.T) {
	s := startFakeBox(t, execFakeRuntime{cmd: func(args []string) *exec.Cmd {
		return exec.Command(args[0], args[1:]...)
	}})
	srv := httptest.NewServer(handler(s))
	defer srv.Close()

	body, _ := json.Marshal(api.Exec{Args: []string{"true"}, Root: true})
	req, _ := http.NewRequest("POST", srv.URL+"/v1/boxes/a.default/exec", bytes.NewReader(body))
	req.Header.Set("Upgrade", "cradle-exec")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatal("unexpected 101 for wrong Upgrade token")
	}
}
