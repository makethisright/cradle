package box

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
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
