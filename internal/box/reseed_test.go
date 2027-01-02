package box

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestMountOpts(t *testing.T) {
	if got, want := mountOpts("ro"), "ro,errors=continue,nodev,nosuid,noexec,noload"; got != want {
		t.Errorf("ro: got %q, want %q", got, want)
	}
	if got, want := mountOpts("rw"), "rw,errors=continue,nodev,nosuid,noexec"; got != want {
		t.Errorf("rw: got %q, want %q", got, want)
	}
}

func TestMountedArgs(t *testing.T) {
	bin := t.TempDir()
	logPath := filepath.Join(bin, "mount.log")
	e2fsckLog := filepath.Join(bin, "e2fsck.log")
	writeFile(t, filepath.Join(bin, "mount"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+logPath+"\n", 0o755)
	writeFile(t, filepath.Join(bin, "umount"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(bin, "e2fsck"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+e2fsckLog+"\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	s := Store{Dir: t.TempDir()}
	err := s.mounted(t.Context(), "box", func(dirs []string) error {
		if len(dirs) != 2 {
			t.Fatalf("got %d dirs, want 2", len(dirs))
		}
		return nil
	}, mount{"/dev/zvol/old", "ro"}, mount{"/dev/zvol/new", "rw"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d mount calls, want 2: %q", len(lines), string(raw))
	}
	if !strings.HasPrefix(lines[0], "-t ext4 -o ro,errors=continue,nodev,nosuid,noexec,noload /dev/zvol/old ") {
		t.Errorf("first mount: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "-t ext4 -o rw,errors=continue,nodev,nosuid,noexec /dev/zvol/new ") {
		t.Errorf("second mount: %q", lines[1])
	}
	fsckRaw, err := os.ReadFile(e2fsckLog)
	if err != nil {
		t.Fatal(err)
	}
	fsckLines := strings.Split(strings.TrimSpace(string(fsckRaw)), "\n")
	if !slices.Equal(fsckLines, []string{"-p -E journal_only /dev/zvol/old"}) {
		t.Errorf("e2fsck calls: got %q, want [-p -E journal_only /dev/zvol/old]", fsckLines)
	}
}

func TestReplayJournalExitCodes(t *testing.T) {
	for _, tc := range []struct {
		code    int
		wantErr bool
	}{
		{0, false},
		{1, false},
		{4, true},
	} {
		bin := t.TempDir()
		writeFile(t, filepath.Join(bin, "e2fsck"), "#!/bin/sh\nexit "+strconv.Itoa(tc.code)+"\n", 0o755)
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
		err := replayJournal(t.Context(), "/dev/fake")
		if (err != nil) != tc.wantErr {
			t.Errorf("exit %d: err=%v, wantErr=%v", tc.code, err, tc.wantErr)
		}
	}

	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "e2fsck"), "#!/bin/sh\nsleep 10\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := replayJournal(ctx, "/dev/fake"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled context: got %v, want context.Canceled", err)
	}
}

func TestParseHostKeyEntries(t *testing.T) {
	lsOut := strings.Join([]string{
		"/13/040755/0/0/.//",
		"/12/040755/0/0/..//",
		"/14/100600/0/0/ssh_host_ed25519_key/42/",
		"/15/100644/0/0/ssh_host_ed25519_key.pub/80/",
		"/16/120777/0/0/ssh_host_rsa_key/11/",  // symlink
		"/17/100644/0/0/sshd_config/100/",      // not a host key
		"/18/100600/0/0/ssh_host_big/2000000/", // oversized
		"/19/100600/0/0/ssh_host_bad name/10/", // space in name
		"/20/040755/0/0/ssh_host_dir//",        // directory
	}, "\n")
	got := parseHostKeyEntries(lsOut)
	want := []debugfsEntry{
		{inode: 14, mode: 0o100600, name: "ssh_host_ed25519_key", size: 42},
		{inode: 15, mode: 0o100644, name: "ssh_host_ed25519_key.pub", size: 80},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestWriteHostKeys(t *testing.T) {
	dst := t.TempDir()
	writeFile(t, filepath.Join(dst, "etc/machine-id"), "", 0o444)
	writeFile(t, filepath.Join(dst, "etc/passwd"), "new users", 0o644)
	writeFile(t, filepath.Join(dst, "etc/ssh/ssh_host_ed25519_key"), "image-key", 0o600)

	keys := []hostKey{
		{name: "etc/ssh/ssh_host_ed25519_key", mode: 0o600, data: []byte("secret")},
		{name: "etc/ssh/ssh_host_ed25519_key.pub", mode: 0o644, data: []byte("pub")},
	}
	if err := writeHostKeys(dst, keys); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"etc/machine-id":                   "",
		"etc/passwd":                       "new users",
		"etc/ssh/ssh_host_ed25519_key":     "secret",
		"etc/ssh/ssh_host_ed25519_key.pub": "pub",
	} {
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(got) != want {
			t.Errorf("%s: got %q (%v), want %q", name, got, err, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(dst, "etc/ssh/ssh_host_ed25519_key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key mode: %v, %v", fi.Mode(), err)
	}
}

func TestReadHostKeysExt4(t *testing.T) {
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("mkfs.ext4 not on PATH")
	}
	if _, err := exec.LookPath("debugfs"); err != nil {
		t.Skip("debugfs not on PATH")
	}
	if _, err := exec.LookPath("e2fsck"); err != nil {
		t.Skip("e2fsck not on PATH")
	}

	makeExt4 := func(t *testing.T, tree string) string {
		t.Helper()
		img := filepath.Join(t.TempDir(), "disk.ext4")
		f, err := os.Create(img)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(2 << 20); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-d", tree, img).CombinedOutput(); err != nil {
			t.Fatalf("mkfs.ext4: %v: %s", err, out)
		}
		return img
	}

	t.Run("carries regular host keys only", func(t *testing.T) {
		src, dst := t.TempDir(), t.TempDir()
		writeFile(t, filepath.Join(src, "etc/machine-id"), "old-id\n", 0o444)
		writeFile(t, filepath.Join(src, "etc/ssh/ssh_host_ed25519_key"), "secret", 0o600)
		writeFile(t, filepath.Join(src, "etc/ssh/sshd_config"), "from the old image", 0o644)
		writeFile(t, filepath.Join(src, "etc/passwd"), "old users", 0o644)
		if err := os.Symlink("/etc/shadow", filepath.Join(src, "etc/ssh/ssh_host_rsa_key")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dst, "etc/machine-id"), "", 0o444)
		writeFile(t, filepath.Join(dst, "etc/passwd"), "new users", 0o644)

		keys, err := readHostKeysExt4(t.Context(), makeExt4(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if err := writeHostKeys(dst, keys); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{
			"etc/machine-id":               "",
			"etc/ssh/ssh_host_ed25519_key": "secret",
			"etc/passwd":                   "new users",
		} {
			got, err := os.ReadFile(filepath.Join(dst, name))
			if err != nil || string(got) != want {
				t.Errorf("%s: got %q (%v), want %q", name, got, err, want)
			}
		}
		for _, name := range []string{"etc/ssh/sshd_config", "etc/ssh/ssh_host_rsa_key"} {
			if _, err := os.Lstat(filepath.Join(dst, name)); err == nil {
				t.Errorf("%s was carried over", name)
			}
		}
		if fi, err := os.Stat(filepath.Join(dst, "etc/ssh/ssh_host_ed25519_key")); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("key mode: %v, %v", fi.Mode(), err)
		}
	})

	t.Run("missing or symlinked etc/ssh", func(t *testing.T) {
		empty := t.TempDir()
		keys, err := readHostKeysExt4(t.Context(), makeExt4(t, empty))
		if err != nil || len(keys) != 0 {
			t.Errorf("empty: got %d keys, %v", len(keys), err)
		}

		sym := t.TempDir()
		writeFile(t, filepath.Join(sym, "real/ssh_host_ed25519_key"), "secret", 0o600)
		os.MkdirAll(filepath.Join(sym, "etc"), 0o755)
		if err := os.Symlink("/real", filepath.Join(sym, "etc/ssh")); err != nil {
			t.Fatal(err)
		}
		keys, err = readHostKeysExt4(t.Context(), makeExt4(t, sym))
		if err != nil || len(keys) != 0 {
			t.Errorf("symlinked etc/ssh: got %d keys, %v", len(keys), err)
		}

		spoof := t.TempDir()
		os.MkdirAll(filepath.Join(spoof, "etc"), 0o755)
		if err := os.Symlink("Type: directory", filepath.Join(spoof, "etc/ssh")); err != nil {
			t.Fatal(err)
		}
		keys, err = readHostKeysExt4(t.Context(), makeExt4(t, spoof))
		if err != nil || len(keys) != 0 {
			t.Errorf("spoofed symlink etc/ssh: got %d keys, %v", len(keys), err)
		}
	})

	t.Run("replays unreplayed journal", func(t *testing.T) {
		const blockSize = 1024
		const jbd2Magic = 0xc03b3998

		dir := t.TempDir()
		empty := filepath.Join(dir, "empty")
		if err := os.Mkdir(empty, 0o755); err != nil {
			t.Fatal(err)
		}
		imgA := filepath.Join(dir, "a.ext4")
		f, err := os.Create(imgA)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(2 << 20); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()
		if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-b", strconv.Itoa(blockSize), "-O", "^metadata_csum", "-d", empty, imgA).CombinedOutput(); err != nil {
			t.Fatalf("mkfs.ext4: %v: %s", err, out)
		}

		before, err := os.ReadFile(imgA)
		if err != nil {
			t.Fatal(err)
		}
		imgB := filepath.Join(dir, "b.ext4")
		if err := os.WriteFile(imgB, before, 0o600); err != nil {
			t.Fatal(err)
		}
		keyFile := filepath.Join(dir, "key")
		writeFile(t, keyFile, "journal-secret", 0o600)

		cmd := exec.Command("debugfs", "-w", imgB)
		cmd.Stdin = strings.NewReader("mkdir /etc\nmkdir /etc/ssh\nwrite " + keyFile + " /etc/ssh/ssh_host_ed25519_key\nset_inode_field /etc/ssh/ssh_host_ed25519_key mode 0100600\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("debugfs -w: %v: %s", err, out)
		}
		after, err := os.ReadFile(imgB)
		if err != nil {
			t.Fatal(err)
		}

		jbOut, err := exec.Command("debugfs", "-R", "blocks <8>", imgA).Output()
		if err != nil {
			t.Fatalf("debugfs blocks <8>: %v", err)
		}
		var jblocks []int
		jblockSet := map[int]bool{}
		for _, tok := range strings.Fields(string(jbOut)) {
			blk, err := strconv.Atoi(tok)
			if err != nil {
				t.Fatalf("journal block %q: %v", tok, err)
			}
			jblocks = append(jblocks, blk)
			jblockSet[blk] = true
		}

		var changed []int
		for blk := range len(before) / blockSize {
			if jblockSet[blk] {
				continue
			}
			s, e := blk*blockSize, (blk+1)*blockSize
			if !bytes.Equal(before[s:e], after[s:e]) {
				changed = append(changed, blk)
			}
		}
		if len(changed) == 0 {
			t.Fatal("expected changed blocks after debugfs -w")
		}

		jsb := before[jblocks[0]*blockSize : (jblocks[0]+1)*blockSize]
		jFirst := binary.BigEndian.Uint32(jsb[20:24])
		jSeq := binary.BigEndian.Uint32(jsb[24:28])
		jFeatIncompat := binary.BigEndian.Uint32(jsb[40:44])

		desc := make([]byte, blockSize)
		binary.BigEndian.PutUint32(desc[0:4], jbd2Magic)
		binary.BigEndian.PutUint32(desc[4:8], 1)
		binary.BigEndian.PutUint32(desc[8:12], jSeq)
		off := 12
		dataBlocks := make([][]byte, 0, len(changed))
		for i, blk := range changed {
			bdata := append([]byte(nil), after[blk*blockSize:(blk+1)*blockSize]...)
			flags := uint32(0x2) // JBD2_FLAG_SAME_UUID
			if i == len(changed)-1 {
				flags |= 0x8 // JBD2_FLAG_LAST_TAG
			}
			if binary.BigEndian.Uint32(bdata[0:4]) == jbd2Magic {
				flags |= 0x1 // JBD2_FLAG_ESCAPE
				clear(bdata[0:4])
			}
			if jFeatIncompat&0x2 != 0 {
				binary.BigEndian.PutUint32(desc[off:off+4], uint32(blk))
				binary.BigEndian.PutUint32(desc[off+4:off+8], flags)
				binary.BigEndian.PutUint32(desc[off+8:off+12], uint32(uint64(blk)>>32))
				off += 12
			} else {
				binary.BigEndian.PutUint32(desc[off:off+4], uint32(blk))
				binary.BigEndian.PutUint32(desc[off+4:off+8], flags)
				off += 8
			}
			dataBlocks = append(dataBlocks, bdata)
		}

		commit := make([]byte, blockSize)
		binary.BigEndian.PutUint32(commit[0:4], jbd2Magic)
		binary.BigEndian.PutUint32(commit[4:8], 2)
		binary.BigEndian.PutUint32(commit[8:12], jSeq)

		pos := int(jFirst)
		copy(before[jblocks[pos]*blockSize:(jblocks[pos]+1)*blockSize], desc)
		pos++
		for _, bdata := range dataBlocks {
			copy(before[jblocks[pos]*blockSize:(jblocks[pos]+1)*blockSize], bdata)
			pos++
		}
		copy(before[jblocks[pos]*blockSize:(jblocks[pos]+1)*blockSize], commit)

		binary.BigEndian.PutUint32(before[jblocks[0]*blockSize+28:jblocks[0]*blockSize+32], jFirst)
		incompat := binary.LittleEndian.Uint32(before[1024+0x60 : 1024+0x64])
		binary.LittleEndian.PutUint32(before[1024+0x60:1024+0x64], incompat|0x0004) // EXT3_FEATURE_INCOMPAT_RECOVER
		if err := os.WriteFile(imgA, before, 0o600); err != nil {
			t.Fatal(err)
		}

		rawCmd := exec.Command("debugfs", "-R", "stat /etc/ssh/ssh_host_ed25519_key", imgA)
		rawOut, _ := rawCmd.CombinedOutput()
		if !strings.Contains(string(rawOut), "File not found") {
			t.Fatalf("expected raw debugfs before replay to miss host key, got: %s", rawOut)
		}

		keys, err := readHostKeysExt4(t.Context(), imgA)
		if err != nil {
			t.Fatal(err)
		}
		want := []hostKey{{name: "etc/ssh/ssh_host_ed25519_key", mode: 0o600, data: []byte("journal-secret")}}
		if len(keys) != 1 || keys[0].name != want[0].name || keys[0].mode != want[0].mode || !bytes.Equal(keys[0].data, want[0].data) {
			t.Errorf("got %+v, want %+v", keys, want)
		}
	})

	t.Run("non-ext4 disk fails cleanly", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "not-ext4")
		writeFile(t, bad, "not a filesystem", 0o600)
		if _, err := readHostKeysExt4(t.Context(), bad); err == nil {
			t.Error("expected error for non-ext4 disk")
		}
	})
}
