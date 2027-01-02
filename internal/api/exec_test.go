package api_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/makethisright/cradle/internal/api"
)

func TestExecFramesRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := api.WriteExecData(&buf, []byte("hello ")); err != nil {
		t.Fatal(err)
	}
	if err := api.WriteExecData(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.WriteExecData(&buf, []byte("world\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := api.WriteExecExit(&buf, 42); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	for {
		kind, data, code, err := api.ReadExecFrame(&buf)
		if err != nil {
			t.Fatalf("ReadExecFrame: %v", err)
		}
		if kind == api.ExecData {
			out.Write(data)
			continue
		}
		if kind != api.ExecExit {
			t.Fatalf("kind = %d, want ExecExit", kind)
		}
		if code != 42 {
			t.Fatalf("code = %d, want 42", code)
		}
		break
	}
	if got := out.String(); got != "hello world\r\n" {
		t.Fatalf("output = %q, want %q", got, "hello world\r\n")
	}
}

func TestReadExecFrameErrors(t *testing.T) {
	tests := []struct {
		name string
		raw  []byte
		want error
	}{
		{name: "empty", raw: nil, want: io.EOF},
		{name: "short header", raw: []byte{api.ExecData, 0, 1}, want: io.ErrUnexpectedEOF},
		{name: "truncated data", raw: []byte{api.ExecData, 0, 0, 0, 5, 'a', 'b'}, want: io.ErrUnexpectedEOF},
		{name: "bad exit len", raw: []byte{api.ExecExit, 0, 0, 0, 2, 0, 0}},
		{name: "unknown type", raw: []byte{99, 0, 0, 0, 0}},
		{
			name: "too large",
			raw: func() []byte {
				b := make([]byte, 5)
				b[0] = api.ExecData
				binary.BigEndian.PutUint32(b[1:], 2<<20)
				return b
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := api.ReadExecFrame(bytes.NewReader(tt.raw))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tt.want != nil && err != tt.want {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}
