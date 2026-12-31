package dns

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cradle/internal/conf"
)

func pack(t *testing.T, m dnsmessage.Message) []byte {
	t.Helper()
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLearn(t *testing.T) {
	name := dnsmessage.MustNewName("a.example.com.")
	header := func(typ dnsmessage.Type, ttl uint32) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: name, Type: typ, Class: dnsmessage.ClassINET, TTL: ttl}
	}
	const week, flags = 7 * 24 * 3600, 1 << 31
	https := &dnsmessage.HTTPSResource{SVCBResource: dnsmessage.SVCBResource{Priority: 1, Target: name}}
	https.SetParam(dnsmessage.SVCParamIPv4Hint, []byte{1, 0, 0, 3, 1, 0, 0, 4})
	msg := pack(t, dnsmessage.Message{
		Header: dnsmessage.Header{ID: 7, Response: true},
		Answers: []dnsmessage.Resource{
			{Header: header(dnsmessage.TypeCNAME, week), Body: &dnsmessage.CNAMEResource{CNAME: name}},
			{Header: header(dnsmessage.TypeA, 60), Body: &dnsmessage.AResource{A: [4]byte{1, 0, 0, 1}}},
			{Header: header(dnsmessage.TypeHTTPS, 60), Body: https},
		},
		Additionals: []dnsmessage.Resource{
			{Header: header(dnsmessage.TypeA, week), Body: &dnsmessage.AResource{A: [4]byte{1, 0, 0, 2}}},
			{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("."), Type: dnsmessage.TypeOPT, TTL: flags}, Body: &dnsmessage.OPTResource{}},
		},
	})

	got, addrs, err := learn(msg)
	if err != nil {
		t.Fatal(err)
	}
	var want []netip.Addr
	for _, a := range []string{"1.0.0.1", "1.0.0.3", "1.0.0.4", "1.0.0.2"} {
		want = append(want, netip.MustParseAddr(a))
	}
	if !slices.Equal(addrs, want) {
		t.Errorf("addresses %v, want %v", addrs, want)
	}
	var m dnsmessage.Message
	if err := m.Unpack(got); err != nil {
		t.Fatal(err)
	}
	var ttls []uint32
	for _, r := range append(m.Answers, m.Additionals...) {
		ttls = append(ttls, r.Header.TTL)
	}
	if want := []uint32{longestTTL, 60, 60, longestTTL, flags}; !slices.Equal(ttls, want) || m.ID != 7 {
		t.Errorf("ID %d, TTLs %v, want 7, %v", m.ID, ttls, want)
	}
}

func TestLearnTooMany(t *testing.T) {
	name := dnsmessage.MustNewName("a.example.com.")
	https := &dnsmessage.HTTPSResource{SVCBResource: dnsmessage.SVCBResource{Priority: 1, Target: name}}
	https.SetParam(dnsmessage.SVCParamIPv4Hint, make([]byte, 4*(maxAddresses+1)))
	if _, addrs, err := learn(pack(t, dnsmessage.Message{Answers: []dnsmessage.Resource{
		{Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET}, Body: https},
	}})); err == nil || len(addrs) != maxAddresses {
		t.Errorf("%d addresses, error %v", len(addrs), err)
	}
}

