package box

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/sh"
)

// Reseed replaces b's root disk with a new one seeded from b.Image, as
// Seed would make it, carrying over the box's SSH host keys (see carry);
// its machine ID is the host's to write (Record.MachineID). Everything else
// the old disk held is gone from the box. The new disk is made as new and
// swapped in by renaming, so the old one is untouched until then, and it
// stays as prev until the next reseed. The box must not be running.
//
// b is marked Unfinished until the caller clears the reseed marker and saves b
// again, so a start after a crash finishes the cleanup instead of reseeding twice.
func (s Store) Reseed(ctx context.Context, b *Record, sizeBytes int64) error {
	b.Unfinished = true
	if err := s.Recover(b.Name); err != nil {
		return err
	}
	s.op(api.OpReseeding)
	root, nextVol, prev := s.volume(b.Name, Root), s.volume(b.Name, next), s.volume(b.Name, Prev)
	if err := s.seed(ctx, b, nextVol, sizeBytes); err != nil {
		s.Destroy(b.Name, next)
		return err
	}
	keys, err := readHostKeysExt4(ctx, device(root))
	if err != nil {
		s.Destroy(b.Name, next)
		return err
	}
	if len(keys) > 0 {
		Logf(ctx, "carrying the SSH host keys over to %s", nextVol)
		if err := s.mounted(ctx, b.Name, func(dirs []string) error { return writeHostKeys(dirs[0], keys) },
			mount{device(nextVol), "rw"}); err != nil {
			s.Destroy(b.Name, next)
			return err
		}
	}
	if err := s.Destroy(b.Name, Prev); err != nil {
		return err
	}
	if err := rename(root, prev); err != nil {
		return err
	}
	Logf(ctx, "replaced %s; the old disk is %s until the next reseed", root, prev)
	return rename(nextVol, root)
}

