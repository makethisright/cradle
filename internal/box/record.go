package box

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/makethisright/cradle/internal/sh"
)

const (
	propRecord   = "cradle:record"
	propLastUsed = "cradle:last_used"

	// maxPropLen is OpenZFS's ZAP_MAXVALUELEN without the trailing NUL.
	maxPropLen = 8191
)

// diskState is what cradle:record holds: the part of a Record that has to
// change together with the disk. The rest is in files next to the disks.
type diskState struct {
	Image   string `json:"image,omitempty"`
	ImageID string `json:"image_id,omitempty"`
	// Defaults is the SHA-256 of the disk's defaults file.
	Defaults   string   `json:"defaults"`
	Kept       []string `json:"kept_volumes,omitempty"`
	FillFrom   string   `json:"fill_from,omitempty"`
	Unfinished bool     `json:"unfinished,omitempty"`
}

func (s Store) defaultsPath(name, sum string) string {
	return filepath.Join(s.Files(name), "defaults-"+sum+".json")
}

func (s Store) machineIDPath(name string) string { return filepath.Join(s.Files(name), "machine-id") }

// ImagePath is name's image.json.
func (s Store) ImagePath(name string) string { return filepath.Join(s.Files(name), "image.json") }

func sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// encode splits b into its cradle:record and its defaults file. It fails if
// ZFS can't hold the property.
func encode(b *Record) (prop string, defaults []byte, err error) {
	if defaults, err = json.Marshal(b.Defaults); err != nil {
		return "", nil, err
	}
	data, err := json.Marshal(diskState{
		Image: b.Image, ImageID: b.ImageID, Defaults: sum(defaults),
		Kept: b.Kept, FillFrom: b.FillFrom, Unfinished: b.Unfinished,
	})
	if err != nil {
		return "", nil, err
	}
	if len(data) > maxPropLen {
		return "", nil, fmt.Errorf("the image name and volume paths of %s take %d bytes, over the %d of a ZFS property", b.Name, len(data), maxPropLen)
	}
	return string(data), defaults, nil
}

// writeFiles writes the files that b's cradle:record needs, and returns the
// property. The files come first, so a crash can't leave a disk without them.
func (s Store) writeFiles(b *Record) (prop string, err error) {
	prop, defaults, err := encode(b)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.Files(b.Name), 0o700); err != nil {
		return "", err
	}
	if err := WriteAtomic(s.defaultsPath(b.Name, sum(defaults)), defaults); err != nil {
		return "", err
	}
	if b.MachineID == "" {
		if err := os.Remove(s.machineIDPath(b.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return prop, nil
	}
	return prop, WriteAtomic(s.machineIDPath(b.Name), []byte(b.MachineID))
}

// SetRecord makes b the record of its root disk.
func (s Store) SetRecord(b *Record) error {
	prop, err := s.writeFiles(b)
	if err != nil {
		return err
	}
	return sh.Run("zfs", "set", propRecord+"="+prop, s.volume(b.Name, Root))
}

// GetRecord returns the record of name's root disk, or nil if the disk has none.
func (s Store) GetRecord(name string) (*Record, error) {
	st, err := s.state(name, Root)
	if st == nil || err != nil {
		return nil, err
	}
	d, err := s.readDefaults(name, st.Defaults)
	if err != nil {
		return nil, err
	}
	id, err := s.MachineID(name)
	if err != nil {
		return nil, err
	}
	return &Record{
		Name: name, Image: st.Image, ImageID: st.ImageID, MachineID: id, Defaults: d,
		Kept: st.Kept, FillFrom: st.FillFrom, Unfinished: st.Unfinished,
	}, nil
}

// state returns the cradle:record of disk of name, or nil if it has none.
func (s Store) state(name, disk string) (*diskState, error) {
	vol := s.volume(name, disk)
	raw, err := getProp(vol, propRecord)
	if raw == "" || err != nil {
		return nil, err
	}
	var st diskState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, fmt.Errorf("%s of %s: %w", propRecord, vol, err)
	}
	return &st, nil
}

// readDefaults returns the defaults whose file has the SHA-256 want. If the
// file is gone or damaged, it restores it from an image.json with the same.
func (s Store) readDefaults(name, want string) (d Defaults, err error) {
	path := s.defaultsPath(name, want)
	data, err := os.ReadFile(path)
	if err == nil && sum(data) == want {
		return d, json.Unmarshal(data, &d)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return d, err
	}
	if b, err := LoadRecord(s.ImagePath(name)); err == nil {
		if data, err := json.Marshal(b.Defaults); err == nil && sum(data) == want {
			return b.Defaults, WriteAtomic(path, data)
		}
	}
	return d, fmt.Errorf("%s is missing or damaged; restore it to start %s", path, name)
}

// MachineID returns the machine ID kept for name, or "" if there is none.
func (s Store) MachineID(name string) (string, error) {
	data, err := os.ReadFile(s.machineIDPath(name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}

// Tidy removes the defaults files that neither the root disk of name nor the
// one before it uses.
func (s Store) Tidy(name string) error {
	files, err := filepath.Glob(s.defaultsPath(name, "*"))
	if err != nil || len(files) < 2 {
		return err
	}
	used := map[string]bool{}
	for _, disk := range []string{Root, Prev} {
		if ok, err := s.HasDisk(name, disk); err != nil {
			return err
		} else if !ok {
			continue
		}
		st, err := s.state(name, disk)
		if err != nil {
			return err
		}
		if st != nil {
			used[s.defaultsPath(name, st.Defaults)] = true
		}
	}
	for _, f := range files {
		if !used[f] {
			if err := os.Remove(f); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadRecord reads a whole Record from path, such as an image.json.
func LoadRecord(path string) (*Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b Record
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &b, nil
}

// getProp returns user property prop as it is set on ds itself, or "". What
// ds inherits or came with from zfs receive doesn't count.
func getProp(ds, prop string) (string, error) {
	out, err := sh.Output("zfs", "get", "-H", "-s", "local", "-o", "value", prop, ds)
	if out == "-" {
		out = ""
	}
	return out, err
}

// WriteAtomic replaces path with data, on disk once it returns. The temporary
// file is made anew, so a symlink left in its place, as an imported dataset
// might hold, is never followed.
func WriteAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
