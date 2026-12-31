package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/client"
)

// prepareBox asks again if the daemon stops in the middle of an answer, but
// not once it has answered or the box stops.
func TestPrepareBox(t *testing.T) {
	const cutOff = `{"op":"seeding"}` + "\n"
	for _, tc := range []struct {
		name      string
		answers   []string // one for each request
		stop      bool     // at the first op
		wantImage string
		wantErr   string
		wantOps   int
	}{
		{name: "ready", answers: []string{cutOff + `{"log":"x"}{"record":{"image":"i"}}`}, wantImage: "i", wantOps: 1},
		{name: "cut off", answers: []string{cutOff, cutOff + `{"record":{"image":"i"}}`}, wantImage: "i", wantOps: 2},
		{name: "failed", answers: []string{cutOff + `{"error":"no space"}`}, wantErr: "no space", wantOps: 1},
		{name: "stopped", answers: []string{cutOff}, stop: true, wantErr: context.Canceled.Error(), wantOps: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "cradle") // t.TempDir can be too long for a socket
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			l, err := net.Listen("unix", filepath.Join(dir, "sock"))
			if err != nil {
				t.Fatal(err)
			}
			answers := make(chan string, len(tc.answers))
			for _, a := range tc.answers {
				answers <- a
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, <-answers)
				http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			})}
			go srv.Serve(l)
			t.Cleanup(func() { srv.Close() })

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var ops []string
			b, err := prepareBox(ctx, client.New(l.Addr().String()), "a", func(op string) {
				ops = append(ops, op)
				if tc.stop {
					cancel()
				}
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got %v, want %s", err, tc.wantErr)
				}
			} else if err != nil || b.Image != tc.wantImage {
				t.Errorf("got %+v, %v", b, err)
			}
			if !slices.Equal(ops, slices.Repeat([]string{"seeding"}, tc.wantOps)) || len(answers) > 0 {
				t.Errorf("ops %q, %d answers left", ops, len(answers))
			}
		})
	}
}
