package egress

import (
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/nftables"

	"github.com/makethisright/cradle/internal/core"
)

// TestSets runs itself again in a network namespace of its own.
func TestSets(t *testing.T) {
	const inside = "CRADLE_TEST_IN_NETNS"
	if os.Getenv(inside) == "" {
		if _, err := exec.LookPath("nft"); err != nil {
			t.Skip("nft not installed")
		}
		if err := exec.Command("unshare", "--user", "--map-root-user", "--net", "true").Run(); err != nil {
			t.Skip("no user namespace is available")
		}
		cmd := exec.Command("unshare", "--user", "--map-root-user", "--net", os.Args[0], "-test.run=^TestSets$", "-test.v")
		cmd.Env = append(os.Environ(), inside+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}

	const set = "p0_allowed"
	nft := exec.Command("nft", "-f", "-")
	nft.Stdin = strings.NewReader("table inet router {\n\tset " + set + " {\n\t\ttype ipv4_addr . ipv4_addr\n\t\tflags dynamic,timeout\n\t\ttimeout 86400s\n\t\tsize 65536\n\t}\n}\n")
	if out, err := nft.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	pairs := func(from, to int) []core.PortalAllowedPair {
		var out []core.PortalAllowedPair
		for i := from; i < to; i++ {
			out = append(out, core.PortalAllowedPair{
				ClientIP: netip.MustParseAddr("10.44.0.3"),
				DestIP:   netip.AddrFrom4([4]byte{93, byte(i >> 16), byte(i >> 8), byte(i)}),
			})
		}
		return out
	}
	s := &Sets{}
	for _, tc := range []struct {
		name  string
		pairs []core.PortalAllowedPair
	}{
		{"few", pairs(0, 10)},
		{"overlapping", pairs(5, 20)},
		{"full", pairs(0, 65536)},
		{"other addresses in a full set", pairs(65000, 65000+65536)},
		{"repeated", append(pairs(0, 10), pairs(0, 10)...)},
		{"none", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.Sync(set, tc.pairs); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{}
			for _, p := range tc.pairs {
				want[string(pairKey(p))] = true
			}
			var got []nftables.SetElement
			if err := s.use(func(c *nftables.Conn) (err error) {
				got, err = c.GetSetElements(portalSet(set))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Errorf("%d pairs, want %d", len(got), len(want))
			}
			for _, e := range got {
				if !want[string(e.Key)] {
					t.Fatalf("has %v", e.Key)
				}
			}
		})
	}
}
