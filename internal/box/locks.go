package box

import (
	"context"
	"sync"
)

// Locks are mutexes by name. The zero value is ready to use.
type Locks struct {
	mu   sync.Mutex
	held map[string]chan struct{} // buffered (cap 1); full while locked
}

func (l *Locks) of(name string) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.held[name]
	if c == nil {
		if l.held == nil {
			l.held = map[string]chan struct{}{}
		}
		c = make(chan struct{}, 1)
		l.held[name] = c
	}
	return c
}

// Lock locks name until the returned func is called. It fails if ctx ends first.
func (l *Locks) Lock(ctx context.Context, name string) (unlock func(), err error) {
	c := l.of(name)
	select {
	case c <- struct{}{}:
		return func() { <-c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TryLock locks name if it is free, or returns ok=false immediately.
func (l *Locks) TryLock(name string) (unlock func(), ok bool) {
	c := l.of(name)
	select {
	case c <- struct{}{}:
		return func() { <-c }, true
	default:
		return nil, false
	}
}
