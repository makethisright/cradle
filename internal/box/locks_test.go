package box

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestLocks(t *testing.T) {
	var l Locks
	unlock, err := l.Lock(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l.TryLock("a"); ok {
		t.Error("locked twice")
	}
	if other, ok := l.TryLock("b"); !ok {
		t.Error("the lock of another name is taken")
	} else {
		other()
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Lock(ended, "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("waiting past the end of ctx: %v", err)
	}
	unlock()
	if again, ok := l.TryLock("a"); !ok {
		t.Error("still locked")
	} else {
		again()
	}
}

// Pulls of one image at the same time unpack it once.
func TestImagesPull(t *testing.T) {
	_, logPath := fakeStateZFS(t)
	writeFile(t, filepath.Join(filepath.Dir(logPath), "mkfs.ext4"), "#!/bin/sh\n", 0o755)
	ref := filepath.Join(t.TempDir(), "img.tar")
	if err := tarball.WriteToFile(ref, nil, empty.Image); err != nil {
		t.Fatal(err)
	}
	i := Images{Dir: t.TempDir(), Dataset: "tank/images", Locks: &Locks{}}
	errs := make(chan error)
	for range 3 {
		go func() { errs <- i.Pull(t.Context(), ref) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if calls, _ := os.ReadFile(logPath); strings.Count(string(calls), "snapshot tank/images/") != 1 {
		t.Errorf("not unpacked once:\n%s", calls)
	}
}

// An unpack waits for a slot before it makes anything.
func TestImagesGetWaits(t *testing.T) {
	_, logPath := fakeStateZFS(t)
	i := Images{Dir: t.TempDir(), Dataset: "tank/images", Locks: &Locks{}, Slots: make(chan struct{}, 1)}
	i.Slots <- struct{}{}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := i.get(ended, empty.Image, v1.Hash{Algorithm: "sha256", Hex: "abc123"}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if calls, _ := os.ReadFile(logPath); strings.Contains(string(calls), "create") {
		t.Errorf("unpacked without a slot:\n%s", calls)
	}
}
