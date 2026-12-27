package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/makethisright/cradle/internal/sh"
)

// Images is where images are kept unpacked, once per image ID, for every
// kind of workload to clone its disk from:
//
//	<dataset>/<id>        the image's ext4 filesystem, as a sparse zvol; its
//	                      property cradle:last_used is when it was last used
//	<dataset>/<id>@base   its snapshot, which workload disks are cloned from
//	<dir>/<id>.json       its Defaults
//	<dir>/<id>.lock       held while a workload is seeded from it
//
// <id> is the image ID, the digest of the image's config, without its
// "sha256:". It names one platform's image, never a multi-platform index.
//
// A clone pins its image's snapshot: ZFS won't destroy an image while
// any disk cloned from it exists, so Prune leaves those images be.
type Images struct {
	Dir     string
	Dataset string
}

// Image is what <dir>/<id>.json holds.
type Image struct {
	Defaults
	// LastUsed is only in files from before cradle:last_used.
	LastUsed time.Time `json:"last_used,omitzero"`
}

func (i Images) volume(id v1.Hash) string   { return i.Dataset + "/" + id.Hex }
func (i Images) snapshot(id v1.Hash) string { return i.volume(id) + "@base" }
func (i Images) file(id v1.Hash) string     { return filepath.Join(i.Dir, id.Hex+".json") }

