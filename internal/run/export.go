package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
)

// Export is a box's dataset, snapshotted for sending.
type Export struct {
	st    box.Store
	name  string
	Snap  string
	disks []string
}

// ExportBox snapshots box name's dataset (its disks, image record and
// reseed state) for sending. Close destroys the snapshot.
func (r *Runner) ExportBox(name string) (*Export, error) {
	var e *Export
	err := r.edit(name, func(st box.Store, b *box.Record) error {
		// zfs send leaves out the properties, so an import reads image.json.
		if err := saveCopy(st, b); err != nil {
			return err
		}
		snap := "cradle-export-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		disks, err := st.Snapshot(name, snap)
		e = &Export{st: st, name: name, Snap: snap, disks: disks}
		return err
	})
	if err != nil {
		return nil, err
	}
	return e, nil
}

// Each calls fn with each stream of the export, in the order ImportBox
// takes them: "box" for the dataset's own files, then "disk/<disk>".
func (e *Export) Each(fn func(stream string, r io.Reader) error) error {
	for _, d := range e.disks {
		name := "box"
		if d != "" {
			name = "disk/" + d
		}
		if err := e.st.Send(e.name, d, e.Snap, func(r io.Reader) error { return fn(name, r) }); err != nil {
			return err
		}
	}
	return nil
}

func (e *Export) Close() error { return e.st.DropSnapshot(e.name, e.Snap) }

// Identity is what an imported box keeps of the box it was exported as.
type Identity struct {
	// From is the box's full name where it was exported.
	From string
	// NewMachineID gives it a machine ID of its own.
	NewMachineID bool
	// NewHostKeys has it make new SSH host keys on its next boot.
	NewHostKeys bool
}

// Import receives a box's dataset into a temporary staging name and renames it
// into place on Finish, so Abort never destroys an existing dataset of name.
type Import struct {
	run       *Runner
	st        box.Store
	name      string
	stage     string
	created   bool
	committed bool
}

func (r *Runner) ImportBox(name string) (*Import, error) {
	st := r.store()
	if ok, err := st.HasDataset(name); err != nil {
		return nil, err
	} else if ok {
		return nil, fmt.Errorf("%s already has a dataset", name)
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	return &Import{run: r, st: st, name: name, stage: name + ".import-" + hex.EncodeToString(b[:])}, nil
}

// Receive takes one of the streams Export.Each gave.
func (i *Import) Receive(stream string, r io.Reader) error {
	switch disk, ok := strings.CutPrefix(stream, "disk/"); {
	case stream == "box" && !i.created:
		i.created = true // even a failed receive may have made some
		return i.st.Receive(i.stage, "", r)
	case ok && i.created:
		return i.st.Receive(i.stage, disk, r)
	}
	return fmt.Errorf("unexpected stream %s", stream)
}

// Finish drops the snapshot the streams were sent from and makes the
// box name's: its image record takes the name, and as id says, a new
// machine ID and new host keys. Its hostname follows the new name if it
// still had the old one.
func (i *Import) Finish(snap string, id Identity) error {
	if !i.created {
		return fmt.Errorf("the export has no dataset for %s", i.name)
	}
	unlock, err := i.run.lock(context.Background(), i.name)
	if err != nil {
		return err
	}
	defer unlock()
	st, stage, name := i.st, i.stage, i.name
	if err := st.DropSnapshot(stage, snap); err != nil {
		return err
	}
	if err := st.Mount(stage); err != nil {
		return err
	}
	// The dataset came from elsewhere: the host later writes and reads
	// its files as root, so none may be a link or anything but a file.
	entries, err := os.ReadDir(st.Files(stage))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return fmt.Errorf("the export's %s isn't a regular file", e.Name())
		}
		if e.Name() == filepath.Base(nextPath(st, stage)) {
			return errors.New("the box was exported during a reseed; start it and export it again")
		}
	}
	if !st.Exists(stage, box.Root) {
		return fmt.Errorf("the export has no root disk for %s", name)
	}
	b, err := box.LoadRecord(st.ImagePath(stage))
	if err != nil {
		return err
	}
	b.Unfinished = false
	if b.FillFrom != box.Prev || !st.Exists(stage, box.Prev) {
		b.FillFrom = ""
	}
	if id.NewMachineID {
		b.MachineID = box.NewMachineID()
	}
	// diskState omits Name, so set cradle:record and its files on stage before
	// renaming; image.json carries the final box name.
	b.Name = stage
	if err := st.SetRecord(b); err != nil {
		return err
	}
	b.Name = name
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	if err := box.WriteAtomic(st.ImagePath(stage), data); err != nil {
		return err
	}
	oldHost := conf.NameOf(id.From)
	if oldHost == conf.NameOf(name) {
		oldHost = ""
	}
	if id.NewHostKeys || oldHost != "" {
		if err := st.Reidentify(stage, oldHost, id.NewHostKeys); err != nil {
			return err
		}
	}
	if err := st.RenameDataset(stage, name); err != nil {
		if ok, _ := st.HasDataset(stage); !ok {
			i.committed = true
		}
		return err
	}
	i.committed = true
	return nil
}

// Abort destroys what the import made, if anything.
func (i *Import) Abort() error {
	if !i.created {
		return nil
	}
	target := i.stage
	if i.committed {
		target = i.name
	}
	return i.run.DestroyDisks(target)
}
