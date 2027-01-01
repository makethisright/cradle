package gatewaydns

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseServer(t *testing.T) {
	for in, want := range map[string]string{
		"":                "",
		"10.44.255.0":     "10.44.255.0:53",
		"10.44.255.0:53":  "10.44.255.0:53",
		"127.0.0.1:5353":  "127.0.0.1:5353",
		"::1":             "[::1]:53",
		"[::1]:5353":      "[::1]:5353",
		"not-a-host-port": "",
		":53":             "",
		"10.44.255.0:":    "",
	} {
		got, err := ParseServer(in)
		wantErr := want == "" && in != ""
		if (err != nil) != wantErr || got != want {
			t.Errorf("ParseServer(%q) = %q, %v; want %q, err=%v", in, got, err, want, wantErr)
		}
	}
}

func hexIPv4(a, b, c, d byte) string {
	return fmt.Sprintf("%08X", binary.NativeEndian.Uint32([]byte{a, b, c, d}))
}

func TestDefaultGateway(t *testing.T) {
	dir := t.TempDir()
	routeFile := filepath.Join(dir, "route")
	content := strings.Join([]string{
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT",
		"router\t" + hexIPv4(10, 44, 255, 0) + "\t00000000\t0001\t0\t0\t0\t" + hexIPv4(255, 255, 255, 254) + "\t0\t0\t0",
		"eth1\t00000000\t" + hexIPv4(10, 44, 255, 2) + "\t0003\t0\t0\t100\t00000000\t0\t0\t0",
		"router\t00000000\t" + hexIPv4(10, 44, 255, 0) + "\t0003\t0\t0\t0\t00000000\t0\t0\t0",
		"eth2\t00000000\t" + hexIPv4(10, 44, 255, 4) + "\t0001\t0\t0\t0\t00000000\t0\t0\t0",
	}, "\n") + "\n"
	if err := os.WriteFile(routeFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gw, err := defaultGateway(routeFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := netip.MustParseAddr("10.44.255.0"); gw != want {
		t.Errorf("defaultGateway = %s, want %s", gw, want)
	}

	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, []byte("Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n"), 0o600)
	if _, err := defaultGateway(empty); err == nil {
		t.Error("empty route table: expected error")
	}
}
