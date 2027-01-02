package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/render"
)

// Defaults for what a file leaves out.
const (
	defaultCPUs     = 1
	defaultMemoryMB = conf.DefaultMemoryMB
	defaultDiskMB   = 50 << 10
)

// box runs b: its disks, which the daemon prepares, its port on the network,
// then the VM, in the foreground.
func (r *Runner) box(ctx context.Context, c *conf.Config, b *conf.Box, sup *supervisor) error {
	if err := r.Runtime.Available(); err != nil {
		return fmt.Errorf("can't run VMs here: %w", err)
	}
	img, err := r.Prepare(ctx, b.Name, sup.op)
	if err != nil || ctx.Err() != nil {
		return stopped(ctx, err)
	}
	n := c.Networks[b.Network]
	m := machine(r.bare(b.Name), b.Workload, img)
	if vols := img.Kept; len(vols) > 0 {
		m.Data, m.Init.Volumes = r.store().DataPath(b.Name), vols
	}
	m.Addr = driver.Addr{IP: b.Address, Prefix: n.Prefix().Bits()}
	if !n.Sealed() {
		// The router's resolver listens on the router's address.
		m.Addr.Gateway, m.Init.DNS = n.Router(), n.Router().String()
	}
	m.Init.Network = render.Networkd(c, b)
	m.Tap = render.Port(b)
	m.MAC = render.MAC(b.Address) // the bridge only passes this one
	return r.run(ctx, m, render.Box(c, b), sup)
}

// stopped returns err when box preparation fails, or nil if ctx was cancelled by a stop.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	if err != nil {
		log.Printf("stopped while preparing disks: %v", err)
	}
	return nil
}

// run brings up plan, starts m, and waits until it exits or ctx ends.
func (r *Runner) run(ctx context.Context, m *driver.Machine, plan render.Plan, sup *supervisor) error {
	sup.op(api.OpBooting)
	if err := r.up(conf.KindBox, m.Name, plan); err != nil {
		return err
	}
	if err := os.MkdirAll(m.RunDir, 0o700); err != nil {
		return err
	}
	if err := syscall.Mkfifo(m.ConsoleIn, 0o600); err != nil {
		return err
	}
	var from int64 // where this run's console output starts
	if fi, err := os.Stat(m.ConsoleLog); err == nil {
		from = fi.Size()
	}
	if ctx.Err() != nil {
		return nil // stopped meanwhile
	}
	log.Printf("starting %s", m.Name)
	if err := r.Runtime.Start(m); err != nil {
		return fmt.Errorf("start %s: %w\n%s", m.Name, err, consoleSince(m.ConsoleLog, from))
	}
	sup.set(api.Running, "")
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("stopping %s", m.Name)
			sup.set(api.Stopping, api.OpShutdown)
			return r.Runtime.Stop(m)
		case <-tick.C:
			if !r.Runtime.Running(m) {
				log.Printf("%s exited", m.Name)
				return nil
			}
		}
	}
}

// cleanup removes box name's run dir. A run leaves only files there, so
// it never descends: versions that ran boxes in containers mounted their
// disks in it, and RemoveAll would empty a disk that is still mounted.
func (r *Runner) cleanup(name string) error {
	dir := r.store().RunDir(name)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Remove(dir)
}

// store is where the boxes' disks, run dirs and logs live.
func (r *Runner) store() box.Store {
	return box.Store{Dir: r.State, Dataset: r.Dataset + "/boxes",
		Images: box.Images{Dir: filepath.Join(r.State, "images"), Dataset: r.Dataset + "/images", Locks: &r.imageLocks, Slots: r.Unpacks}}
}

// DestroyDisks destroys the disks and files of box name, which must not run,
// if it has any.
func (r *Runner) DestroyDisks(name string) error {
	unlock, err := r.lock(context.Background(), name)
	if err != nil {
		return err
	}
	defer unlock()
	st := r.store()
	if ok, err := st.HasDataset(name); err != nil || !ok {
		return err
	}
	return st.DestroyAll(name)
}

// PruneImages destroys the images no box needs (see box.Images.Prune).
func (r *Runner) PruneImages(before time.Time) ([]string, error) {
	return r.store().Images.Prune(before)
}

// bare is box name's machine with only its paths filled in.
func (r *Runner) bare(name string) *driver.Machine {
	st := r.store()
	return &driver.Machine{
		Name: name, Disk: st.DiskPath(name), RunDir: st.RunDir(name),
		ConsoleLog: st.ConsoleLog(name), ConsoleIn: st.ConsoleIn(name),
	}
}

