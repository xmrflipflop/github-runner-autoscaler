package config

import (
	"fmt"
	"net/url"
	"strings"
)

// Scope is the normalised GitHub registration scope of a scale set: an
// organisation (or user account) or a repository on one GitHub host.
// Enterprise-level registration is not supported.
//
// Two URLs that differ only in letter case, a trailing slash, a "www."
// prefix or the default HTTPS port name the same scope and have the same
// Key, which is what duplicate detection, ownership labels and persistent
// state compare.
type Scope struct {
	// URL is the canonical configuration URL passed to the GitHub SDK:
	// https://<host>/<owner>[/<repo>] with the host lower-cased and the
	// owner and repository in their configured case.
	URL string
	// Host is the lower-cased GitHub host (github.com, a GHE.com subdomain
	// or a GitHub Enterprise Server host, optionally with a port).
	Host string
	// Owner is the organisation or user account.
	Owner string
	// Repository is empty for organisation-level scopes.
	Repository string
}

// Key returns the case-insensitive identity of the scope, used to compare
// scopes and as the value of ownership labels and state identities.
func (s Scope) Key() string { return strings.ToLower(s.URL) }

// IsRepository reports whether the scope is a single repository.
func (s Scope) IsRepository() bool { return s.Repository != "" }

// Level returns "repository" or "organisation".
func (s Scope) Level() string {
	if s.IsRepository() {
		return "repository"
	}
	return "organisation"
}

// ParseScope validates a GitHub URL and returns its normalised scope. It
// accepts only https URLs without user info, query or fragment that name an
// organisation/user (https://host/owner) or a repository
// (https://host/owner/repo). Enterprise URLs are rejected.
func ParseScope(raw string) (Scope, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Scope{}, fmt.Errorf("URL is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Scope{}, fmt.Errorf("not a valid URL: %w", err)
	}
	if u.Scheme != "https" {
		return Scope{}, fmt.Errorf("scheme must be https, got %q", u.Scheme)
	}
	if u.User != nil {
		return Scope{}, fmt.Errorf("must not contain user info")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return Scope{}, fmt.Errorf("must not contain a query or fragment")
	}
	host := strings.ToLower(u.Host)
	host = strings.TrimSuffix(host, ":443")
	if host == "www.github.com" {
		host = "github.com"
	}
	if host == "" || strings.HasPrefix(host, ":") {
		return Scope{}, fmt.Errorf("host is empty")
	}
	path := strings.Trim(u.Path, "/")
	if path == "" {
		return Scope{}, fmt.Errorf("path is empty; expected https://<host>/<organisation> or https://<host>/<owner>/<repository>")
	}
	parts := strings.Split(path, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return Scope{}, fmt.Errorf("path %q contains an empty or relative segment", u.Path)
		}
	}
	if strings.EqualFold(parts[0], "enterprises") {
		return Scope{}, fmt.Errorf("enterprise-level runner registration is not supported; register the scale set on an organisation or repository")
	}
	s := Scope{Host: host, Owner: parts[0]}
	switch len(parts) {
	case 1:
	case 2:
		s.Repository = parts[1]
	default:
		return Scope{}, fmt.Errorf("path must name an organisation (/<org>) or a repository (/<owner>/<repo>), got %q", u.Path)
	}
	s.URL = "https://" + s.Host + "/" + s.Owner
	if s.Repository != "" {
		s.URL += "/" + s.Repository
	}
	return s, nil
}
