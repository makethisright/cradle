package egress

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/nftables"

	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/render"
)

// UnresolvedEntry is one direct-to-IP connection recorded in a portal's
// unresolved nftables set.
type UnresolvedEntry struct {
	ClientIP netip.Addr
	DestIP   netip.Addr
	Protocol string
	Port     uint16
}

// Sets manipulates portal sets in table inet router of the current netns
// (cradle-rt-<tenant>).
type Sets struct {
	mu sync.Mutex
	c  *nftables.Conn
}

func (s *Sets) use(f func(*nftables.Conn) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.c == nil {
		c, err := nftables.New(nftables.AsLasting())
		if err != nil {
			return err
		}
		s.c = c
	}
	err := f(s.c)
	if err != nil {
		old := s.c
		s.c = nil
		go old.CloseLasting()
	}
	return err
}

func portalSet(name string) *nftables.Set {
	return &nftables.Set{
		Table:      &nftables.Table{Name: render.MappingTable, Family: nftables.TableFamilyINet},
		Name:       name,
		HasTimeout: true,
	}
}

func pairKey(p core.PortalAllowedPair) []byte {
	var k [8]byte
	c := p.ClientIP.As4()
	d := p.DestIP.As4()
	copy(k[0:4], c[:])
	copy(k[4:8], d[:])
	return k[:]
}

// Allow adds (client_ip . dest_ip) pairs to setName, refreshing timeouts on
// existing entries in one netlink transaction.
func (s *Sets) Allow(setName string, pairs []core.PortalAllowedPair) error {
	if len(pairs) == 0 {
		return nil
	}
	st := portalSet(setName)
	entries := make([]nftables.SetElement, 0, len(pairs))
	for _, p := range pairs {
		entries = append(entries, nftables.SetElement{Key: pairKey(p)})
	}
	return s.use(func(c *nftables.Conn) error {
		if err := c.SetAddElements(st, entries); err != nil {
			return err
		}
		if err := c.SetDeleteElements(st, entries); err != nil {
			return err
		}
		if err := c.SetAddElements(st, entries); err != nil {
			return err
		}
		return c.Flush()
	})
}

// maxPerMessage keeps a netlink message well below the 64 KiB that its list of
// elements can have.
const maxPerMessage = 1000

// Sync makes setName hold exactly pairs. It removes what is gone first, and
// never the pairs that stay, so that their new connections aren't dropped
// meanwhile.
func (s *Sets) Sync(setName string, pairs []core.PortalAllowedPair) error {
	st := portalSet(setName)
	missing := make(map[string]bool, len(pairs))
	for _, p := range pairs {
		missing[string(pairKey(p))] = true
	}
	return s.use(func(c *nftables.Conn) error {
		have, err := c.GetSetElements(st)
		if err != nil {
			return err
		}
		var gone, added []nftables.SetElement
		for _, e := range have {
			if k := string(e.Key); missing[k] {
				delete(missing, k)
			} else {
				gone = append(gone, nftables.SetElement{Key: e.Key})
			}
		}
		for k := range missing {
			added = append(added, nftables.SetElement{Key: []byte(k)})
		}
		for part := range slices.Chunk(gone, maxPerMessage) {
			// Deleting one that timed out meanwhile would fail.
			if err := c.SetAddElements(st, part); err != nil {
				return err
			}
			if err := c.SetDeleteElements(st, part); err != nil {
				return err
			}
			if err := c.Flush(); err != nil {
				return err
			}
		}
		for part := range slices.Chunk(added, maxPerMessage) {
			if err := c.SetAddElements(st, part); err != nil {
				return err
			}
			if err := c.Flush(); err != nil {
				return err
			}
		}
		return nil
	})
}

// Unresolved reads all entries from a portal's unresolved set. Returns
// fs.ErrNotExist if the set does not exist.
func (s *Sets) Unresolved(setName string) (map[UnresolvedEntry]time.Time, error) {
	st := portalSet(setName)
	var entries []nftables.SetElement
	missing := false
	err := s.use(func(c *nftables.Conn) error {
		if _, err := c.GetSetByName(st.Table, st.Name); errors.Is(err, fs.ErrNotExist) {
			missing = true
			return nil
		} else if err != nil {
			return err
		}
		var err error
		entries, err = c.GetSetElements(st)
		return err
	})
	if missing {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := map[UnresolvedEntry]time.Time{}
	for _, e := range entries {
		// Key is ipv4_addr . ipv4_addr . inet_proto . inet_service, each padded to 4 bytes.
		if len(e.Key) != 16 {
			continue
		}
		u := UnresolvedEntry{
			ClientIP: netip.AddrFrom4([4]byte(e.Key[0:4])),
			DestIP:   netip.AddrFrom4([4]byte(e.Key[4:8])),
			Protocol: protocol(e.Key[8]),
			Port:     binary.BigEndian.Uint16(e.Key[12:14]),
		}
		age := render.UnresolvedFor - e.Expires
		out[u] = now.Add(-age)
	}
	return out, nil
}

func protocol(n byte) string {
	switch n {
	case 1:
		return "icmp"
	case 6:
		return "tcp"
	case 17:
		return "udp"
	}
	return strconv.Itoa(int(n))
}
