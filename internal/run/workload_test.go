package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/driver"
)

// fakeRuntime records the machine it started; the workload exits at once.
type fakeRuntime struct {
	driver.Runtime
	started *driver.Machine
}

func (f *fakeRuntime) Available() error              { return nil }
func (f *fakeRuntime) Start(m *driver.Machine) error { f.started = m; return nil }
func (f *fakeRuntime) Running(*driver.Machine) bool  { return false }

const testMachineID = "0123456789abcdef0123456789abcdef"

// seeded pretends name's disk was seeded from an image with these defaults,
// and testMachineID unless meta has another.
func seeded(t *testing.T, dir, name, meta string) {
	t.Helper()
	if !strings.Contains(meta, "machine_id") {
		meta = strings.Replace(meta, "{", `{"machine_id":"`+testMachineID+`",`, 1)
	}
	if err := os.MkdirAll(filepath.Join(dir, "disks", name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disks", name, "image.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeZFS puts a zfs on PATH that logs its arguments and says every root/data
// zvol is 1 GiB (with no local cradle:record), or, without zvols, that there
// are none, and returns the log.
func fakeZFS(t *testing.T, zvols bool) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
for last; do :; done
case "$1" in
get)
	case "$*" in *mounted*) echo yes; exit 0 ;; esac
	`
	if !zvols {
		script += `echo "dataset does not exist" >&2; exit 1`
	} else {
		script += `case "$last" in */new|*/prev) echo "dataset does not exist" >&2; exit 1 ;; esac
	case "$*" in *cradle:*) exit 0 ;; *volsize*) echo 1073741824; exit 0 ;; esac`
	}
	script += `
	;;
list)
	`
	if !zvols {
		script += `echo "dataset does not exist" >&2; exit 1`
	} else {
		script += `case "$last" in */new|*/prev) echo "dataset does not exist" >&2; exit 1 ;; esac
	echo "$last"`
	}
	script += `
	;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "zfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}

func workloadRunner(t *testing.T, files map[string]string) (*Runner, *fake, *fakeRuntime) {
	t.Helper()
	r, f := runner(t, files)
	vm := &fakeRuntime{}
	r.State, r.Dataset, r.Runtime = t.TempDir(), "tank/cradle", vm
	r.Prepare = func(ctx context.Context, name string, op func(string)) (*box.Record, error) {
		c, err := r.Load(ctx, conf.KindBox, name)
		if err != nil {
			return nil, err
		}
		return r.PrepareBox(ctx, c.Boxes[name], op)
	}
	return r, f, vm
}

const sealed = "[Network]\n"

func TestBox(t *testing.T) {
	r, f, vm := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nImage=img\nExec=/bin/app --x\nEnv=B=2\nMemory=2G\nNetwork=lab\n",
	})
	zfs := fakeZFS(t, true)
	seeded(t, r.State, "a.default", `{"init":["/sbin/init"],"env":["A=1"],"run_as":"app","cwd":"/srv"}`)

	if err := r.Start(context.Background(), "box", "a.default"); err != nil {
		t.Fatal(err)
	}
	m := vm.started
	if m == nil {
		t.Fatal("not started")
	}
	if m.Init.MachineID != testMachineID {
		t.Errorf("machine ID %q, want the one kept next to the disk", m.Init.MachineID)
	}
	if m.Tap != "crb0-3" || m.MAC != "02:c7:ac:00:00:03" {
		t.Errorf("tap %s, mac %s", m.Tap, m.MAC)
	}
	if m.Addr.Gateway.IsValid() || m.Init.DNS != "" {
		t.Errorf("addr %+v: a sealed network has no gateway and no resolver", m.Addr)
	}
	if !slices.Equal(m.Init.Args, []string{"/bin/app", "--x"}) || m.Init.Mode != "command" ||
		!slices.Equal(m.Init.Env, []string{"A=1", "B=2"}) || m.Init.User != "app" || m.Init.Cwd != "/srv" {
		t.Errorf("init %+v", m.Init)
	}
	if m.CPUs != 1 || m.MemMiB != 2048 {
		t.Errorf("cpus %d, mem %d", m.CPUs, m.MemMiB)
	}
	// The 1 GiB zvol grows to the default 50 GiB DiskSize.
	if m.Disk != "/dev/zvol/tank/cradle/boxes/a.default/root" {
		t.Errorf("disk %s", m.Disk)
	}
	if calls, _ := os.ReadFile(zfs); !strings.Contains(string(calls), "set volsize=53687091200 tank/cradle/boxes/a.default/root\n") {
		t.Errorf("zvol not grown: %s", calls)
	}
	if f.ran[0] != "ip tuntap add dev crb0-3 mode tap" {
		t.Errorf("plan ran %q", f.ran)
	}

	if err := r.Stop("box", "a.default"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.RunDir); !os.IsNotExist(err) {
		t.Errorf("run dir left: %v", err)
	}
}