// lock holds id's lock until the returned func is called, so two
// workloads seeded from a new image at once unpack it only once.
func (i Images) lock(ctx context.Context, id v1.Hash) (func(), error) {
	if err := os.MkdirAll(i.Dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(i.Dir, id.Hex+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if err == syscall.EWOULDBLOCK {
			err = ctx.Err()
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// tryLock acquires id's lock without waiting, returning locked=false if
// another process holds it (for example while unpacking or seeding).
func (i Images) tryLock(id v1.Hash) (unlock func(), locked bool, err error) {
	if err := os.MkdirAll(i.Dir, 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(filepath.Join(i.Dir, id.Hex+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, false, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return func() { f.Close() }, true, nil
	}
	f.Close()
	if err == syscall.EWOULDBLOCK {
		return nil, false, nil
	}
	return nil, false, err
}

// get returns the defaults and the zvol size of image id, unpacking img first
// if it has to. An image is complete once its snapshot exists. Without one,
// what is there is of an unpack that died, and starts over.
func (i Images) get(ctx context.Context, img v1.Image, id v1.Hash) (Defaults, int64, error) {
	vol := i.volume(id)
	if ok, err := exists(vol); err != nil {
		return Defaults{}, 0, err
	} else if ok {
		complete, err := exists(i.snapshot(id))
		if err != nil {
			return Defaults{}, 0, err
		}
		if complete {
			rec, err := i.read(id)
			if err == nil {
				size, err := volsize(vol)
				return rec.Defaults, size, err
			}
			if !errors.Is(err, os.ErrNotExist) {
				return Defaults{}, 0, err
			}
			if cloned, cerr := i.cloned(id); cerr != nil {
				return Defaults{}, 0, cerr
			} else if cloned {
				return Defaults{}, 0, fmt.Errorf("image %s has disks cloned from it, but its defaults are gone; restore them: %w", id, err)
			}
		}
		log.Printf("discarding %s, which isn't complete", vol)
		if err := discard(vol); err != nil {
			return Defaults{}, 0, err
		}
	}

	log.Printf("unpacking image %s to %s", id, vol)
	d, size, err := unpack(ctx, img, i.Dir, vol)
	if err != nil {
		return Defaults{}, 0, err
	}
	data, err := json.MarshalIndent(Image{Defaults: d}, "", "  ")
	if err != nil {
		return Defaults{}, 0, errors.Join(err, discard(vol))
	}
	// The snapshot comes last: it is what makes the image complete.
	for _, step := range []func() error{
		func() error { return WriteAtomic(i.file(id), data) },
		func() error { return i.used(id) },
		func() error { return sh.Run("zfs", "snapshot", i.snapshot(id)) },
	} {
		if err := step(); err != nil {
			return Defaults{}, 0, errors.Join(err, discard(vol))
		}
	}
	return d, size, nil
}

func (i Images) read(id v1.Hash) (*Image, error) {
	data, err := os.ReadFile(i.file(id))
	if err != nil {
		return nil, err
	}
	var rec Image
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("%s: %w", i.file(id), err)
	}
	return &rec, nil
}

// used records that a workload was just seeded from id, or, for a newly
// unpacked image, that it is there.
func (i Images) used(id v1.Hash) error {
	return sh.Run("zfs", "set", propLastUsed+"="+time.Now().UTC().Format(time.RFC3339Nano), i.volume(id))
}

// lastUsed is when used was last called for id, or the zero time if it never was.
func (i Images) lastUsed(id v1.Hash) (time.Time, error) {
	raw, err := getProp(i.volume(id), propLastUsed)
	if err != nil {
		return time.Time{}, err
	}
	if raw != "" {
		return time.Parse(time.RFC3339Nano, raw)
	}
	rec, err := i.read(id)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return rec.LastUsed, nil
}

// cloned reports whether any disk is cloned from id.
func (i Images) cloned(id v1.Hash) (bool, error) {
	clones, err := sh.Output("zfs", "get", "-H", "-o", "value", "clones", i.snapshot(id))
	return clones != "" && clones != "-", err
}

// Prune destroys each image that no workload was seeded from since
// before and that no disk is cloned from, and returns their IDs. A
// reseed's prev disk is a clone too: an image stays while one holds it.
// It skips images in use, and removes what is left of incomplete ones.
func (i Images) Prune(before time.Time) ([]string, error) {
	if ok, err := exists(i.Dataset); err != nil || !ok {
		return nil, err
	}
	out, err := sh.Output("zfs", "list", "-H", "-d", "1", "-t", "volume", "-o", "name", i.Dataset)
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(i.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	hexes := map[string]bool{}
	for _, vol := range strings.Fields(out) {
		hexes[strings.TrimPrefix(vol, i.Dataset+"/")] = true
	}
	for _, f := range files {
		hexes[strings.TrimSuffix(filepath.Base(f), ".json")] = true
	}
	var pruned []string
	for _, hex := range slices.Sorted(maps.Keys(hexes)) {
		id := v1.Hash{Algorithm: "sha256", Hex: hex}
		ok, err := i.prune(id, before)
		if err != nil {
			return pruned, err
		}
		if ok {
			pruned = append(pruned, id.String())
		}
	}
	return pruned, nil
}

// prune destroys id's image if Prune should, under its lock, so a
// workload seeded from it meanwhile has cloned it first or unpacks it
// again after.
func (i Images) prune(id v1.Hash, before time.Time) (bool, error) {
	unlock, ok, err := i.tryLock(id)
	if err != nil || !ok {
		return false, err
	}
	defer unlock()
	if ok, err := exists(i.volume(id)); err != nil {
		return false, err
	} else if !ok {
		if err := os.Remove(i.file(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return false, nil
	}
	if complete, err := exists(i.snapshot(id)); err != nil {
		return false, err
	} else if complete {
		if used, err := i.lastUsed(id); err != nil || !used.Before(before) {
			return false, err
		}
		if cloned, err := i.cloned(id); err != nil || cloned {
			return false, err
		}
	}
	if err := sh.Run("zfs", "destroy", "-r", i.volume(id)); err != nil {
		return false, err
	}
	if err := os.Remove(i.file(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	return true, nil
}

// treeSize is how big a disk the unpacked tree at dir needs.
func treeSize(dir string) (int64, error) {
	var blocks, entries int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries++
		blocks += (info.Size() + 4095) / 4096
		return nil
	})
	return treeDiskSize(blocks, entries), err
}

// treeDiskSize rounds blocks (4 KiB) + 50% slack and 16 KiB/inode (min
// 1 GiB so mkfs.ext4 uses 4 KiB blocks) up to a whole MiB.
func treeDiskSize(blocks, entries int64) int64 {
	size := max(1<<30, blocks*4096*3/2+256<<20, entries*16<<10*5/4)
	return (size + 1<<20 - 1) &^ (1<<20 - 1)
}
