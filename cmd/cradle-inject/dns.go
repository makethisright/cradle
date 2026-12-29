package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	procNetRoute = "/proc/net/route"
	rtfUp        = 0x1
	rtfGateway   = 0x2
	udpTry       = 2 * time.Second
)

// parseDNS validates -dns and normalizes a bare IP to host:53.
// An empty string means "use the default route's gateway on port 53".
func parseDNS(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if ip, err := netip.ParseAddr(raw); err == nil {
		return net.JoinHostPort(ip.String(), "53"), nil
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("-dns %q: want an IP or host:port", raw)
	}
	return raw, nil
}

// transport returns an http.Transport that resolves upstream hostnames
// directly against dnsServer (or, when empty, the IPv4 default gateway on
// port 53), without reading /etc/resolv.conf or /etc/hosts.
func transport(dnsServer string) *http.Transport {
	return transportWith(dnsServer, procNetRoute)
}

func transportWith(dnsServer, routeFile string) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return dialer.DialContext(ctx, network, addr)
		}
		server := dnsServer
		if server == "" {
			gw, err := defaultGateway(routeFile)
			if err != nil {
				return nil, err
			}
			server = net.JoinHostPort(gw.String(), "53")
		}
		ips, err := lookupA(ctx, server, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range ips {
			c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return c, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	return tr
}

// defaultGateway reads Linux's /proc/net/route and returns the gateway IPv4
// address of the lowest-metric default route.
func defaultGateway(routeFile string) (netip.Addr, error) {
	b, err := os.ReadFile(routeFile)
	if err != nil {
		return netip.Addr{}, err
	}
	var (
		best       netip.Addr
		bestMetric int
	)
	for i, line := range strings.Split(string(b), "\n") {
		if i == 0 {
			continue // header
		}
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&(rtfUp|rtfGateway) != rtfUp|rtfGateway {
			continue
		}
		gwHex, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || gwHex == 0 {
			continue
		}
		metric, err := strconv.Atoi(f[6])
		if err != nil {
			continue
		}
		var ipBytes [4]byte
		binary.NativeEndian.PutUint32(ipBytes[:], uint32(gwHex))
		gw := netip.AddrFrom4(ipBytes)
		if !best.IsValid() || metric < bestMetric {
			best = gw
			bestMetric = metric
		}
	}
	if !best.IsValid() {
		return netip.Addr{}, fmt.Errorf("no IPv4 default gateway in %s", routeFile)
	}
	return best, nil
}

// lookupA resolves host's IPv4 addresses directly against server (host:port)
// over UDP, retrying once and falling back to TCP on truncation.
func lookupA(ctx context.Context, server, host string) ([]netip.Addr, error) {
	fqdn := host
	if !strings.HasSuffix(fqdn, ".") {
		fqdn += "."
	}
	name, err := dnsmessage.NewName(fqdn)
	if err != nil {
		return nil, fmt.Errorf("lookup %s: %w", host, err)
	}
	id := uint16(rand.Uint32())
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	b.StartQuestions()
	if err := b.Question(dnsmessage.Question{
		Name:  name,
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		return nil, fmt.Errorf("lookup %s: %w", host, err)
	}
	query, err := b.Finish()
	if err != nil {
		return nil, fmt.Errorf("lookup %s: %w", host, err)
	}

	var ans []byte
	for range 2 {
		if ans, err = exchangeDNS(ctx, "udp", server, query); err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("lookup %s via %s: %w", host, server, err)
	}
	if len(ans) > 2 && ans[2]&0x02 != 0 { // TC bit set
		ans, err = exchangeDNS(ctx, "tcp", server, query)
		if err != nil {
			return nil, fmt.Errorf("lookup %s via %s (tcp): %w", host, server, err)
		}
	}

	var p dnsmessage.Parser
	h, err := p.Start(ans)
	if err != nil {
		return nil, fmt.Errorf("lookup %s via %s: %w", host, server, err)
	}
	if h.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("lookup %s via %s: %s", host, server, h.RCode)
	}
	if err := p.SkipAllQuestions(); err != nil {
		return nil, fmt.Errorf("lookup %s via %s: %w", host, server, err)
	}
	var addrs []netip.Addr
	for {
		r, err := p.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("lookup %s via %s: %w", host, server, err)
		}
		if r.Type == dnsmessage.TypeA && r.Class == dnsmessage.ClassINET {
			a, err := p.AResource()
			if err != nil {
				return nil, fmt.Errorf("lookup %s via %s: %w", host, server, err)
			}
			addrs = append(addrs, netip.AddrFrom4(a.A))
			continue
		}
		if err := p.SkipAnswer(); err != nil {
			return nil, fmt.Errorf("lookup %s via %s: %w", host, server, err)
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("lookup %s via %s: no A records", host, server)
	}
	return addrs, nil
}

func exchangeDNS(ctx context.Context, network, server string, query []byte) ([]byte, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, network, server)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	if try := time.Now().Add(udpTry); network == "udp" && try.Before(deadline) {
		deadline = try
	}
	c.SetDeadline(deadline)

	var ans []byte
	if network == "udp" {
		if _, err := c.Write(query); err != nil {
			return nil, err
		}
		buf := make([]byte, 65535)
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		ans = buf[:n]
	} else {
		msg := append(binary.BigEndian.AppendUint16(nil, uint16(len(query))), query...)
		if _, err := c.Write(msg); err != nil {
			return nil, err
		}
		var size [2]byte
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return nil, err
		}
		ans = make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(c, ans); err != nil {
			return nil, err
		}
	}
	if len(ans) < 12 || len(query) < 2 || ans[0] != query[0] || ans[1] != query[1] || ans[2]&0x80 == 0 {
		return nil, errors.New("DNS answer is short, not a response, or has the wrong ID")
	}
	return ans, nil
}