// A stop while a box's disks are prepared ends the start without an error
// and without a VM.
func TestBoxStopWhilePreparing(t *testing.T) {
	r, _, vm := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nImage=img\nNetwork=lab\n",
	})
	fakeZFS(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Start(ctx, "box", "a.default"); err != nil || vm.started != nil {
		t.Errorf("got %v, started %v", err, vm.started)
	}
}

// A box's data disk is sized by DataSize=, or else by DiskSize=, or else
// by the default.
func TestBoxDataSize(t *testing.T) {
	for _, tc := range []struct{ keys, want string }{
		{"", "53687091200"},
		{"DiskSize=20G\n", "21474836480"},
		{"DiskSize=20G\nDataSize=30G\n", "32212254720"},
	} {
		r, _, _ := workloadRunner(t, map[string]string{
			"lab.network": sealed,
			"a.box":       "[Box]\nImage=img\nNetwork=lab\n" + tc.keys,
		})
		zfs := fakeZFS(t, true)
		// The ext4 already fills the zvol, so only the zvol grows.
		dumpe2fs := "#!/bin/sh\necho 'Block count: 1099511627776'\necho 'Block size: 4096'\n"
		if err := os.WriteFile(filepath.Join(filepath.Dir(zfs), "dumpe2fs"), []byte(dumpe2fs), 0o755); err != nil {
			t.Fatal(err)
		}
		seeded(t, r.State, "a.default", `{"name":"a.default","init":["/sbin/init"],"kept_volumes":["/home"]}`)
		if err := r.Start(context.Background(), "box", "a.default"); err != nil {
			t.Fatal(err)
		}
		if calls, _ := os.ReadFile(zfs); !strings.Contains(string(calls), "set volsize="+tc.want+" tank/cradle/boxes/a.default/data\n") {
			t.Errorf("%q: data disk not grown to %s: %s", tc.keys, tc.want, calls)
		}
	}
}

// A box without Image= starts from the disk it has, and can't start
// without one.
func TestBoxNoImage(t *testing.T) {
	r, _, _ := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nNetwork=lab\n",
	})
	fakeZFS(t, false)
	if err := r.Start(context.Background(), "box", "a.default"); err == nil || !strings.Contains(err.Error(), "Image=") {
		t.Fatalf("got %v, want a missing Image= error", err)
	}
	seeded(t, r.State, "a.default", `{"init":["/sbin/init"]}`)
	fakeZFS(t, true)
	if err := r.Start(context.Background(), "box", "a.default"); err != nil {
		t.Fatal(err)
	}
}

