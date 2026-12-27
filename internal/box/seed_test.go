package box

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestPickMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sbinInit bool
		init     []string
		mode     string
		args     []string
		err      bool
	}{
		{name: "exeuntu", init: []string{"/usr/local/bin/init"}, args: []string{"/usr/local/bin/init"}},
		{name: "systemd", init: []string{"/lib/systemd/systemd"}, args: []string{"/lib/systemd/systemd"}},
		{name: "no command, has /sbin/init", sbinInit: true, args: []string{"/sbin/init"}},
		{name: "no command, no init", mode: "pause"},
		{name: "nginx", init: []string{"nginx", "-g", "daemon off;"}, mode: "command", args: []string{"nginx", "-g", "daemon off;"}},
		{name: "missing init", init: []string{"/usr/local/bin/init"}, err: true},
	} {
		dir := t.TempDir()
		for _, p := range []string{"bin/sh", "lib/systemd/systemd"} {
			writeFile(t, filepath.Join(dir, p), "", 0o755)
		}
		if tc.name == "exeuntu" {
			writeFile(t, filepath.Join(dir, "usr/local/bin/init"), "", 0o755)
		}
		if tc.sbinInit {
			os.MkdirAll(filepath.Join(dir, "sbin"), 0o755)
			os.Symlink("/lib/systemd/systemd", filepath.Join(dir, "sbin/init"))
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		b := &Defaults{Init: tc.init}
		err = pickMode(root, b)
		root.Close()
		if (err != nil) != tc.err {
			t.Errorf("%s: err %v", tc.name, err)
		} else if !tc.err && (b.Mode != tc.mode || !slices.Equal(b.Init, tc.args)) {
			t.Errorf("%s: mode %q args %q, want %q %q", tc.name, b.Mode, b.Init, tc.mode, tc.args)
		}
	}
}