func TestReport(t *testing.T) {
	ask := func(r *routerServer, from netip.Addr, name string) dnsmessage.RCode {
		q := dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
		query := pack(t, dnsmessage.Message{Header: dnsmessage.Header{RecursionDesired: true}, Questions: []dnsmessage.Question{q}})
		var m dnsmessage.Message
		if err := m.Unpack(r.Answer(context.Background(), from, query)); err != nil {
			t.Fatal(err)
		}
		return m.RCode
	}
	saveZone := func(r *routerServer) {
		data, err := json.Marshal(r.zone)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.File, data, 0o644); err != nil {
			t.Fatal(err)
		}
		r.Server = &Server{File: r.File, Forward: r.Forward, Resolved: r.Resolved}
	}

	r := newRouterServer(t)
	r.answers["direct.default Example.com."] = "1.0.0.1"
	r.answers["direct.default example.com."] = "1.0.0.1"
	r.answers["direct.default sub.example.com."] = "1.0.0.2"
	r.answers["direct.default ads.example.com."] = "1.0.0.3"
	var got []Lookup
	var fail error
	r.Resolved = func(l Lookup) error { got = append(got, l); return fail }

	// Without a portal, lookups bypass reporting and enforcement completely.
	if rcode := ask(r, devBox, "Example.com."); rcode != dnsmessage.RCodeSuccess || len(got) != 0 {
		t.Fatalf("bypass: rcode=%v, reported=%v", rcode, got)
	}

	// Route devBox's network through a portal in audit mode with explicit deny.
	r.zone.Portals = map[string]Portal{
		"web-egress.default": {
			Index: 0,
			Mode:  conf.Audit,
			Exit:  "direct.default",
			Allow: []string{"*.example.com"},
			Deny:  []string{"ads.example.com"},
		},
	}
	for i := range r.zone.Clients {
		if r.zone.Clients[i].From.Contains(devBox) {
			r.zone.Clients[i].Default = ""
			r.zone.Clients[i].Portal = "web-egress.default"
		}
	}
	saveZone(r)

	// Unmatched apex in audit mode -> audited + allowed through.
	if rcode := ask(r, devBox, "Example.com."); rcode != dnsmessage.RCodeSuccess {
		t.Errorf("audit unmatched: got %v", rcode)
	}
	// Wildcard allow -> allowed.
	if rcode := ask(r, devBox, "sub.example.com."); rcode != dnsmessage.RCodeSuccess {
		t.Errorf("wildcard allow: got %v", rcode)
	}
	// Explicit deny blocks even in audit mode.
	if rcode := ask(r, devBox, "ads.example.com."); rcode != dnsmessage.RCodeRefused {
		t.Errorf("explicit deny in audit: got %v", rcode)
	}
	// Firefox canary returns NXDOMAIN and is not logged as portal traffic.
	if rcode := ask(r, devBox, firefoxCanary); rcode != dnsmessage.RCodeNameError {
		t.Errorf("Firefox canary: got %v", rcode)
	}
	if len(got) != 3 {
		t.Fatalf("got %d lookups, want 3: %+v", len(got), got)
	}
	if got[0].Verdict != conf.VerdictAudited || got[0].Name != "example.com" || !reflect.DeepEqual(got[0].Addresses, []netip.Addr{netip.MustParseAddr("1.0.0.1")}) {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].Verdict != conf.VerdictAllowed || got[1].MatchedRule != "*.example.com" {
		t.Errorf("got[1] = %+v", got[1])
	}
	if got[2].Verdict != conf.VerdictDenied || got[2].MatchedRule != "ads.example.com" {
		t.Errorf("got[2] = %+v", got[2])
	}

	// A failed helper report fails the lookup only in enforce mode.
	fail = errors.New("no set")
	if rcode := ask(r, devBox, "example.com."); rcode != dnsmessage.RCodeSuccess {
		t.Errorf("audit helper failure: got %v", rcode)
	}
	p := r.zone.Portals["web-egress.default"]
	p.Mode = conf.Enforce
	r.zone.Portals["web-egress.default"] = p
	saveZone(r)
	// Unmatched domain is REFUSED in enforce mode.
	if rcode := ask(r, devBox, "example.com."); rcode != dnsmessage.RCodeRefused {
		t.Errorf("enforce unmatched: got %v", rcode)
	}
	// Allowed domain fails with SERVFAIL when helper errors in enforce mode.
	if rcode := ask(r, devBox, "sub.example.com."); rcode != dnsmessage.RCodeServerFailure {
		t.Errorf("enforce helper failure: got %v", rcode)
	}

	// A service bypassing portals isn't reported.
	got = nil
	fail = nil
	r.answers["mullvad.default example.com."] = "1.0.0.1"
	service := r.zone.Clients[slices.IndexFunc(r.zone.Clients, func(c Client) bool { return c.Default == "mullvad.default" })].From.Addr()
	if rcode := ask(r, service, "example.com."); rcode != dnsmessage.RCodeSuccess || len(got) > 0 {
		t.Errorf("service bypass: got %v, reported %v", rcode, got)
	}
}