// A disk copied by hand comes with the image.json of another box, or with one
// that has no name. Neither makes the box touch another's disks.
func TestBoxCopiedDisk(t *testing.T) {
	for _, meta := range []string{
		`{"name":"b.default","init":["/sbin/init"],"kept_volumes":["/home"]}`,
		`{"init":["/sbin/init"],"kept_volumes":["/home"]}`,
	} {
		r, _, _ := workloadRunner(t, map[string]string{
			"lab.network": sealed,
			"a.box":       "[Box]\nNetwork=lab\n",
		})
		zfs := fakeZFS(t, true)
		dumpe2fs := "#!/bin/sh\necho 'Block count: 1099511627776'\necho 'Block size: 4096'\n"
		if err := os.WriteFile(filepath.Join(filepath.Dir(zfs), "dumpe2fs"), []byte(dumpe2fs), 0o755); err != nil {
			t.Fatal(err)
		}
		seeded(t, r.State, "a.default", meta)
		if err := r.Start(context.Background(), "box", "a.default"); err != nil {
			t.Fatal(err)
		}
		calls, _ := os.ReadFile(zfs)
		if !strings.Contains(string(calls), " tank/cradle/boxes/a.default/data\n") || strings.Contains(string(calls), "boxes/b.default") || strings.Contains(string(calls), "boxes//") {
			t.Errorf("%s: %s", meta, calls)
		}
	}
}

// A box whose zvol exists without its saved image defaults is left alone,
// never destroyed and reseeded.
func TestBoxKeepsUnknownDisk(t *testing.T) {
	r, _, _ := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nImage=img\nNetwork=lab\n",
	})
	zfs := fakeZFS(t, true)
	if err := r.Start(context.Background(), "box", "a.default"); err == nil || !strings.Contains(err.Error(), "exists but") {
		t.Fatalf("got %v, want a refusal", err)
	}
	if calls, _ := os.ReadFile(zfs); strings.Contains(string(calls), "destroy") || strings.Contains(string(calls), "create") {
		t.Errorf("touched the zvol: %s", calls)
	}
}

