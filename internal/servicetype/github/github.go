// Package github is the service type of cradle-github, a GitHub API and Git
// proxy that authenticates via web OAuth so boxes need no GitHub credentials.
package github

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/makethisright/cradle/internal/conf"
)

var Type = conf.ServiceType{
	Name:  "github",
	About: "a GitHub API and Git proxy that handles OAuth on behalf of the user",
	Settings: []conf.TypeSetting{
		{Key: "ClientID", Usage: "the GitHub OAuth App or GitHub App client ID", Required: true},
		{Key: "ClientSecretFile", Usage: "the GitHub OAuth client secret", Required: true, File: true, CheckFile: checkSecret},
		{Key: "Scopes", Usage: "comma- or space-separated GitHub OAuth scopes (default repo,read:org; use none for GitHub Apps)"},
		{Key: "Host", Usage: "hostname boxes use to reach this service (default <service>.cyac.internal)"},
	},
	Process: process,
}

func checkSecret(data []byte) error {
	v := strings.TrimRight(string(data), "\r\n")
	if v == "" || strings.ContainsAny(v, "\r\n") {
		return errors.New("want one non-empty line")
	}
	return nil
}

var (
	clientIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	scopeRe    = regexp.MustCompile(`^[A-Za-z0-9:_-]+$`)
)

func process(s map[string]string) (conf.Process, error) {
	bad := func(key, want string) (conf.Process, error) {
		return conf.Process{}, fmt.Errorf("%s=%s: want %s", key, s[key], want)
	}
	clientID := s["ClientID"]
	if !clientIDRe.MatchString(clientID) {
		return bad("ClientID", "a GitHub OAuth client ID without whitespace")
	}
	args := []string{"-http", ":80", "-https", ":443", "-client-id", clientID}
	if rawScopes := s["Scopes"]; rawScopes != "" {
		if strings.EqualFold(strings.TrimSpace(rawScopes), "none") {
			args = append(args, "-scopes", "none")
		} else {
			parts := strings.FieldsFunc(rawScopes, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
			if len(parts) == 0 {
				return bad("Scopes", "comma- or space-separated GitHub OAuth scopes, or none")
			}
			for _, part := range parts {
				if !scopeRe.MatchString(part) {
					return bad("Scopes", "valid GitHub OAuth scope names like repo,read:org")
				}
			}
			args = append(args, "-scopes", strings.Join(parts, " "))
		}
	}
	defaultHostFlag := "-host"
	if rawHost := s["Host"]; rawHost != "" {
		host, ok := conf.DNSName(rawHost)
		if !ok {
			return bad("Host", "a full DNS name like github.cyac.internal")
		}
		args = append(args, "-host", host)
		defaultHostFlag = ""
	}
	return conf.Process{
		Program:         "cradle-github",
		Args:            args,
		Files:           map[string]string{"-client-secret-file": s["ClientSecretFile"]},
		Hosts:           []string{"github.com", "api.github.com", "uploads.github.com"},
		OwnDNS:          true,
		StateFlag:       "-state-dir",
		WebFlag:         "-web-socket",
		DefaultHostFlag: defaultHostFlag,
	}, nil
}
