package run

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
)

// disks tracks per-box disk locks, cached records, and in-flight disk work
// inside the daemon.
type disks struct {
	locks box.Locks // per box, held while disks or metadata files change

	mu      sync.Mutex
	records map[string]*box.Record // cached records, invalidated on disk changes
	changes int                    // generation counter for cache invalidation

	closed bool
	last   int
	cancel map[int]context.CancelCauseFunc // active long-running disk operations
	work   sync.WaitGroup
}

// ErrClosing is returned when PrepareBox is interrupted because the daemon is
// stopping; the caller can retry once the daemon is back.
var ErrClosing = errors.New("the daemon is stopping")

// begin returns a context for a long-running disk operation until end is called;
// Close cancels it.
func (r *Runner) begin(ctx context.Context) (_ context.Context, end func(), err error) {
	d := &r.disks
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, nil, ErrClosing
	}
	if d.cancel == nil {
		d.cancel = map[int]context.CancelCauseFunc{}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	d.last++
	id := d.last
	d.cancel[id] = cancel
	d.work.Add(1)
	return ctx, func() {
		cancel(nil)
		d.mu.Lock()
		delete(d.cancel, id)
		d.mu.Unlock()
		d.work.Done()
	}, nil
}

// Close cancels in-flight disk work and waits for it to finish. Filesystem
// checks and resizes are not cancelled, because interrupting them can damage
// the filesystem.
func (r *Runner) Close() {
	r.disks.mu.Lock()
	r.disks.closed = true
	for _, cancel := range r.disks.cancel {
		cancel(ErrClosing)
	}
	r.disks.mu.Unlock()
	r.disks.work.Wait()
}

// lock acquires box name's disk lock; calling the returned unlock function also
// invalidates its cached record.
func (r *Runner) lock(ctx context.Context, name string) (func(), error) {
	unlock, err := r.disks.locks.Lock(ctx, name)
	if err != nil {
		return nil, err
	}
	return func() { r.remember(name, nil); unlock() }, nil
}

// edit calls fn with box name's root disk record under its lock. It fails if
// the box has no disk, if another operation holds the lock, or if an earlier
// reseed was interrupted (the next start must finish it first, otherwise it
// would clear a newly written request).
func (r *Runner) edit(name string, fn func(box.Store, *box.Record) error) error {
	unlock, ok := r.disks.locks.TryLock(name)
	if !ok {
		return fmt.Errorf("%s's disks are in use by another operation (such as a start); try again when it finishes", name)
	}
	defer unlock()
	defer r.remember(name, nil)
	st := r.store()
	if ok, err := st.HasDataset(name); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%s has no disk yet", name)
	}
	b, err := openDisk(st, name)
	switch {
	case err != nil:
		return err
	case b == nil:
		return fmt.Errorf("%s has no disk yet", name)
	case b.Unfinished:
		return fmt.Errorf("a reseed of %s hasn't finished; start it first", name)
	}
	return fn(st, b)
}

// remember caches b as box name's record, or clears the cache entry if b is nil.
func (r *Runner) remember(name string, b *box.Record) {
	r.disks.mu.Lock()
	defer r.disks.mu.Unlock()
	r.disks.changes++
	if b == nil {
		delete(r.disks.records, name)
		return
	}
	if r.disks.records == nil {
		r.disks.records = map[string]*box.Record{}
	}
	r.disks.records[name] = b
}

// Image returns the image defaults saved when name's disk was seeded, or nil
// before the first start. The caller must not change them.
func (r *Runner) Image(name string) *box.Record {
	r.disks.mu.Lock()
	b, changes := r.disks.records[name], r.disks.changes
	r.disks.mu.Unlock()
	if b != nil {
		return b
	}
	st := r.store()
	if _, err := os.Stat(st.Files(name)); err != nil {
		return nil // without asking zfs
	}
	b, err := st.GetRecord(name)
	if b == nil && err == nil {
		b, err = box.LoadRecord(st.ImagePath(name)) // not migrated yet
	}
	if err != nil {
		return nil
	}
	r.disks.mu.Lock()
	defer r.disks.mu.Unlock()
	if r.disks.changes == changes { // else b may be old
		if r.disks.records == nil {
			r.disks.records = map[string]*box.Record{}
		}
		r.disks.records[name] = b
	}
	return b
}

// PullImage downloads and unpacks b's image in the background so its first start
// only has to clone it. It is a no-op if b already has a disk (e.g. an import).
func (r *Runner) PullImage(b *conf.Box) error {
	if b.Workload.Image == "" || r.Image(b.Name) != nil {
		return nil
	}
	ctx, end, err := r.begin(context.Background())
	if err != nil {
		return err
	}
	defer end()
	return r.store().Images.Pull(ctx, b.Workload.Image)
}

// PrepareBox readies b's disks before the VM starts: it seeds, reseeds, and
// grows the root disk (see image), and fills its volumes. The box must not be
// running. It calls op as each long step begins and waits for any other disk
// work on b.
func (r *Runner) PrepareBox(ctx context.Context, b *conf.Box, op func(string)) (img *box.Record, err error) {
	ctx, end, err := r.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	defer func() {
		if err != nil && errors.Is(context.Cause(ctx), ErrClosing) {
			err = ErrClosing
		}
	}()
	unlock, err := r.disks.locks.Lock(ctx, b.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if rt, _ := r.Running(b.Name); rt != nil {
		return nil, fmt.Errorf("%s is running", b.Name)
	}
	defer func() {
		if err != nil {
			img = nil
		}
		r.remember(b.Name, img)
	}()
	st := r.store()
	st.Op = op
	if img, err = image(ctx, st, b.Name, b.Workload, cmp.Or(b.Workload.DiskMB, defaultDiskMB)); err != nil {
		return nil, err
	}
	// The data disk follows DiskSize= unless DataSize= sets its own.
	changed, err := st.FillVolumes(ctx, img, box.Volumes(img, b.Volumes), int64(cmp.Or(b.DataMB, b.Workload.DiskMB, defaultDiskMB))<<20)
	if changed {
		err = errors.Join(err, st.SetRecord(img))
	}
	return img, errors.Join(err, st.Tidy(b.Name), ctx.Err())
}