func TestReseedWhy(t *testing.T) {
	st := box.Store{Dir: t.TempDir()}
	if err := os.MkdirAll(st.Files("a"), 0o700); err != nil {
		t.Fatal(err)
	}
	// img:1 has moved on to sha256:new; img:offline can't be resolved.
	resolveID = func(_ context.Context, ref string) (string, string, error) {
		if ref == "img:offline" {
			return "", "", errors.New("offline")
		}
		return "sha256:new", ref + "@sha256:pinned", nil
	}
	t.Cleanup(func() { resolveID = box.ResolveID })
	old := &box.Record{Name: "a", Image: "img:1"}
	kept := &box.Record{Name: "a", Image: "img:1", Defaults: box.Defaults{KeepRoot: true}}
	seeded := &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:old"}
	current := &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:new"}
	offline := &box.Record{Name: "a", Image: "img:offline", ImageID: "sha256:old"}
	for _, tc := range []struct {
		name   string
		w      conf.Workload
		b      *box.Record
		reseed bool
	}{
		{"same image, no ID", conf.Workload{Image: "img:1"}, old, false},
		{"tag moved", conf.Workload{Image: "img:1"}, seeded, true},
		{"tag still there", conf.Workload{Image: "img:1"}, current, false},
		{"registry unreachable", conf.Workload{Image: "img:offline"}, offline, false},
		{"tag moved, Root=keep", conf.Workload{Image: "img:1", Root: "keep"}, seeded, false},
		{"changed, volumes not filled yet", conf.Workload{Image: "img:2"}, &box.Record{Name: "a", Image: "img:1", FillFrom: box.Prev}, false},
		{"no image", conf.Workload{}, old, false},
		{"unknown seed image", conf.Workload{Image: "img:2"}, &box.Record{Name: "a"}, false},
		{"changed", conf.Workload{Image: "img:2"}, old, true},
		{"Root=keep", conf.Workload{Image: "img:2", Root: "keep"}, old, false},
		{"label keeps", conf.Workload{Image: "img:2"}, kept, false},
		{"Root=replace over label", conf.Workload{Image: "img:2", Root: "replace"}, kept, true},
	} {
		why, pinned, err := reseedWhy(context.Background(), st, "a", tc.w, tc.b)
		wantPin := ""
		if tc.reseed && tc.w.Image == tc.b.Image {
			wantPin = tc.w.Image + "@sha256:pinned"
		}
		if err != nil || (why != "") != tc.reseed || pinned != wantPin {
			t.Errorf("%s: got %q, %q, %v, want reseed %v, pinned %q", tc.name, why, pinned, err, tc.reseed, wantPin)
		}
	}
	// cradle reseed --force overrides keep, even for the same image.
	if err := os.WriteFile(reseedPath(st, "a"), []byte("force"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why, _, err := reseedWhy(context.Background(), st, "a", conf.Workload{Image: "img:1", Root: "keep"}, kept); err != nil || why == "" {
		t.Errorf("forced: got %q, %v", why, err)
	}
	// While volumes aren't filled, only --force --destructive is let
	// through, both when asked for and on start.
	fakeZFS(t, true)
	filling := &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:old", FillFrom: box.Prev}
	if err := saveCopy(st, filling); err != nil {
		t.Fatal(err)
	}
	r := &Runner{State: st.Dir, Dataset: "tank"}
	for _, tc := range []struct {
		req  api.Reseed
		mark string
		ok   bool
	}{
		{api.Reseed{}, "", false},
		{api.Reseed{Force: true}, "force", false},
		{api.Reseed{Destructive: true}, "", false},
		{api.Reseed{Force: true, Destructive: true}, "", true},
	} {
		if err := r.MarkReseed("a", tc.req); (err == nil) != tc.ok {
			t.Errorf("%+v while filling: %v", tc.req, err)
		}
		if !tc.ok { // a marker left from before
			if err := os.WriteFile(reseedPath(st, "a"), []byte(tc.mark), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if why, _, err := reseedWhy(context.Background(), st, "a", conf.Workload{Image: "img:1"}, filling); err != nil || (why != "") != tc.ok {
			t.Errorf("start after %+v while filling: got %q, %v", tc.req, why, err)
		}
	}
}

// statefulZFS puts a fake zfs on PATH whose zvols are files under dev and
// whose user properties live in <vol>.props/<prop>. $CUT controls failures
// during `zfs rename`: "before" fails before renaming new->root, "after"
// fails right after renaming new->root. If $DIE is n, the nth call and all
// later ones fail, as if the daemon had died before it.
func statefulZFS(t *testing.T) (dev string) {
	t.Helper()
	bin, dev := t.TempDir(), t.TempDir()
	write := func(path, data string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(data), 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "zfs"), `#!/bin/sh
set -eu
ROOT=`+dev+`
if [ -n "${DIE:-}" ]; then
	echo >> "$ROOT/calls"
	[ "$(wc -l < "$ROOT/calls")" -lt "$DIE" ] || { echo died >&2; exit 1; }
fi
cmd="$1"; shift
case "$cmd" in
create)
	for l; do :; done
	mkdir -p "$ROOT/$l"
	;;
set)
	rm -rf "$ROOT/.tmpprops"
	while [ $# -gt 1 ]; do
		kv="$1"; shift
		k="${kv%%=*}"; v="${kv#*=}"
		mkdir -p "$ROOT/.tmpprops"
		printf '%s' "$v" > "$ROOT/.tmpprops/$k"
	done
	ds="$1"
	[ -e "$ROOT/$ds" ] || { rm -rf "$ROOT/.tmpprops"; echo "dataset does not exist" >&2; exit 1; }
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
	if [ "$prop" = mounted ]; then echo yes; exit 0; fi
	[ -e "$ROOT/$ds" ] || { echo "dataset does not exist" >&2; exit 1; }
	pf="$ROOT/$ds.props/$prop"
	if [ -f "$pf" ]; then
		cat "$pf"; echo
	elif [ "$prop" = volsize ]; then
		case "$ds" in */images/*|images/*) echo 1 ;; *) echo 107374182400 ;; esac
	elif [ "$local_only" = 1 ]; then
		:
	else
		echo -
	fi
	;;
list)
	for l; do :; done
	[ -e "$ROOT/$l" ] || { echo "dataset does not exist" >&2; exit 1; }
	echo "$l"
	;;
clone)
	rm -rf "$ROOT/.tmpprops"
	while [ $# -gt 2 ]; do
		case "$1" in
		-o)
			kv="$2"; shift 2
			k="${kv%%=*}"; v="${kv#*=}"
			mkdir -p "$ROOT/.tmpprops"
			printf '%s' "$v" > "$ROOT/.tmpprops/$k"
			;;
		*) shift ;;
		esac
	done
	snap="$1"; vol="$2"
	mkdir -p "$(dirname "$ROOT/$vol")"
	printf '%s' new > "$ROOT/$vol"
	if [ -d "$ROOT/.tmpprops" ]; then
		mkdir -p "$ROOT/$vol.props"
		for f in "$ROOT/.tmpprops"/*; do
			[ -e "$f" ] || continue
			mv "$f" "$ROOT/$vol.props/$(basename "$f")"
		done
		rmdir "$ROOT/.tmpprops" 2>/dev/null || true
	fi
	;;
rename)
	[ "${1:-}" = -u ] && shift
	from="$1"; to="$2"
	case "${CUT:-}$from" in before*/new) exit 1 ;; esac
	mv "$ROOT/$from" "$ROOT/$to"
	if [ -d "$ROOT/$from.props" ]; then
		rm -rf "$ROOT/$to.props"
		mv "$ROOT/$from.props" "$ROOT/$to.props"
	fi
	if [ -n "${DISKS:-}" ] && [ -d "$DISKS/${from##*/}" ] && [ ! -e "$DISKS/${to##*/}" ]; then
		mv "$DISKS/${from##*/}" "$DISKS/${to##*/}"
	fi
	case "${CUT:-}$from" in after*/new) exit 1 ;; esac
	;;
destroy)
	[ "$1" = -r ] && shift
	ds="$1"
	rm -rf "$ROOT/$ds" "$ROOT/$ds.props"
	;;
esac
`)
	write(filepath.Join(bin, "mount"), "#!/bin/sh\n")
	write(filepath.Join(bin, "umount"), "#!/bin/sh\n")
	write(filepath.Join(bin, "debugfs"), "#!/bin/sh\n")
	write(filepath.Join(bin, "e2fsck"), "#!/bin/sh\n")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	oldDev := box.DevDir
	box.DevDir = dev
	t.Cleanup(func() { box.DevDir = oldDev })
	return dev
}

// testStore has the image at img, which is unpacked already, and no boxes.
func testStore(t *testing.T) (st box.Store, dev, img, id string) {
	t.Helper()
	dev = statefulZFS(t)
	st = (&Runner{State: t.TempDir(), Dataset: "tank"}).store()
	t.Setenv("DISKS", filepath.Join(st.Dir, "disks"))
	img = filepath.Join(st.Dir, "img.tar")
	if err := tarball.WriteToFile(img, nil, empty.Image); err != nil {
		t.Fatal(err)
	}
	hash, err := empty.Image.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	writeTest(t, filepath.Join(dev, "tank/images", hash.Hex), "")
	writeTest(t, filepath.Join(dev, "tank/images", hash.Hex+"@base"), "")
	writeTest(t, filepath.Join(st.Images.Dir, hash.Hex+".json"), "{}")
	return st, dev, img, hash.String()
}

func writeTest(t *testing.T, path, data string) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(data), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// A start after a reseed was cut short finishes or repeats it, and keeps
// the user's disk as prev either way.
func TestReseedCutShort(t *testing.T) {
	st, dev, img, id := testStore(t)
	for _, tc := range []struct {
		name, cut string
		old       box.Record
		mark      string
	}{
		{"after the swap", "after", box.Record{Image: "/old.tar"}, ""},
		{"after the swap, forced", "after", box.Record{Image: img, ImageID: id}, "force"},
		{"after the swap, destructive", "after", box.Record{Image: img, ImageID: id}, "destructive"},
		{"after the swap, tag moved", "after", box.Record{Image: img, ImageID: "sha256:old"}, ""},
		{"before the swap", "before", box.Record{Image: "/old.tar"}, ""},
		{"before the swap, destructive", "before", box.Record{Image: img, ImageID: id}, "destructive"},
		{"before the swap, starting on the old disk", "before", box.Record{Image: img, ImageID: "sha256:old"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.old.Name = strings.ReplaceAll(tc.name, " ", "-")
			disks := filepath.Join(dev, "tank/boxes", tc.old.Name)
			writeTest(t, filepath.Join(disks, "root"), "user data")
			if err := st.SetRecord(&tc.old); err != nil {
				t.Fatal(err)
			}
			if tc.mark != "" {
				writeTest(t, reseedPath(st, tc.old.Name), tc.mark)
			}
			start := func() (*box.Record, error) {
				return image(context.Background(), st, tc.old.Name, conf.Workload{Image: img}, 1)
			}
			t.Setenv("CUT", tc.cut)
			if rec, err := start(); err == nil && (tc.cut == "after" || rec.ImageID == id) {
				t.Fatalf("started on %+v, though the reseed was cut short", rec)
			}
			if tc.cut == "after" {
				for _, req := range []api.Reseed{{Force: true}, {Force: true, Destructive: true}} {
					if err := (&Runner{State: st.Dir, Dataset: "tank"}).MarkReseed(tc.old.Name, req); err == nil {
						t.Errorf("%+v was accepted, though the last reseed hasn't finished", req)
					}
				}
			}
			t.Setenv("CUT", "")
			rec, err := start()
			if err != nil {
				t.Fatal(err)
			}
			root, _ := os.ReadFile(filepath.Join(disks, "root"))
			prev, _ := os.ReadFile(filepath.Join(disks, "prev"))
			if string(root) != "new" || string(prev) != "user data" {
				t.Errorf("root holds %q, prev %q", root, prev)
			}
			if rec.ImageID != id || rec.FillFrom != box.Prev || rec.Unfinished {
				t.Errorf("record %+v", rec)
			}
			rec.Pinned = "" // never saved
			if saved, err := st.GetRecord(tc.old.Name); err != nil || !reflect.DeepEqual(saved, rec) {
				t.Errorf("saved %+v, %v, want %+v", saved, err, rec)
			}
			if _, err := os.Stat(reseedPath(st, tc.old.Name)); !os.IsNotExist(err) {
				t.Errorf("the request is still there: %v", err)
			}
		})
	}
}

// Wherever a start dies, the next one ends with the disk that the first would
// have made, once, and with the user's disk as prev.
func TestStartDies(t *testing.T) {
	st, dev, img, id := testStore(t)
	for _, tc := range []struct {
		name string
		old  *box.Record // nil for a first start
		mark string
	}{
		{"seed", nil, ""},
		{"reseed", &box.Record{Image: "/old.tar"}, ""},
		{"destructive reseed", &box.Record{Image: img, ImageID: id, FillFrom: box.Prev}, "destructive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for n, finished := 1, false; !finished; n++ {
				if n > 100 {
					t.Fatal("the start never finishes")
				}
				name := fmt.Sprintf("%s-%d", strings.ReplaceAll(tc.name, " ", "-"), n)
				disks := filepath.Join(dev, "tank/boxes", name)
				if tc.old != nil {
					old := *tc.old
					old.Name, old.MachineID = name, testMachineID
					writeTest(t, filepath.Join(disks, "root"), "user data")
					writeTest(t, filepath.Join(disks, "prev"), "older data")
					if err := st.SetRecord(&old); err != nil {
						t.Fatal(err)
					}
				}
				if tc.mark != "" {
					writeTest(t, reseedPath(st, name), tc.mark)
				}
				a := &conf.Box{Name: name, Workload: conf.Workload{Image: img, DiskMB: 1}}
				start := func() (*box.Record, error) {
					return (&Runner{State: st.Dir, Dataset: "tank"}).PrepareBox(t.Context(), a, noOp)
				}

				os.Remove(filepath.Join(dev, "calls"))
				t.Setenv("DIE", strconv.Itoa(n))
				_, err := start()
				calls, _ := os.ReadFile(filepath.Join(dev, "calls"))
				finished = len(calls) < n
				if finished != (err == nil) {
					t.Errorf("died at call %d of %d, but got %v", n, len(calls), err)
				}
				t.Setenv("DIE", "")
				machineID, _ := st.MachineID(name)

				rec, err := start()
				if err != nil {
					t.Fatalf("died at call %d: the next start: %v", n, err)
				}
				root, _ := os.ReadFile(filepath.Join(disks, "root"))
				prev, _ := os.ReadFile(filepath.Join(disks, "prev"))
				wantPrev := ""
				if tc.old != nil {
					wantPrev = "user data"
				}
				if string(root) != "new" || string(prev) != wantPrev {
					t.Errorf("died at call %d: root holds %q, prev %q", n, root, prev)
				}
				if rec.ImageID != id || rec.Unfinished || machineID != "" && rec.MachineID != machineID {
					t.Errorf("died at call %d: record %+v", n, rec)
				}
				if ok, err := st.HasDisk(name, "new"); err != nil || ok {
					t.Errorf("died at call %d: left the new disk, %v", n, err)
				}
				if _, err := os.Stat(reseedPath(st, name)); !os.IsNotExist(err) {
					t.Errorf("died at call %d: the request is still there: %v", n, err)
				}
			}
		})
	}
}

// The machine ID of a first start that died is kept, but a box that lost its
// root disk isn't given an empty one.
func TestSeed(t *testing.T) {
	st, dev, img, _ := testStore(t)
	start := func() (*box.Record, error) {
		return image(context.Background(), st, "a.default", conf.Workload{Image: img}, 1)
	}
	t.Setenv("CUT", "before")
	if _, err := start(); err == nil {
		t.Fatal("the first start wasn't cut short")
	}
	id, err := st.MachineID("a.default")
	if err != nil || id == "" {
		t.Fatalf("machine ID %q, %v", id, err)
	}
	t.Setenv("CUT", "")
	if b, err := start(); err != nil || b.MachineID != id {
		t.Fatalf("got %+v, %v, want machine ID %s", b, err, id)
	}

	root := filepath.Join(dev, "tank/boxes/a.default/root")
	for _, left := range []string{filepath.Join(dev, "tank/boxes/a.default/data"), st.ImagePath("a.default")} {
		os.Remove(root)
		writeTest(t, left, "{}")
		if _, err := start(); err == nil {
			t.Errorf("seeded again, though %s is there", left)
		}
		os.Remove(left)
	}
}

// Disks of versions without cradle:record get one from their image.json, or
// from the next.json of a reseed that died after the swap.
func TestMigrate(t *testing.T) {
	for _, tc := range []struct{ name, next, want string }{
		{"image.json", "", "sha256:old"},
		{"next.json", `{"image":"img:1","image_id":"sha256:new","fill_from":"prev"}`, "sha256:new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, dev, _, _ := testStore(t)
			writeTest(t, filepath.Join(dev, "tank/boxes/a.default/root"), "disk")
			env := "KEY=" + strings.Repeat("x ", 10000)
			seeded(t, st.Dir, "a.default", `{"name":"other.default","image":"img:1","image_id":"sha256:old","env":["`+env+`"]}`)
			if tc.next != "" {
				writeTest(t, nextPath(st, "a.default"), tc.next)
				writeTest(t, reseedPath(st, "a.default"), "destructive")
				if err := (&Runner{State: st.Dir, Dataset: "tank"}).MarkReseed("a.default", api.Reseed{}); err == nil {
					t.Error("a reseed was accepted, though the last one hasn't finished")
				}
			}
			got, err := image(context.Background(), st, "a.default", conf.Workload{Image: "img:1", Root: "keep"}, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != "a.default" || got.ImageID != tc.want || tc.next == "" && (got.MachineID != testMachineID || got.Env[0] != env) {
				t.Errorf("got %+v", got)
			}
			if saved, err := st.GetRecord("a.default"); err != nil || !reflect.DeepEqual(saved, got) {
				t.Errorf("saved %+v, %v", saved, err)
			}
			for _, path := range []string{nextPath(st, "a.default"), reseedPath(st, "a.default")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("%s is still there: %v", path, err)
				}
			}
		})
	}
}