// Recover cleans up after an interrupted seed or reseed of name: it destroys
// any staged new disk, and if root was already renamed to prev before new took
// its place, renames prev back to root.
func (s Store) Recover(name string) error {
	vol := s.volume(name, next)
	if ok, err := exists(vol); err != nil {
		return err
	} else if ok {
		// Older versions stored new's record in next.json. Remove it before
		// destroying new: next.json without a new disk means new already became root.
		if err := os.Remove(filepath.Join(s.Files(name), "next.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := sh.Run("zfs", "destroy", vol); err != nil {
			return err
		}
	}
	if !s.Exists(name, Root) && s.Exists(name, Prev) {
		return rename(s.volume(name, Prev), s.volume(name, Root))
	}
	return nil
}

// ResolveID returns the ID of the image ref names now, as Seed would
// record it in Record.ImageID, without unpacking it, and ref pinned to
// that image's manifest digest, for Record.Pinned (a file ref stays as it is).
// ctx bounds the registry requests.
func ResolveID(ctx context.Context, ref string) (id, pinned string, err error) {
	defer func() { err = withoutBody(ref, err) }()
	img, err := pull(ref, crane.WithContext(ctx))
	if err != nil {
		return "", "", fmt.Errorf("pull %s: %w", ref, err)
	}
	cfg, err := img.ConfigName()
	if err != nil {
		return "", "", err
	}
	if filepath.IsAbs(ref) {
		return cfg.String(), ref, nil
	}
	r, err := name.ParseReference(ref)
	if err != nil {
		return "", "", err
	}
	digest, err := img.Digest()
	if err != nil {
		return "", "", err
	}
	return cfg.String(), r.Context().Digest(digest.String()).String(), nil
}

const (
	e2fsckTimeout  = 60 * time.Second
	debugfsTimeout = 30 * time.Second
	maxToolStderr  = 64 << 10
)

type limitBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitBuffer) Write(p []byte) (int, error) {
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

type mount struct{ dev, opts string }

func isReadOnly(opts string) bool {
	return slices.Contains(strings.Split(opts, ","), "ro")
}

// mountOpts adds ext4 safety options to opts: errors=continue overrides any
// superblock panic-on-error flag, nodev/nosuid/noexec restrict special files,
// and noload avoids kernel journal replay on read-only mounts (mounted replays
// the journal in userspace via e2fsck -p -E journal_only first).
func mountOpts(opts string) string {
	out := opts + ",errors=continue,nodev,nosuid,noexec"
	if isReadOnly(opts) {
		out += ",noload"
	}
	return out
}

// replayJournal replays an ext4 journal in userspace before reading a disk
// with debugfs or mounting it with ro,noload.
func replayJournal(ctx context.Context, dev string) error {
	tctx, cancel := context.WithTimeout(ctx, e2fsckTimeout)
	defer cancel()
	c := exec.CommandContext(tctx, "e2fsck", "-p", "-E", "journal_only", dev)
	out := &limitBuffer{max: maxToolStderr}
	c.Stdout = out
	c.Stderr = out
	if err := c.Run(); err != nil {
		if tctx.Err() != nil {
			return fmt.Errorf("e2fsck journal replay %s: %w", dev, tctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return nil
		}
		return fmt.Errorf("e2fsck journal replay %s: %w: %s", dev, err, strings.TrimSpace(out.buf.String()))
	}
	return nil
}

// mounted mounts each of ms as ext4 on a dir of its own under <dir>/tmp,
// calls fn with those dirs, and unmounts them again.
func (s Store) mounted(ctx context.Context, name string, fn func(dirs []string) error, ms ...mount) error {
	if err := os.MkdirAll(s.tmp(), 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.tmp(), name+"-")
	if err != nil {
		return err
	}
	// os.Remove, never RemoveAll: if an unmount failed, the dirs still
	// hold the disks.
	defer os.Remove(dir)
	var dirs []string
	for i, m := range ms {
		if isReadOnly(m.opts) {
			if err := replayJournal(ctx, m.dev); err != nil {
				return err
			}
		}
		d := filepath.Join(dir, strconv.Itoa(i))
		if err := os.Mkdir(d, 0o700); err != nil {
			return err
		}
		defer os.Remove(d)
		if err := sh.Run("mount", "-t", "ext4", "-o", mountOpts(m.opts), m.dev, d); err != nil {
			return err
		}
		defer sh.Run("umount", d)
		dirs = append(dirs, d)
	}
	return fn(dirs)
}

const (
	maxHostKeySize = 1 << 20
	maxHostKeys    = 64
)

type hostKey struct {
	name string
	mode fs.FileMode
	data []byte
}

type debugfsEntry struct {
	inode uint64
	mode  uint64
	name  string
	size  int64
}

// readHostKeysExt4 reads /etc/ssh/ssh_host_* regular files from an ext4
// block device in userspace via debugfs, without mounting it in the host
// kernel.
func readHostKeysExt4(ctx context.Context, dev string) ([]hostKey, error) {
	if err := replayJournal(ctx, dev); err != nil {
		return nil, err
	}
	for _, dir := range []string{"/etc", "/etc/ssh"} {
		ok, err := debugfsIsDir(ctx, dev, dir)
		if err != nil || !ok {
			return nil, err
		}
	}
	out, errMsg, err := runDebugFS(ctx, dev, "ls -p /etc/ssh", 1<<20)
	if err != nil {
		return nil, err
	}
	if errMsg != "" {
		return nil, fmt.Errorf("debugfs ls /etc/ssh on %s: %s", dev, errMsg)
	}
	entries := parseHostKeyEntries(string(out))
	var keys []hostKey
	for _, e := range entries {
		data, errMsg, err := runDebugFS(ctx, dev, fmt.Sprintf("cat <%d>", e.inode), maxHostKeySize+1)
		if err != nil {
			return nil, err
		}
		if errMsg != "" {
			return nil, fmt.Errorf("debugfs cat /etc/ssh/%s on %s: %s", e.name, dev, errMsg)
		}
		if len(data) > maxHostKeySize {
			continue
		}
		keys = append(keys, hostKey{
			name: "etc/ssh/" + e.name,
			mode: fs.FileMode(e.mode & 0o777),
			data: data,
		})
	}
	return keys, nil
}

func debugfsIsDir(ctx context.Context, dev, path string) (bool, error) {
	out, errMsg, err := runDebugFS(ctx, dev, "stat "+path, 64<<10)
	if err != nil {
		return false, err
	}
	if errMsg != "" {
		if strings.Contains(errMsg, "File not found") {
			return false, nil
		}
		return false, fmt.Errorf("debugfs stat %s on %s: %s", path, dev, errMsg)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return strings.Contains(first, "Type: directory"), nil
}

func runDebugFS(ctx context.Context, dev, command string, maxOut int64) (stdout []byte, errMsg string, err error) {
	tctx, cancel := context.WithTimeout(ctx, debugfsTimeout)
	defer cancel()
	c := exec.CommandContext(tctx, "debugfs", "-R", command, dev)
	stderr := &limitBuffer{max: maxToolStderr}
	c.Stderr = stderr
	outPipe, err := c.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := c.Start(); err != nil {
		return nil, "", err
	}
	data, readErr := io.ReadAll(io.LimitReader(outPipe, maxOut))
	if int64(len(data)) == maxOut && tctx.Err() == nil {
		_ = c.Process.Kill()
	}
	waitErr := c.Wait()
	if tctx.Err() != nil {
		return nil, "", fmt.Errorf("debugfs %s: %w", dev, tctx.Err())
	}
	if readErr != nil {
		return nil, "", readErr
	}
	if int64(len(data)) == maxOut {
		return data, "", nil
	}
	if waitErr != nil {
		return nil, "", fmt.Errorf("debugfs %s: %w: %s", dev, waitErr, strings.TrimSpace(stderr.buf.String()))
	}
	return data, stripDebugFSBanner(stderr.buf.String()), nil
}

func stripDebugFSBanner(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "debugfs ") {
		if _, rest, ok := strings.Cut(s, "\n"); ok {
			return strings.TrimSpace(rest)
		}
		return ""
	}
	return s
}

func parseHostKeyEntries(lsOut string) []debugfsEntry {
	var entries []debugfsEntry
	for line := range strings.Lines(lsOut) {
		line = strings.TrimSpace(line)
		parts := strings.Split(line, "/")
		if len(parts) != 8 || parts[0] != "" || parts[7] != "" {
			continue
		}
		name := parts[5]
		if !validHostKeyName(name) {
			continue
		}
		inode, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil || inode == 0 {
			continue
		}
		mode, err := strconv.ParseUint(parts[2], 8, 32)
		if err != nil || mode&syscall.S_IFMT != syscall.S_IFREG {
			continue
		}
		size, err := strconv.ParseInt(parts[6], 10, 64)
		if err != nil || size < 0 || size > maxHostKeySize {
			continue
		}
		entries = append(entries, debugfsEntry{
			inode: inode,
			mode:  mode,
			name:  name,
			size:  size,
		})
		if len(entries) >= maxHostKeys {
			break
		}
	}
	return entries
}

func validHostKeyName(name string) bool {
	if !strings.HasPrefix(name, "ssh_host_") || len(name) > 255 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// writeHostKeys writes keys into the tree at dst, replacing any image keys.
// dst is box content, so every path goes through os.Root.
func writeHostKeys(dst string, keys []hostKey) error {
	if len(keys) == 0 {
		return nil
	}
	to, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer to.Close()
	if err := to.MkdirAll("etc/ssh", 0o755); err != nil {
		return err
	}
	for _, k := range keys {
		if err := to.Remove(k.name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := to.WriteFile(k.name, k.data, k.mode.Perm()); err != nil {
			return err
		}
	}
	return nil
}

// hostKeys lists the SSH host keys in the tree at root.
func hostKeys(root *os.Root) ([]string, error) {
	keys, err := fs.ReadDir(root.FS(), "etc/ssh")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, k := range keys {
		if strings.HasPrefix(k.Name(), "ssh_host_") {
			names = append(names, "etc/ssh/"+k.Name())
		}
	}
	return names, err
}

// NewMachineID is a random machine ID, as systemd would make one.
func NewMachineID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
