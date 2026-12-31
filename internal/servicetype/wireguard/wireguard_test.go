package wireguard_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/servicetype/wireguard"
)

func build(settings ...string) (*conf.Service, []conf.Problem) {
	o := conf.Object{Kind: conf.KindService, Name: "vpn.default", Settings: []conf.Setting{{Key: "Type", Value: "wireguard"}}}
	for _, s := range settings {
		k, v, _ := strings.Cut(s, "=")
		o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
	}
	c, probs := conf.Build([]conf.Object{o}, wireguard.Type)
	return c.Services["vpn.default"], probs
}

func TestProcess(t *testing.T) {
	s, probs := build("ConfigFile=secret:mullvad", "DNS=10.64.0.1")
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	if !s.IsExit() || s.Exit != "wg0" || s.DNS != "10.64.0.1" || s.RouteName() != conf.DefaultRoute {
		t.Fatalf("got Exit=%q DNS=%q RouteName=%q", s.Exit, s.DNS, s.RouteName())
	}
	want := &conf.Process{
		Program:  "cradle-wg",
		Args:     []string{"up", "wg0"},
		Stop:     []string{"down", "wg0"},
		Files:    map[string]string{"config": conf.SecretsDir + "/default/mullvad"},
		NetAdmin: true,
	}
	if !reflect.DeepEqual(s.Process, want) {
		t.Errorf("got %+v, want %+v", s.Process, want)
	}
}

func TestErrors(t *testing.T) {
	for _, c := range []struct {
		name     string
		settings []string
		want     string
	}{
		{"no config", nil, "needs ConfigFile="},
		{"explicit exit", []string{"ConfigFile=secret:mullvad", "Exit=wg1"}, "has no Unit= or Exit="},
		{"bad dns", []string{"ConfigFile=secret:mullvad", "DNS=nope"}, "want an IPv4 address"},
		{"ipv6 dns", []string{"ConfigFile=secret:mullvad", "DNS=2001:4860:4860::8888"}, "want an IPv4 address"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, probs := build(c.settings...); len(probs) != 1 || !strings.Contains(probs[0].Error(), c.want) {
				t.Errorf("got %v, want %q", probs, c.want)
			}
		})
	}
}

func TestCheckFile(t *testing.T) {
	check := wireguard.Type.Settings[0].CheckFile
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	if err := check([]byte("[Interface]\nPrivateKey = " + key + "\nAddress = 10.64.0.2/32\n\n[Peer]\nPublicKey = " + key + "\nAllowedIPs = 0.0.0.0/0\nEndpoint = 1.2.3.4:51820\n")); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, bad := range []string{
		"",
		"[Interface]\nPrivateKey = K\n",
		"[Interface]\nAddress = 10.64.0.2/32\nPostUp = echo hi\n",
		"[Interface]\nPrivateKey = K\nAddress = 10.64.0.2/32\n\n[Peer]\nPublicKey = " + key + "\n",
	} {
		if err := check([]byte(bad)); err == nil {
			t.Errorf("accepted invalid config %q", bad)
		}
	}
}
