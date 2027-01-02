package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	writeFile(t, filepath.Join(bin, "mount"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+logPath+"\n", 0o755)
	writeFile(t, filepath.Join(bin, "umount"), "#!/bin/sh\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	s := Store{Dir: t.TempDir()}
	err := s.mounted("box", func(dirs []string) error {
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

		keys, err := readHostKeysExt4(makeExt4(t, src))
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
		keys, err := readHostKeysExt4(makeExt4(t, empty))
		if err != nil || len(keys) != 0 {
			t.Errorf("empty: got %d keys, %v", len(keys), err)
		}

		sym := t.TempDir()
		writeFile(t, filepath.Join(sym, "real/ssh_host_ed25519_key"), "secret", 0o600)
		os.MkdirAll(filepath.Join(sym, "etc"), 0o755)
		if err := os.Symlink("/real", filepath.Join(sym, "etc/ssh")); err != nil {
			t.Fatal(err)
		}
		keys, err = readHostKeysExt4(makeExt4(t, sym))
		if err != nil || len(keys) != 0 {
			t.Errorf("symlinked etc/ssh: got %d keys, %v", len(keys), err)
		}
	})

	t.Run("non-ext4 disk fails cleanly", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "not-ext4")
		writeFile(t, bad, "not a filesystem", 0o600)
		if _, err := readHostKeysExt4(bad); err == nil {
			t.Error("expected error for non-ext4 disk")
		}
	})
}
