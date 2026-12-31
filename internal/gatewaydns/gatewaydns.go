// Package gatewaydns makes HTTP clients ask the default gateway for names, which
// is the router's resolver in a service's netns.
package gatewaydns

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	procNetRoute = "/proc/net/route"
	rtfUp        = 0x1
	rtfGateway   = 0x2
)

// ParseServer validates -dns and normalizes a bare IP to host:53.
// An empty string means "use the default route's gateway on port 53".
func ParseServer(raw string) (string, error) {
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

// Transport returns an http.Transport that sends its DNS queries to
// dnsServer or, when that is empty, to the IPv4 default gateway on port 53,
// whatever nameserver /etc/resolv.conf has. /etc/hosts still applies.
func Transport(dnsServer string) *http.Transport {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			server := dnsServer
			if server == "" {
				gw, err := defaultGateway(procNetRoute)
				if err != nil {
					return nil, err
				}
				server = net.JoinHostPort(gw.String(), "53")
			}
			var d net.Dialer
			return d.DialContext(ctx, network, server)
		},
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Resolver: resolver}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if _, err := netip.ParseAddr(host); err != nil {
			// A rooted name skips resolv.conf's search domains.
			addr = net.JoinHostPort(strings.TrimSuffix(host, ".")+".", port)
		}
		return dialer.DialContext(ctx, network, addr)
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
