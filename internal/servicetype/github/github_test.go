package github_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/servicetype/github"
)

func build(settings ...string) (*conf.Service, []conf.Problem) {
	o := conf.Object{Kind: conf.KindService, Name: "github.default", Settings: []conf.Setting{{Key: "Type", Value: "github"}}}
	for _, s := range settings {
		k, v, _ := strings.Cut(s, "=")
		o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
	}
	c, probs := conf.Build([]conf.Object{o}, github.Type)
	return c.Services["github.default"], probs
}

func TestProcess(t *testing.T) {
	files := map[string]string{"-client-secret-file": "/etc/gh-secret"}
	hosts := []string{"github.com", "api.github.com", "uploads.github.com"}
	for _, c := range []struct {
		name            string
		settings        []string
		args            []string
		defaultHostFlag string
	}{
		{
			name:            "defaults",
			args:            []string{"-http", ":80", "-https", ":443", "-client-id", "Ov23li123456"},
			defaultHostFlag: "-host",
		},
		{
			name:            "all",
			settings:        []string{"Scopes=repo,read:org workflow", "Host=GH.Example.Internal."},
			args:            []string{"-http", ":80", "-https", ":443", "-client-id", "Ov23li123456", "-scopes", "repo read:org workflow", "-host", "gh.example.internal"},
			defaultHostFlag: "",
		},
		{
			name:            "none scopes",
			settings:        []string{"Scopes=none"},
			args:            []string{"-http", ":80", "-https", ":443", "-client-id", "Ov23li123456", "-scopes", "none"},
			defaultHostFlag: "-host",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, probs := build(append(c.settings, "ClientID=Ov23li123456", "ClientSecretFile=/etc/gh-secret")...)
			if len(probs) > 0 {
				t.Fatal(probs)
			}
			want := &conf.Process{
				Program:         "cradle-github",
				Args:            c.args,
				Files:           files,
				Hosts:           hosts,
				OwnDNS:          true,
				StateFlag:       "-state-dir",
				WebFlag:         "-web-socket",
				DefaultHostFlag: c.defaultHostFlag,
			}
			if !reflect.DeepEqual(s.Process, want) {
				t.Errorf("got %+v, want %+v", s.Process, want)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	const id, secret = "ClientID=Ov23li123456", "ClientSecretFile=/etc/gh-secret"
	for _, c := range []struct {
		name     string
		settings []string
		want     string
	}{
		{"no client id", []string{secret}, "needs ClientID="},
		{"no secret", []string{id}, "needs ClientSecretFile="},
		{"bad client id", []string{"ClientID=has space", secret}, "want a GitHub OAuth client ID"},
		{"bad scopes", []string{id, secret, "Scopes=repo;bad"}, "want valid GitHub OAuth scope names"},
		{"empty scopes", []string{id, secret, "Scopes=,,,"}, "want comma- or space-separated"},
		{"bad host", []string{id, secret, "Host=not_a_host"}, "want a full DNS name"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, probs := build(c.settings...); len(probs) != 1 || !strings.Contains(probs[0].Error(), c.want) {
				t.Errorf("got %v, want %q", probs, c.want)
			}
		})
	}
}

func TestCheckFile(t *testing.T) {
	var check func([]byte) error
	for _, s := range github.Type.Settings {
		if s.Key == "ClientSecretFile" {
			check = s.CheckFile
		}
	}
	if check == nil {
		t.Fatal("ClientSecretFile has no CheckFile")
	}
	if err := check([]byte("secret-value\n")); err != nil {
		t.Errorf("valid secret rejected: %v", err)
	}
	for _, bad := range []string{"", "\n", "line1\nline2\n"} {
		if err := check([]byte(bad)); err == nil {
			t.Errorf("bad secret %q accepted", bad)
		}
	}
}