// An import takes the record from the export's image.json, whatever its disk
// says.
func TestImportRecord(t *testing.T) {
	st, dev, _, _ := testStore(t)
	const stage = "a.default.import-test"
	writeTest(t, filepath.Join(dev, "tank/boxes", stage, "root"), "disk")
	if err := st.SetRecord(&box.Record{Name: stage, Image: "evil", MachineID: "evil"}); err != nil {
		t.Fatal(err)
	}
	seeded(t, st.Dir, stage, `{"name":"b.default","image":"img:1","init":["/sbin/init"]}`)
	imp := &Import{run: &Runner{State: st.Dir, Dataset: "tank"}, st: st, name: "a.default", stage: stage, created: true}
	if err := imp.Finish("snap", Identity{From: "b.default"}); err != nil {
		t.Fatal(err)
	}
	want := &box.Record{Name: "a.default", Image: "img:1", MachineID: testMachineID, Defaults: box.Defaults{Init: []string{"/sbin/init"}}}
	if got, err := st.GetRecord("a.default"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	if copy, err := box.LoadRecord(st.ImagePath("a.default")); err != nil || copy.Name != "a.default" {
		t.Errorf("image.json = %+v, %v, want Name=a.default", copy, err)
	}
	if ok, err := st.HasDataset(stage); err != nil || ok {
		t.Errorf("staging dataset still exists: ok=%v, err=%v", ok, err)
	}
}

// Cleaning up a run dir never deletes a directory in it: that could be a
// disk that someone mounted there.
func TestCleanupKeepsMountedDisk(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{Dir: dir, State: dir}
	rootfs := filepath.Join(r.bare("a.default").RunDir, "rootfs")
	sentinel := filepath.Join(rootfs, "keep")
	if err := os.MkdirAll(rootfs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Stop(conf.KindBox, "a.default"); err == nil {
		t.Fatal("expected Stop to return cleanup error")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("expected %s to remain after cleanup error: %v", sentinel, err)
	}
}

func TestImportFillFrom(t *testing.T) {
	name := conf.FullName("a", conf.DefaultTenant)
	from := conf.FullName("b", conf.DefaultTenant)
	for _, tc := range []struct {
		name     string
		fillFrom string
		hasPrev  bool
		wantFill string
	}{
		{"prev present", box.Prev, true, box.Prev},
		{"prev missing", box.Prev, false, ""},
		{"invalid fill_from", "other", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, dev, _, _ := testStore(t)
			stage := name + ".import-test"
			writeTest(t, filepath.Join(dev, "tank/boxes", stage, "root"), "disk")
			if tc.hasPrev {
				writeTest(t, filepath.Join(dev, "tank/boxes", stage, "prev"), "old")
			}
			seeded(t, st.Dir, stage, fmt.Sprintf(`{"name":%q,"image":"img:1","unfinished":true,"fill_from":%q}`, from, tc.fillFrom))
			imp := &Import{run: &Runner{State: st.Dir, Dataset: "tank"}, st: st, name: name, stage: stage, created: true}
			if err := imp.Finish("snap", Identity{From: from}); err != nil {
				t.Fatal(err)
			}
			rec, err := st.GetRecord(name)
			if err != nil {
				t.Fatal(err)
			}
			if rec.Unfinished || rec.FillFrom != tc.wantFill {
				t.Errorf("GetRecord: Unfinished=%v FillFrom=%q, want false, %q", rec.Unfinished, rec.FillFrom, tc.wantFill)
			}
			fileRec, err := box.LoadRecord(st.ImagePath(name))
			if err != nil {
				t.Fatal(err)
			}
			if fileRec.Unfinished || fileRec.FillFrom != tc.wantFill {
				t.Errorf("image.json: Unfinished=%v FillFrom=%q, want false, %q", fileRec.Unfinished, fileRec.FillFrom, tc.wantFill)
			}
		})
	}
}
