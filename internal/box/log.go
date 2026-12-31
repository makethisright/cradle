package box

import (
	"context"
	"fmt"
	"log"
)

type logKey struct{}

// WithLog attaches a log sink for Logf to ctx.
func WithLog(ctx context.Context, fn func(line string)) context.Context {
	return context.WithValue(ctx, logKey{}, fn)
}

// Logf writes a disk-operation log line to the sink in ctx (see WithLog), or
// to the standard logger if none is set.
func Logf(ctx context.Context, format string, args ...any) {
	if fn, ok := ctx.Value(logKey{}).(func(string)); ok {
		fn(fmt.Sprintf(format, args...))
		return
	}
	log.Printf(format, args...)
}