// image returns what box name's image says to run, seeding its disk
// on first start, reseeding it if needed (see reseedWhy), and growing it
// to diskMB.
func image(ctx context.Context, st box.Store, name string, w conf.Workload, diskMB int) (*box.Record, error) {
	for _, d := range []string{"tmp", "run", "logs"} {
		if err := os.MkdirAll(filepath.Join(st.Dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	size := int64(diskMB) << 20
	b, err := openDisk(st, name)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return seed(ctx, st, name, w, size)
	}
	if err := finishReseed(st, b); err != nil {
		return nil, err
	}
	why, pinned, err := reseedWhy(ctx, st, name, w, b)
	if err != nil || why == "" {
		return b, errors.Join(err, st.Grow(name, size))
	}
	box.Logf(ctx, "reseeding %s: %s", name, why)
	next := &box.Record{Name: name, Image: w.Image, Pinned: pinned, MachineID: b.MachineID, Kept: b.Kept, FillFrom: box.Prev}
	if err := st.Reseed(ctx, next, size); err != nil {
		if pinned == "" || ctx.Err() != nil {
			return nil, err
		}
		if cur, cerr := openDisk(st, name); cerr != nil || cur == nil || cur.Unfinished {
			return nil, errors.Join(err, cerr) // the disk was replaced: the next start finishes the reseed
		}
		box.Logf(ctx, "reseeding %s failed, starting it on %s as it is: %v", name, b.ImageID, err)
		return b, st.Grow(name, size)
	}
	return next, finishReseed(st, next)
}

// seed creates box name's first disk, reusing any machine ID left by an
// interrupted start.
func seed(ctx context.Context, st box.Store, name string, w conf.Workload, size int64) (*box.Record, error) {
	if w.Image == "" {
		return nil, fmt.Errorf("no disk yet and no Image= to seed one from")
	}
	id, err := st.MachineID(name)
	if err != nil {
		return nil, err
	}
	b := &box.Record{Name: name, Image: w.Image, MachineID: cmp.Or(id, box.NewMachineID())}
	return b, st.Seed(ctx, b, size)
}

// openDisk returns box name's root disk record, or nil if the box has no disk
// yet. It first recovers from any interrupted seed or reseed.
func openDisk(st box.Store, name string) (*box.Record, error) {
	if err := st.Mount(name); err != nil {
		return nil, err
	}
	if err := st.Recover(name); err != nil {
		return nil, err
	}
	if ok, err := st.HasDisk(name, box.Root); err != nil {
		return nil, err
	} else if !ok {
		return nil, neverSeeded(st, name)
	}
	if b, err := st.GetRecord(name); b != nil || err != nil {
		return b, err
	}
	return migrate(st, name)
}

// neverSeeded fails if box name has no root disk but still has state from an
// earlier one.
func neverSeeded(st box.Store, name string) error {
	if ok, err := st.HasDisk(name, box.Data); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%s has a data disk, but its root disk is gone; restore it, or destroy the data disk to start over", name)
	}
	if _, err := os.Stat(st.ImagePath(name)); err == nil {
		return fmt.Errorf("%s exists, but the root disk of %s is gone; restore it, or remove the file to start over", st.ImagePath(name), name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// migrate backfills cradle:record on box name's root disk from a legacy
// image.json (or a hand-copied disk). If next.json is present without a new
// disk, an older version crashed after swapping disks and next.json holds the
// active record.
func migrate(st box.Store, name string) (*box.Record, error) {
	b, err := box.LoadRecord(nextPath(st, name))
	if err == nil {
		b.Unfinished = true
	} else if errors.Is(err, os.ErrNotExist) {
		b, err = box.LoadRecord(st.ImagePath(name))
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s exists but %s doesn't; destroy the zvol to reseed it, or restore the file", st.DiskPath(name), st.ImagePath(name))
	}
	if err != nil {
		return nil, err
	}
	b.Name = name // the file may be another box's, copied by hand
	if err := st.SetRecord(b); err != nil {
		return nil, err
	}
	for _, old := range []string{nextPath(st, name), filepath.Join(st.Files(name), "prev.json")} {
		if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return b, nil
}

// finishReseed removes the reseed marker for b's disk and clears Unfinished.
// It is idempotent if interrupted.
func finishReseed(st box.Store, b *box.Record) error {
	if !b.Unfinished {
		return nil
	}
	if err := os.Remove(reseedPath(st, b.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b.Unfinished = false
	return st.SetRecord(b)
}

// reseedWhy says why name's disk, seeded as b says, should be seeded
// again from w.Image, or "" if it shouldn't:
//
//   - w.Image names another image than the disk came from, unless Root=
//     says keep, or the disk's image does (Defaults.KeepRoot) and Root=
//     doesn't say replace.
//   - w.Image is the same name, but now resolves to another image (see
//     moved), unless the disk is kept as above. pinned is then w.Image
//     pinned to that image, for the reseed to pull.
//   - `cradle box reseed` asked for it (see MarkReseed): if the name now
//     resolves to another image, or always with --force. Unlike a start,
//     it waits for the registry, fails if it can't reach it, and
//     overrides keep.
//
// While b.FillFrom is set, only `cradle box reseed --force --destructive` does:
// another reseed would destroy the disk the volumes still fill from.
func reseedWhy(ctx context.Context, st box.Store, name string, w conf.Workload, b *box.Record) (why, pinned string, err error) {
	if w.Image == "" {
		return "", "", nil // nothing to seed from: the disk stays
	}
	asked, err := os.ReadFile(reseedPath(st, name))
	mark := strings.TrimSpace(string(asked))
	switch {
	case mark == "destructive" || mark == "force" && b.FillFrom == "":
		return "cradle box reseed --force", "", nil
	case b.FillFrom != "":
		box.Logf(ctx, "not checking whether to reseed %s: its previous disk still holds data not yet copied to its volumes", name)
		return "", "", nil
	case err == nil:
		id, _, err := resolveID(ctx, w.Image)
		if err != nil {
			return "", "", err
		}
		if id == b.ImageID {
			box.Logf(ctx, "%s still resolves to %s; not reseeding %s", w.Image, id, name)
			return "", "", os.Remove(reseedPath(st, name))
		}
		return fmt.Sprintf("cradle box reseed: %s now resolves to %s", w.Image, id), "", nil
	case !errors.Is(err, os.ErrNotExist):
		return "", "", err
	}
	if b.Image == "" {
		return "", "", nil
	}
	keep := w.Root == "keep" || w.Root == "" && b.KeepRoot
	switch {
	case w.Image != b.Image && keep:
		reason := "its image says cyac.nullvoid.space/root=keep"
		if w.Root == "keep" {
			reason = "Root=keep"
		}
		box.Logf(ctx, "Image= changed from %s to %s, but %s keeps its disk (%s); `cradle box reseed --force %s` replaces it",
			b.Image, w.Image, name, reason, name)
		return "", "", nil
	case w.Image != b.Image:
		return fmt.Sprintf("Image= changed from %s to %s", b.Image, w.Image), "", nil
	case keep:
		return "", "", nil
	}
	why, pinned = moved(ctx, w.Image, b.ImageID)
	return why, pinned, nil
}

// resolveTimeout bounds how long a start waits for the registry to say
// what a tag points to now.
const resolveTimeout = 5 * time.Second

// resolveID is box.ResolveID, swapped out in tests.
var resolveID = box.ResolveID

// moved says why a disk seeded from image id should be seeded again
// because ref now resolves to another image, and ref pinned to that
// image; or "", "" if it doesn't, or
// can't be told within resolveTimeout: then the start goes on with the
// disk it has, as it would offline. The resolve runs on its own, because
// a credential helper it runs doesn't see ctx; one that hangs is left
// behind.
func moved(ctx context.Context, ref, id string) (why, pinned string) {
	if id == "" {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	type result struct {
		id, pinned string
		err        error
	}
	done := make(chan result, 1)
	go func() {
		id, pinned, err := resolveID(ctx, ref)
		done <- result{id, pinned, err}
	}()
	var now string
	var err error
	select {
	case r := <-done:
		now, pinned, err = r.id, r.pinned, r.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		box.Logf(ctx, "can't tell what %s points to now, starting on %s: %v", ref, id, err)
		return "", ""
	}
	if now == id {
		return "", ""
	}
	return fmt.Sprintf("%s now resolves to %s", ref, now), pinned
}

// MarkReseed asks for the box's disk to be seeded again on its next
// start (see reseedWhy).
func (r *Runner) MarkReseed(name string, req api.Reseed) error {
	if req.Destructive && !req.Force {
		return errors.New("--destructive requires --force")
	}
	return r.edit(name, func(st box.Store, b *box.Record) error {
		mark := ""
		switch {
		case req.Destructive:
			mark = "destructive"
		case b.FillFrom != "":
			return fmt.Errorf("the old disk of %s still holds data not yet copied to its volumes; `cradle box reseed --force --destructive %s` discards it", name, name)
		case req.Force:
			mark = "force"
		}
		return box.WriteAtomic(reseedPath(st, name), []byte(mark))
	})
}

// saveCopy writes b to its image.json.
func saveCopy(st box.Store, b *box.Record) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return box.WriteAtomic(st.ImagePath(b.Name), data)
}

func reseedPath(st box.Store, name string) string { return filepath.Join(st.Files(name), "reseed") }
func nextPath(st box.Store, name string) string   { return filepath.Join(st.Files(name), "next.json") }

// machine fills in m, a bare machine, for the runtime: the image's
// defaults with the file's settings on top.
func machine(m *driver.Machine, w conf.Workload, img *box.Record) *driver.Machine {
	init := agent.Config{
		Hostname: conf.NameOf(m.Name), MachineID: img.MachineID, Mode: img.Mode,
		Args: img.Init, Env: append(img.Env, w.Env...),
		Cwd: cmp.Or(w.WorkDir, img.Cwd), User: cmp.Or(w.User, img.RunAs),
	}
	if len(w.Exec) > 0 {
		init.Args, init.Mode = w.Exec, box.ModeFor(w.Exec)
	}
	m.Init, m.CPUs, m.MemMiB = init, cmp.Or(w.CPUs, defaultCPUs), cmp.Or(w.MemoryMB, defaultMemoryMB)
	return m
}

// consoleSince is the last 2 KiB the console logged after offset from:
// usually why a runtime failed to start.
func consoleSince(path string, from int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	from = min(max(from, fi.Size()-2048), fi.Size())
	buf := make([]byte, fi.Size()-from)
	n, _ := f.ReadAt(buf, from)
	return buf[:n]
}