func TestPullTarball(t *testing.T) {
	img, err := mutate.Config(empty.Image, v1.Config{Entrypoint: []string{"/bin/x"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "img.tar")
	if err := tarball.WriteToFile(path, nil, img); err != nil {
		t.Fatal(err)
	}
	got, err := pull(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := got.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Config.Entrypoint, []string{"/bin/x"}) {
		t.Errorf("entrypoint %q", cfg.Config.Entrypoint)
	}
}

func TestParseDefaults(t *testing.T) {
	d, err := parseDefaults(&v1.ConfigFile{Config: v1.Config{
		Labels: map[string]string{
			"cyac.nullvoid.space/expose":                         "8000", // no name: ignored
			"cyac.nullvoid.space/expose.pi":                      "8787",
			"cyac.nullvoid.space/exposed":                        "x", // not ours
			"cyac.nullvoid.space/login-user":                     "ubuntu",
			"cyac.nullvoid.space/credential.tailscale-authkey":   "joins the tailnet",
			"cyac.nullvoid.space/credential.ssh-authorized-keys": "",
			"org.opencontainers.image.source":                    "x",
		},
	}})
	if err != nil || d.User != "ubuntu" || len(d.Expose) != 1 || d.Expose["pi"] != 8787 {
		t.Fatalf("got %+v, %v", d, err)
	}
	if want := []string{"ssh-authorized-keys", "tailscale-authkey"}; !slices.Equal(d.Credentials, want) {
		t.Errorf("credentials %q, want %q", d.Credentials, want)
	}
	if want := map[string]string{"tailscale-authkey": "joins the tailnet"}; !maps.Equal(d.CredentialAbout, want) {
		t.Errorf("about %q, want %q", d.CredentialAbout, want)
	}
	for _, labels := range []map[string]string{
		{"cyac.nullvoid.space/expose.web": "http"},
		{"cyac.nullvoid.space/credential.": ""},
		{"cyac.nullvoid.space/credential...": ""},
		{"cyac.nullvoid.space/credential.a/b": ""},
	} {
		if _, err := parseDefaults(&v1.ConfigFile{Config: v1.Config{Labels: labels}}); err == nil {
			t.Errorf("accepted invalid labels %v", labels)
		}
	}
}

func TestTreeSize(t *testing.T) {
	dir := t.TempDir()
	if got, err := treeSize(dir); err != nil || got != 1<<30 {
		t.Errorf("empty tree: %d, %v; want 1 GiB", got, err)
	}
	// 100k entries need 100k inodes: 16 KiB each, plus a quarter.
	if got := treeDiskSize(0, 100_000); got < 100_000*16<<10 || got%(1<<20) != 0 {
		t.Errorf("100k entries: %d", got)
	}
}

// fakeStateZFS puts a stateful fake zfs binary on PATH whose datasets,
// snapshots, and user properties live under stateDir. It returns stateDir
// and the command log path.
func fakeStateZFS(t *testing.T) (stateDir, logPath string) {
	t.Helper()
	bin := t.TempDir()
	stateDir = t.TempDir()
	logPath = filepath.Join(bin, "log")
	script := `#!/bin/sh
set -eu
ROOT=` + stateDir + `
LOG=` + logPath + `
printf '%s\n' "$*" >> "$LOG"

prop_file() {
	printf '%s/%s.props/%s' "$ROOT" "$1" "$2"
}

cmd="$1"; shift
case "$cmd" in
create)
	for a; do last="$a"; done
	mkdir -p "$ROOT/$last"
	;;
snapshot)
	props=""
	while [ $# -gt 1 ]; do
		case "$1" in
		-o) props="$props $2"; shift 2 ;;
		-r) shift ;;
		*) shift ;;
		esac
	done
	snap="$1"
	mkdir -p "$ROOT/$snap"
	for kv in $props; do
		k="${kv%%=*}"
		v="${kv#*=}"
		mkdir -p "$ROOT/$snap.props"
		printf '%s' "$v" > "$(prop_file "$snap" "$k")"
	done
	;;
clone)
	# Parse -o k=v options before snap and vol
	opt_k=""
	while [ $# -gt 2 ]; do
		case "$1" in
		-o)
			kv="$2"; shift 2
			k="${kv%%=*}"
			v="${kv#*=}"
			opt_k="$opt_k $k"
			# store temporarily in env-safe file
			mkdir -p "$ROOT/.tmpprops"
			printf '%s' "$v" > "$ROOT/.tmpprops/$k"
			;;
		*) shift ;;
		esac
	done
	snap="$1"; vol="$2"
	mkdir -p "$ROOT/$vol"
	if [ -d "$ROOT/.tmpprops" ]; then
		mkdir -p "$ROOT/$vol.props"
		for f in "$ROOT/.tmpprops"/*; do
			[ -e "$f" ] || continue
			mv "$f" "$ROOT/$vol.props/$(basename "$f")"
		done
		rmdir "$ROOT/.tmpprops" 2>/dev/null || true
	fi
	;;
set)
	rm -rf "$ROOT/.tmpprops"
	while [ $# -gt 1 ]; do
		kv="$1"; shift
		k="${kv%%=*}"
		v="${kv#*=}"
		mkdir -p "$ROOT/.tmpprops"
		printf '%s' "$v" > "$ROOT/.tmpprops/$k"
	done
	ds="$1"
	[ -e "$ROOT/$ds" ] || { rm -rf "$ROOT/.tmpprops"; echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
	if [ -d "$ROOT/.tmpprops" ]; then
		mkdir -p "$ROOT/$ds.props"
		for f in "$ROOT/.tmpprops"/*; do
			[ -e "$f" ] || continue
			mv "$f" "$ROOT/$ds.props/$(basename "$f")"
		done
		rmdir "$ROOT/.tmpprops" 2>/dev/null || true
	fi
	;;
get)
	local_only=0
	while [ $# -gt 2 ]; do
		case "$1" in
		-s) [ "$2" = local ] && local_only=1; shift 2 ;;
		-o) shift 2 ;;
		-*) shift ;;
		*) break ;;
		esac
	done
	prop="$1"; ds="$2"
	[ -e "$ROOT/$ds" ] || { echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
	pf="$(prop_file "$ds" "$prop")"
	if [ -f "$pf" ]; then
		cat "$pf"; echo
	elif [ "$prop" = volsize ]; then
		echo 1073741824
	elif [ "$prop" = mounted ]; then
		echo yes
	elif [ "$local_only" = 1 ]; then
		:
	else
		echo -
	fi
	;;
list)
	depth=0
	type_filter=""
	while [ $# -gt 1 ]; do
		case "$1" in
		-d) depth="$2"; shift 2 ;;
		-t) type_filter="$2"; shift 2 ;;
		-o) shift 2 ;;
		-*) shift ;;
		*) break ;;
		esac
	done
	ds="$1"
	[ -e "$ROOT/$ds" ] || { echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
	if [ "$depth" = 1 ] && [ "$type_filter" = volume ]; then
		for entry in "$ROOT/$ds"/*; do
			[ -d "$entry" ] || continue
			base="$(basename "$entry")"
			case "$base" in *@*|*.props) continue ;; esac
			echo "$ds/$base"
		done
	else
		echo "$ds"
	fi
	;;
rename)
	from="$1"; to="$2"
	[ -e "$ROOT/$from" ] || { echo "cannot open '$from': dataset does not exist" >&2; exit 1; }
	mv "$ROOT/$from" "$ROOT/$to"
	if [ -d "$ROOT/$from.props" ]; then
		mv "$ROOT/$from.props" "$ROOT/$to.props"
	fi
	;;
destroy)
	rec=0
	[ "$1" = -r ] && { rec=1; shift; }
	ds="$1"
	[ -e "$ROOT/$ds" ] || { echo "cannot open '$ds': dataset does not exist" >&2; exit 1; }
	rm -rf "$ROOT/$ds" "$ROOT/$ds.props"
	if [ "$rec" = 1 ]; then
		rm -rf "$ROOT/$ds@"*
	fi
	;;
esac
`
	writeFile(t, filepath.Join(bin, "zfs"), script, 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	oldDev := DevDir
	DevDir = stateDir
	t.Cleanup(func() { DevDir = oldDev })
	return stateDir, logPath
}

func zfsCreateFake(t *testing.T, stateDir, ds string, props map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(stateDir, ds), 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range props {
		writeFile(t, filepath.Join(stateDir, ds+".props", k), v, 0o600)
	}
}

func zfsReadPropFake(t *testing.T, stateDir, ds, prop string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stateDir, ds+".props", prop))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

func TestImagesGet(t *testing.T) {
	id := v1.Hash{Algorithm: "sha256", Hex: "abc123"}
	vol, snap := "tank/images/abc123", "tank/images/abc123@base"
	for _, tc := range []struct {
		name     string
		sets     []string // the zvol and snapshot there are
		clones   string
		file     string
		unpacks  bool
		wantMode string
		wantErr  bool
	}{
		{name: "complete", sets: []string{vol, snap}, file: `{"mode":"command"}`, wantMode: "command"},
		{name: "from before cradle:last_used", sets: []string{vol, snap}, file: `{"mode":"command","last_used":"2026-01-02T03:04:05Z"}`, wantMode: "command"},
		{name: "none", unpacks: true, wantMode: "pause"},
		{name: "file without a zvol", file: `{"mode":"command"}`, unpacks: true, wantMode: "pause"},
		{name: "no snapshot", sets: []string{vol}, file: `{"mode":"command"}`, unpacks: true, wantMode: "pause"},
		{name: "no file", sets: []string{vol, snap}, unpacks: true, wantMode: "pause"},
		{name: "no file, but a clone", sets: []string{vol, snap}, clones: "tank/boxes/a/root", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, logPath := fakeStateZFS(t)
			writeFile(t, filepath.Join(filepath.Dir(logPath), "mkfs.ext4"), "#!/bin/sh\n", 0o755)
			i := Images{Dir: t.TempDir(), Dataset: "tank/images", Locks: &Locks{}}
			for _, ds := range tc.sets {
				zfsCreateFake(t, stateDir, ds, nil)
			}
			if tc.clones != "" {
				zfsCreateFake(t, stateDir, snap, map[string]string{"clones": tc.clones})
			}
			if tc.file != "" {
				writeFile(t, i.file(id), tc.file, 0o600)
			}
			d, _, err := i.get(t.Context(), empty.Image, id)
			if (err != nil) != tc.wantErr || d.Mode != tc.wantMode {
				t.Fatalf("got mode %q, %v; want %q, error %v", d.Mode, err, tc.wantMode, tc.wantErr)
			}
			calls, _ := os.ReadFile(logPath)
			if got := strings.Contains(string(calls), "snapshot "+snap); got != tc.unpacks {
				t.Errorf("unpacked: %v, want %v:\n%s", got, tc.unpacks, calls)
			}
			if tc.wantErr {
				if strings.Contains(string(calls), "destroy") {
					t.Errorf("destroyed an image in use:\n%s", calls)
				}
				return
			}
			if rec, err := i.read(id); err != nil || rec.Mode != tc.wantMode {
				t.Errorf("file holds %+v, %v", rec, err)
			}
		})
	}
}

// Prune destroys an image only if it is old and nothing is cloned from it or
// uses it, and what is left of images that aren't complete.
func TestImagesPrune(t *testing.T) {
	stateDir, _ := fakeStateZFS(t)
	i := Images{Dir: t.TempDir(), Dataset: "tank/images", Locks: &Locks{}}
	if pruned, err := i.Prune(time.Now()); err != nil || len(pruned) != 0 {
		t.Fatalf("without a dataset: pruned %q, %v", pruned, err)
	}
	now := time.Now().UTC()
	old := now.Add(-48 * time.Hour).Format(time.RFC3339Nano)
	add := func(hex string, props, snapProps map[string]string, file string) {
		t.Helper()
		zfsCreateFake(t, stateDir, "tank/images/"+hex, props)
		zfsCreateFake(t, stateDir, "tank/images/"+hex+"@base", snapProps)
		if file != "" {
			writeFile(t, filepath.Join(i.Dir, hex+".json"), file, 0o600)
		}
	}
	add("old", map[string]string{propLastUsed: old}, nil, "{}")
	add("new", map[string]string{propLastUsed: now.Format(time.RFC3339Nano)}, nil, "{}")
	add("held", map[string]string{propLastUsed: old}, map[string]string{"clones": "tank/boxes/a/root"}, "{}")
	add("locked", map[string]string{propLastUsed: old}, nil, "{}")
	add("legacy", nil, nil, `{"last_used":"`+old+`"}`)
	add("legacy-new", nil, nil, `{"last_used":"`+now.Format(time.RFC3339Nano)+`"}`)
	add("nameless", nil, nil, "")
	zfsCreateFake(t, stateDir, "tank/images/partial", nil)
	writeFile(t, filepath.Join(i.Dir, "orphan.json"), "{}", 0o600)
	unlock, err := i.Locks.Lock(t.Context(), "locked")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	pruned, err := i.Prune(now.Add(-24 * time.Hour))
	want := []string{"sha256:legacy", "sha256:nameless", "sha256:old", "sha256:partial"}
	if err != nil || !slices.Equal(pruned, want) {
		t.Fatalf("pruned %q, %v, want %q", pruned, err, want)
	}
	files, _ := filepath.Glob(filepath.Join(i.Dir, "*.json"))
	for n, f := range files {
		files[n] = filepath.Base(f)
	}
	if want := []string{"held.json", "legacy-new.json", "locked.json", "new.json"}; !slices.Equal(files, want) {
		t.Errorf("files left %q, want %q", files, want)
	}
}

// A record comes back whole, with only what changes with the disk in the
// property, whatever the image's defaults hold.
func TestRecord(t *testing.T) {
	stateDir, logPath := fakeStateZFS(t)
	st := Store{Dir: t.TempDir(), Dataset: "tank/boxes"}
	zfsCreateFake(t, stateDir, "tank/boxes/a/root", nil)
	if b, err := st.GetRecord("a"); b != nil || err != nil {
		t.Fatalf("without a property: %+v, %v", b, err)
	}
	want := &Record{
		Name: "a", Image: "img:1", ImageID: "sha256:1", MachineID: "0123456789abcdef0123456789abcdef",
		Defaults: Defaults{Init: []string{"/sbin/init"}, Env: []string{"TOKEN=" + strings.Repeat("se cret ", 5000)}},
		Kept:     []string{"/home"}, FillFrom: Prev, Unfinished: true,
	}
	if err := st.SetRecord(want); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetRecord("a"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if calls, _ := os.ReadFile(logPath); strings.Contains(string(calls), "cret") || strings.Contains(string(calls), want.MachineID) {
		t.Error("zfs was given the image's environment or the machine ID")
	}

	// Damaged defaults are restored from an image.json with the same ones,
	// and never used otherwise.
	files, _ := filepath.Glob(st.defaultsPath("a", "*"))
	if len(files) != 1 {
		t.Fatalf("defaults files %q", files)
	}
	writeFile(t, files[0], "{}", 0o600)
	if _, err := st.GetRecord("a"); err == nil {
		t.Error("damaged defaults were used")
	}
	data, _ := json.Marshal(want)
	writeFile(t, st.ImagePath("a"), string(data), 0o600)
	for range 2 {
		if got, err := st.GetRecord("a"); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("not restored: %+v, %v", got, err)
		}
		os.Remove(st.ImagePath("a"))
	}

	want.Kept = []string{"/" + strings.Repeat("x", maxPropLen)}
	if err := st.SetRecord(want); err == nil {
		t.Error("a property over the limit was accepted")
	}
}

// Tidy keeps the defaults of the root disk and of the one before it.
func TestTidy(t *testing.T) {
	stateDir, _ := fakeStateZFS(t)
	st := Store{Dir: t.TempDir(), Dataset: "tank/boxes"}
	zfsCreateFake(t, stateDir, "tank/boxes/a/root", nil)
	for _, mode := range []string{"unused", "root"} {
		if err := st.SetRecord(&Record{Name: "a", Defaults: Defaults{Mode: mode}}); err != nil {
			t.Fatal(err)
		}
	}
	prop, err := st.writeFiles(&Record{Name: "a", Defaults: Defaults{Mode: "prev"}})
	if err != nil {
		t.Fatal(err)
	}
	zfsCreateFake(t, stateDir, "tank/boxes/a/prev", map[string]string{propRecord: prop})
	if err := st.Tidy("a"); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(st.defaultsPath("a", "*"))
	if len(files) != 2 {
		t.Errorf("%d defaults files left, want 2", len(files))
	}
	if b, err := st.GetRecord("a"); err != nil || b.Mode != "root" {
		t.Errorf("root's record %+v, %v", b, err)
	}
}
