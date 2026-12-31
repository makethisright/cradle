package main

import (
	"errors"
	"os/exec"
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
	plugins := []string{"credential", "export", "mcp", "metrics", "panel", "proxy/plugin", "secret", "serviceweb", "servicetype/github", "servicetype/inject"}
	for _, pkg := range append([]string{"core/...", "server"}, plugins...) {
		out, err := exec.Command("go", "list", "-deps", internal+pkg).Output()
		if err != nil {
			t.Fatal(err)
		}
		deps := strings.Fields(string(out))
		for _, p := range plugins {
			if p != pkg && slices.Contains(deps, internal+p) {
				t.Errorf("%s imports %s", pkg, p)
			}
		}
	}
}
