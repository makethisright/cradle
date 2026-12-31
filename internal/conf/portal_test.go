package conf

import "testing"

func TestPortalPattern(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "exact", in: "API.GitHub.com.", want: "api.github.com", ok: true},
		{name: "wildcard", in: "*.GitHub.com.", want: "*.github.com", ok: true},
		{name: "deep wildcard", in: "*.s3.amazonaws.com", want: "*.s3.amazonaws.com", ok: true},
		{name: "bare star", in: "*", ok: false},
		{name: "tld wildcard", in: "*.com", ok: false},
		{name: "double star", in: "*.*.github.com", ok: false},
		{name: "single label", in: "localhost", ok: false},
		{name: "ip address", in: "1.1.1.1", ok: false},
		{name: "empty", in: "", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := PortalPattern(tt.in)
			if ok != tt.ok || got != tt.want {
				t.Errorf("PortalPattern(%q) = (%q, %v), want (%q, %v)", tt.in, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestMatchPortal(t *testing.T) {
	rules := map[string]string{
		"*.example.com":      ActionAllow,
		"ads.example.com":    ActionDeny,
		"*.ads.example.com":  ActionDeny,
		"ok.ads.example.com": ActionAllow,
	}
	tests := []struct {
		name        string
		domain      string
		mode        string
		wantVerdict string
		wantRule    string
	}{
		{name: "wildcard allow", domain: "api.example.com.", mode: Enforce, wantVerdict: VerdictAllowed, wantRule: "*.example.com"},
		{name: "exact deny overrides wildcard", domain: "ads.example.com", mode: Audit, wantVerdict: VerdictDenied, wantRule: "ads.example.com"},
		{name: "longer wildcard deny", domain: "x.ads.example.com", mode: Enforce, wantVerdict: VerdictDenied, wantRule: "*.ads.example.com"},
		{name: "exact allow overrides wildcard deny", domain: "ok.ads.example.com", mode: Enforce, wantVerdict: VerdictAllowed, wantRule: "ok.ads.example.com"},
		{name: "wildcard does not match apex in enforce", domain: "example.com", mode: Enforce, wantVerdict: VerdictDenied, wantRule: ""},
		{name: "wildcard does not match apex in audit", domain: "example.com", mode: Audit, wantVerdict: VerdictAudited, wantRule: ""},
		{name: "unmatched in audit", domain: "other.org", mode: Audit, wantVerdict: VerdictAudited, wantRule: ""},
		{name: "unmatched in enforce", domain: "other.org", mode: Enforce, wantVerdict: VerdictDenied, wantRule: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verdict, rule := MatchPortal(tt.domain, rules, tt.mode)
			if verdict != tt.wantVerdict || rule != tt.wantRule {
				t.Errorf("MatchPortal(%q, %s) = (%q, %q), want (%q, %q)", tt.domain, tt.mode, verdict, rule, tt.wantVerdict, tt.wantRule)
			}
		})
	}
}
