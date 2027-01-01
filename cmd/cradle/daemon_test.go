package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.uber.org/fx"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
)

// The daemon has what each of its parts needs, also without its plugins.
func TestDaemonParts(t *testing.T) {
	validate := func(plugins ...fx.Option) {
		t.Helper()
		if err := fx.ValidateApp(fx.NopLogger, fx.Supply(daemonOptions{}), daemonCore(), fx.Options(plugins...)); err != nil {
			t.Error(err)
		}
	}
	validate()
	validate(daemonPlugins()...)
	for i := range daemonPlugins() {
		validate(slices.Delete(daemonPlugins(), i, i+1)...)
	}
}

// Only the images of new boxes are pulled, and a change doesn't wait for them.
func TestPullImages(t *testing.T) {
	state := func(names ...string) *core.State {
		st := &core.State{Config: &conf.Config{Boxes: map[string]*conf.Box{}}}
		for _, n := range names {
			st.Config.Boxes[n] = &conf.Box{Name: n}
		}
		return st
	}
	pulled := make(chan string) // each pull hangs until the change is done
	ob := pullImages(func(b *conf.Box) error {
		pulled <- b.Name
		return errors.New("offline")
	})
	for _, ev := range []*core.Event{
		{Before: state("a"), After: state("a")},
		{Before: state("a", "b"), After: state("a")},
		{Before: state("a"), After: state("a", "c")},
	} {
		if err := ob.Changed(ev); err != nil {
			t.Fatal(err)
		}
	}
	if got := <-pulled; got != "c" {
		t.Errorf("pulled the image of %s, want c", got)
	}
}

// Plugins import the core, but the core no plugin, and no plugin another one.
// The same is true for service types.
func TestImports(t *testing.T) {
	const internal = "github.com/makethisright/cradle/internal/"

	cmd := exec.Command("go", "list", "-export", "-json", "-deps", internal+"...")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("%v:\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}

	exports := map[string]string{}
	deps := map[string][]string{}
	var internalPkgs []string
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			ImportPath string
			Export     string
			Deps       []string
		}
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		exports[p.ImportPath] = p.Export
		if strings.HasPrefix(p.ImportPath, internal) {
			deps[p.ImportPath] = p.Deps
			internalPkgs = append(internalPkgs, p.ImportPath)
		}
	}

	imp := importer.ForCompiler(token.NewFileSet(), "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(exports[path])
	})
	corePkg, err := imp.Import(internal + "core")
	if err != nil {
		t.Fatal(err)
	}
	pluginIface := corePkg.Scope().Lookup("Plugin").Type().Underlying().(*types.Interface)
	confPkg, err := imp.Import(internal + "conf")
	if err != nil {
		t.Fatal(err)
	}
	serviceType := confPkg.Scope().Lookup("ServiceType").Type()

	pluginSet := map[string]bool{}
	for _, path := range internalPkgs {
		if strings.HasPrefix(path, internal+"servicetype/") {
			pluginSet[path] = true
			continue
		}
		if path == internal+"core" || path == internal+"conf" {
			continue
		}
		pkg, err := imp.Import(path)
		if err != nil {
			t.Fatalf("import %s: %v", path, err)
		}
		if isPluginOrServiceType(pkg, pluginIface, serviceType) {
			pluginSet[path] = true
		}
	}
	for _, st := range serviceTypes {
		if pkg := funcPkg(st.Process); strings.HasPrefix(pkg, internal) {
			pluginSet[pkg] = true
		}
	}
	if len(pluginSet) == 0 {
		t.Fatal("discovered no plugins or service types")
	}

	var plugins []string
	for p := range pluginSet {
		plugins = append(plugins, p)
	}
	slices.Sort(plugins)
	short := make([]string, len(plugins))
	for i, p := range plugins {
		short[i] = strings.TrimPrefix(p, internal)
	}
	t.Logf("checked plugins and service types: %s", strings.Join(short, ", "))

	var checked []string
	for _, path := range internalPkgs {
		if path == internal+"core" || strings.HasPrefix(path, internal+"core/") || path == internal+"server" || pluginSet[path] {
			checked = append(checked, path)
		}
	}
	for _, pkg := range checked {
		for _, p := range plugins {
			if p != pkg && slices.Contains(deps[pkg], p) {
				t.Errorf("%s imports %s", strings.TrimPrefix(pkg, internal), strings.TrimPrefix(p, internal))
			}
		}
	}
}

func isPluginOrServiceType(pkg *types.Package, pluginIface *types.Interface, serviceType types.Type) bool {
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		switch obj := obj.(type) {
		case *types.TypeName:
			if _, ok := obj.Type().Underlying().(*types.Interface); ok {
				continue
			}
			if types.Implements(obj.Type(), pluginIface) || types.Implements(types.NewPointer(obj.Type()), pluginIface) {
				return true
			}
		case *types.Var:
			if types.Identical(obj.Type(), serviceType) || types.Implements(obj.Type(), pluginIface) {
				return true
			}
		case *types.Func:
			results := obj.Type().(*types.Signature).Results()
			for i := range results.Len() {
				rt := results.At(i).Type()
				if types.Identical(rt, serviceType) || types.Identical(rt, types.NewPointer(serviceType)) || types.Implements(rt, pluginIface) {
					return true
				}
			}
		}
	}
	return false
}

func funcPkg(fn any) string {
	if fn == nil {
		return ""
	}
	name := runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
	if i := strings.LastIndex(name, "/"); i >= 0 {
		if dot := strings.Index(name[i:], "."); dot >= 0 {
			return name[:i+dot]
		}
	}
	return ""
}
