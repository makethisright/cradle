package box

import (
	"context"
	"fmt"
	"log"
)

type logKey struct{}

// WithLog has Logf give its lines to fn.
func WithLog(ctx context.Context, fn func(line string)) context.Context {
	return context.WithValue(ctx, logKey{}, fn)
}

// Logf logs a line about work on disks to who asked for it (see WithLog), or
// else to the standard logger.
func Logf(ctx context.Context, format string, args ...any) {
	if fn, ok := ctx.Value(logKey{}).(func(string)); ok {
		fn(fmt.Sprintf(format, args...))
		return
	}
	log.Printf(format, args...)
}
