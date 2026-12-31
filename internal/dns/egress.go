package dns

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/render"
)

// Lookup is what a client learns from a portal-evaluated DNS answer.
type Lookup struct {
	Portal      string       `json:"portal"`
	From        netip.Addr   `json:"from"`
	Name        string       `json:"name"`
	Type        string       `json:"type"`
	Addresses   []netip.Addr `json:"addresses,omitempty"`
	Verdict     string       `json:"verdict"` // allowed, audited, denied
	MatchedRule string       `json:"matchedRule,omitempty"`
	DurationMs  float64      `json:"durationMs,omitempty"`
}

// longestTTL makes an address leave a client's cache well before it leaves
// the router's portal set.
const longestTTL = uint32(render.ResolvedFor / 2 / time.Second)

// maxAddresses is more than any useful answer has. Without a limit, one box
// could make the helper busy with thousands of addresses, while the others
// wait.
const maxAddresses = 64

// firefoxCanary is the name that Firefox looks up to learn whether it may
// use its own resolver. It uses the system's if the name doesn't exist.
const firefoxCanary = "use-application-dns.net."

// resolvePortal evaluates q against client's portal, forwards allowed/audited
// queries through the portal's exit, and reports the lookup to cradle-egress.
func (s *Server) resolvePortal(ctx context.Context, z Zone, client *Client, from netip.Addr, h dnsmessage.Header, q *dnsmessage.Question, query []byte) []byte {
	start := time.Now()
	domain := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
	qtype := strings.TrimPrefix(q.Type.String(), "Type")

	portal, ok := z.Portals[client.Portal]
	if !ok || portal.Exit == "" {
		s.reportLookup(Lookup{
			Portal: client.Portal, From: from, Name: domain, Type: qtype,
			Verdict: conf.VerdictDenied, DurationMs: float64(time.Since(start).Microseconds()) / 1000,
		})
		return reply(h, q, dnsmessage.RCodeRefused, nil)
	}

	verdict, matched := conf.MatchPortalLists(domain, portal.Allow, portal.Deny, portal.Mode)
	if verdict == conf.VerdictDenied {
		s.reportLookup(Lookup{
			Portal: client.Portal, From: from, Name: domain, Type: qtype,
			Verdict: conf.VerdictDenied, MatchedRule: matched,
			DurationMs: float64(time.Since(start).Microseconds()) / 1000,
		})
		return reply(h, q, dnsmessage.RCodeRefused, nil)
	}

	ans := s.forward(ctx, z, portal.Exit, h, q, query)
	if ans == nil {
		return nil
	}
	capped, addrs, err := learn(ans)
	if err == nil {
		ans = capped
	}
	durMs := float64(time.Since(start).Microseconds()) / 1000
	if s.Resolved == nil {
		err = errors.Join(err, errors.New("no egress helper"))
	} else {
		err = errors.Join(err, s.Resolved(Lookup{
			Portal: client.Portal, From: from, Name: domain, Type: qtype,
			Addresses: addrs, Verdict: verdict, MatchedRule: matched, DurationMs: durMs,
		}))
	}
	if err != nil {
		s.logf("reporting %s %s for %s on portal %s: %v", q.Name, q.Type, from, client.Portal, err)
		if portal.Mode == conf.Enforce {
			return reply(h, q, dnsmessage.RCodeServerFailure, nil)
		}
	}
	return ans
}

func (s *Server) reportLookup(l Lookup) {
	if s.Resolved == nil {
		return
	}
	if err := s.Resolved(l); err != nil {
		s.logf("reporting denied %s %s for %s on portal %s: %v", l.Name, l.Type, l.From, l.Portal, err)
	}
}

// learn returns msg with no TTL over longestTTL, and every IPv4 address in
// it. If there are more than maxAddresses, it returns the first ones and an
// error.
func learn(msg []byte) ([]byte, []netip.Addr, error) {
	addrs, lowered := []netip.Addr{}, false
	var m dnsmessage.Message
	if err := m.Unpack(msg); err != nil {
		return nil, addrs, err
	}
	for _, section := range [][]dnsmessage.Resource{m.Answers, m.Authorities, m.Additionals} {
		for i := range section {
			r := &section[i]
			if r.Header.Type == dnsmessage.TypeOPT {
				continue // its TTL field holds flags
			}
			if r.Header.TTL > longestTTL {
				r.Header.TTL, lowered = longestTTL, true
			}
			switch b := r.Body.(type) {
			case *dnsmessage.AResource:
				addrs = append(addrs, netip.AddrFrom4(b.A))
			case *dnsmessage.SVCBResource:
				addrs = append(addrs, hints(b)...)
			case *dnsmessage.HTTPSResource:
				addrs = append(addrs, hints(&b.SVCBResource)...)
			}
		}
	}
	if len(addrs) > maxAddresses {
		return nil, addrs[:maxAddresses], fmt.Errorf("%d addresses", len(addrs))
	}
	if !lowered {
		return msg, addrs, nil
	}
	msg, err := m.Pack()
	return msg, addrs, err
}

// hints is the IPv4 addresses that r suggests to connect to.
func hints(r *dnsmessage.SVCBResource) []netip.Addr {
	v, _ := r.GetParam(dnsmessage.SVCParamIPv4Hint)
	var out []netip.Addr
	for ; len(v) >= 4; v = v[4:] {
		out = append(out, netip.AddrFrom4([4]byte(v)))
	}
	return out
}

// ClientIdentity returns the canonical client label ("box:<name>" or
// "service:<name>") for source IP addr, or "" if unknown.
func (z Zone) ClientIdentity(addr netip.Addr) string {
	for _, cl := range z.Clients {
		if id, ok := cl.Identities[addr]; ok {
			return id
		}
	}
	return ""
}
