package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func TestHandler(t *testing.T) {
	var got *http.Request
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		io.WriteString(w, "ok")
	}))
	defer up.Close()

	h, err := handler(up.URL+"/api/v1", "authorization", "Bearer sekrit", "")
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(h)
	defer proxy.Close()

	req, _ := http.NewRequest("POST", proxy.URL+"/chat/completions?x=1", nil)
	req.Header.Set("Authorization", "Bearer from-the-box")
	req.Header.Set("X-Forwarded-For", "10.44.0.10")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body %q", body)
	}
	if got.URL.Path != "/api/v1/chat/completions" || got.URL.RawQuery != "x=1" {
		t.Errorf("upstream got %s", got.URL)
	}
	if a := got.Header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer sekrit" {
		t.Errorf("Authorization %q", a)
	}
	if got.Host != up.Listener.Addr().String() {
		t.Errorf("Host %q, want the upstream's", got.Host)
	}
	if f := got.Header.Get("X-Forwarded-For"); f != "" {
		t.Errorf("X-Forwarded-For %q leaked", f)
	}
}

func TestHandlerBadUpstream(t *testing.T) {
	for _, u := range []string{"", "nano-gpt.com", "ftp://x", "https://"} {
		if _, err := handler(u, "Authorization", "v", ""); err == nil {
			t.Errorf("%q: no error", u)
		}
	}
}

func TestReadValue(t *testing.T) {
	dir := t.TempDir()
	for content, want := range map[string]string{"key\n": "key", "key": "key", "key\r\n": "key", "": "", "a\nb\n": "", "\n": ""} {
		p := filepath.Join(dir, "v")
		os.WriteFile(p, []byte(content), 0o600)
		v, err := readValue(p)
		if v != want || (err != nil) != (want == "") {
			t.Errorf("%q: got %q, %v", content, v, err)
		}
	}
	if _, err := readValue(""); err == nil {
		t.Error("no path: no error")
	}
}

func TestParseDNS(t *testing.T) {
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
		got, err := parseDNS(in)
		wantErr := want == "" && in != ""
		if (err != nil) != wantErr || got != want {
			t.Errorf("parseDNS(%q) = %q, %v; want %q, err=%v", in, got, err, want, wantErr)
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

// startFakeDNS answers every A query over UDP with 127.0.0.1, and sends the
// name asked for to the channel.
func startFakeDNS(t *testing.T) (string, <-chan string) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	names := make(chan string, 16)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, RecursionAvailable: true})
			b.StartQuestions()
			b.Question(q)
			if q.Type == dnsmessage.TypeA {
				b.StartAnswers()
				b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 5},
					dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}})
				select {
				case names <- q.Name.String():
				default:
				}
			}
			reply, _ := b.Finish()
			conn.WriteTo(reply, from)
		}
	}()
	return conn.LocalAddr().String(), names
}

func TestHandlerUsesConfiguredDNS(t *testing.T) {
	var gotHost, gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotAuth = r.Header.Get("Authorization")
		io.WriteString(w, "hello")
	}))
	defer up.Close()
	upURL, _ := url.Parse(up.URL)

	dnsAddr, queried := startFakeDNS(t)

	h, err := handler("http://upstream.example.test:"+upURL.Port(), "Authorization", "Bearer tok", dnsAddr)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(h)
	defer proxy.Close()

	resp, err := http.Get(proxy.URL + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello" {
		t.Fatalf("body %q, status %s", body, resp.Status)
	}
	if got := <-queried; got != "upstream.example.test." {
		t.Errorf("DNS queried %q, want upstream.example.test.", got)
	}
	if gotHost != "upstream.example.test:"+upURL.Port() {
		t.Errorf("upstream Host %q", gotHost)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization %q", gotAuth)
	}
}
