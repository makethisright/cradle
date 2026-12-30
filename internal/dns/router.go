package dns

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"path/filepath"
	"slices"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/render"
)

// RouterZone builds the zone of tenant's router: every network and
// service sees the names it routes, and a network also its own boxes. A
// sealed network has no link to the router, and no resolver.
func RouterZone(c *conf.Config, tenant string, portalRules ...map[string]PortalRules) Zone {
	z := Zone{Portals: map[string]Portal{}, Exits: map[string]Exit{}}
	var rules map[string]PortalRules
	if len(portalRules) > 0 {
		rules = portalRules[0]
	}
	client := func(from netip.Prefix, routes []conf.Route) Client {
		cl := Client{From: from, Names: map[string]netip.Addr{}, Mapped: map[string]Mapped{}, Identities: map[netip.Addr]string{}}
		for _, r := range routes {
			if r.IsPortal() {
				cl.Portal = r.Target
				continue
			}
			exit := c.Services[r.Target].IsExit()
			switch {
			case r.Name == "":
				cl.Default = r.Target
			case exit:
				cl.Mapped[r.Name+"."] = Mapped{c.VIPs[r], r.Target}
			default:
				cl.Names[r.Name+"."] = c.VIPs[r]
			}
		}
		return cl
	}
	for _, name := range slices.Sorted(maps.Keys(c.Portals)) {
		p := c.Portals[name]
		if conf.TenantOf(name) != tenant {
			continue
		}
		pr := rules[name]
		z.Portals[name] = Portal{
			Index: p.Index,
			Mode:  p.Mode,
			Exit:  p.Exit(),
			Allow: pr.Allow,
			Deny:  pr.Deny,
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Networks)) {
		n := c.Networks[name]
		if conf.TenantOf(name) != tenant || len(n.Routes) == 0 {
			continue
		}
		cl := client(n.Prefix(), n.Routes)
		for box, b := range c.Boxes {
			if b.Network == name {
				cl.Names[conf.NameOf(box)+"."+zone] = b.Address
				cl.Identities[b.Address] = conf.KindBox + ":" + box
			}
		}
		z.Clients = append(z.Clients, cl)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if conf.TenantOf(name) != tenant || !c.Linked(s) {
			continue
		}
		if s.IsExit() {
			z.Exits[name] = Exit{render.ExitDNS(s), render.ExitSource(s)}
		}
		if !s.Direct {
			_, end := s.Link()
			cl := client(netip.PrefixFrom(end.Addr(), 32), s.Routes)
			cl.Identities[end.Addr()] = conf.KindService + ":" + name
			z.Clients = append(z.Clients, cl)
		}
	}
	return z
}

// ResolvConf is the resolv.conf in dir for service s's units.
func ResolvConf(dir, s string) string { return filepath.Join(dir, s+".resolv.conf") }

// WriteResolvConf puts service s's resolv.conf in dir. Its nameserver is
// the router's end of s's link.
func WriteResolvConf(dir string, s *conf.Service) error {
	router, _ := s.Link()
	return publish(ResolvConf(dir, s.Name), []byte("nameserver "+router.Addr().String()+"\n"))
}

// Maps reports whether vip is the virtual IP of a name routed to an exit.
func (z Zone) Maps(vip netip.Addr) bool {
	for _, cl := range z.Clients {
		for _, m := range cl.Mapped {
			if m.VIP == vip {
				return true
			}
		}
	}
	return false
}

// answerMapped answers q, for the address of a name routed to an exit,
// with its virtual IP once that leads to the name's real address.
func (s *Server) answerMapped(ctx context.Context, z Zone, m Mapped, h dnsmessage.Header, q *dnsmessage.Question) []byte {
	// The query is our own, so the client's flags don't affect the answer.
	own := dnsmessage.Header{ID: uint16(rand.Uint32()), RecursionDesired: true}
	b := dnsmessage.NewBuilder(nil, own)
	b.StartQuestions()
	b.Question(*q)
	query, err := b.Finish()
	if err != nil {
		return reply(h, q, dnsmessage.RCodeServerFailure, nil)
	}
	rcode, addr, err := firstA(s.forward(ctx, z, m.Exit, own, q, query))
	if err == nil && addr.IsValid() {
		err = s.install(m.VIP, addr)
	}
	if err != nil {
		s.logf("%s via %s: %v", q.Name, m.Exit, err)
		return reply(h, q, dnsmessage.RCodeServerFailure, nil)
	}
	if !addr.IsValid() {
		return reply(h, q, rcode, nil)
	}
	return reply(h, q, dnsmessage.RCodeSuccess, &m.VIP)
}

// install makes vip lead to addr, unless it already does.
func (s *Server) install(vip, addr netip.Addr) error {
	if !render.Public(addr) {
		return fmt.Errorf("resolves to %s, which is not a public address", addr)
	}
	s.mapping.Lock()
	defer s.mapping.Unlock()
	if s.mapped[vip] == addr {
		return nil
	}
	if s.Map == nil {
		return errors.New("no mapping helper")
	}
	delete(s.mapped, vip) // unknown if Map fails
	if err := s.Map(vip, addr); err != nil {
		return fmt.Errorf("mapping %s to %s: %w", vip, addr, err)
	}
	if s.mapped == nil {
		s.mapped = map[netip.Addr]netip.Addr{}
	}
	s.mapped[vip] = addr
	return nil
}

// firstA returns msg's response code and the first IPv4 address among its
// answers, which is invalid if there is none.
func firstA(msg []byte) (dnsmessage.RCode, netip.Addr, error) {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil {
		return 0, netip.Addr{}, err
	}
	if h.RCode != dnsmessage.RCodeSuccess {
		return h.RCode, netip.Addr{}, nil
	}
	if err := p.SkipAllQuestions(); err != nil {
		return 0, netip.Addr{}, err
	}
	for {
		r, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			return h.RCode, netip.Addr{}, nil
		} else if err != nil {
			return 0, netip.Addr{}, err
		}
		if r.Type == dnsmessage.TypeA && r.Class == dnsmessage.ClassINET {
			a, err := p.AResource()
			return h.RCode, netip.AddrFrom4(a.A), err
		}
		if err := p.SkipAnswer(); err != nil {
			return 0, netip.Addr{}, err
		}
	}
}
