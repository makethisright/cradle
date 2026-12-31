package conf

import "strings"

// Portal rule actions and verdicts.
const (
	ActionAllow = "allow"
	ActionDeny  = "deny"
	ActionClear = "clear"

	VerdictAllowed = "allowed"
	VerdictAudited = "audited"
	VerdictDenied  = "denied"
)

// PortalPattern normalizes s as a portal domain rule pattern: either an exact
// full DNS name ("api.github.com") or a subdomain wildcard with at least two
// labels ("*.github.com"). Bare "*" and single-label wildcards ("*.com") are
// rejected.
func PortalPattern(s string) (string, bool) {
	s = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	if rest, wild := strings.CutPrefix(s, "*."); wild {
		name, ok := DNSName(rest)
		if !ok || !strings.Contains(name, ".") {
			return "", false
		}
		return "*." + name, true
	}
	name, ok := DNSName(s)
	if !ok {
		return "", false
	}
	return name, true
}

// MatchPortal evaluates domain against a portal's rules map (pattern ->
// ActionAllow|ActionDeny) and mode (Audit|Enforce). Exact matches win first,
// followed by the longest matching wildcard subdomain, then mode fallback.
func MatchPortal(domain string, rules map[string]string, mode string) (verdict, matched string) {
	d := strings.TrimSuffix(strings.ToLower(domain), ".")
	if act, ok := rules[d]; ok {
		return actionVerdict(act), d
	}
	rest := d
	for {
		dot := strings.IndexByte(rest, '.')
		if dot < 0 {
			break
		}
		rest = rest[dot+1:]
		if !strings.Contains(rest, ".") {
			break
		}
		pat := "*." + rest
		if act, ok := rules[pat]; ok {
			return actionVerdict(act), pat
		}
	}
	if mode == Audit {
		return VerdictAudited, ""
	}
	return VerdictDenied, ""
}

// MatchPortalLists is MatchPortal for separate allow and deny slices.
func MatchPortalLists(domain string, allow, deny []string, mode string) (verdict, matched string) {
	rules := make(map[string]string, len(allow)+len(deny))
	for _, p := range allow {
		rules[p] = ActionAllow
	}
	for _, p := range deny {
		rules[p] = ActionDeny
	}
	return MatchPortal(domain, rules, mode)
}

func actionVerdict(action string) string {
	if action == ActionAllow {
		return VerdictAllowed
	}
	return VerdictDenied
}
