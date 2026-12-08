package crawler

import (
	"fmt"
	"net/netip"
	"net/url"

	"golang.org/x/net/publicsuffix"
)

// Scope says how far from its start URLs a crawl may go.
type Scope int

const (
	// ScopeHost keeps the crawl on the hosts of the start URLs.
	// docs.example.com does not lead to www.example.com.
	ScopeHost Scope = iota
	// ScopeDomain keeps the crawl on the registrable domains of the start
	// URLs, subdomains included. docs.example.com leads to
	// www.example.com but not to example.org.
	ScopeDomain
	// ScopeAny follows links wherever they go.
	ScopeAny
)

var scopeNames = map[Scope]string{ScopeHost: "host", ScopeDomain: "domain", ScopeAny: "any"}

func (s Scope) String() string { return scopeNames[s] }

// MarshalText and UnmarshalText make Scope work with flag.TextVar,
// encoding/json and anything else that speaks encoding.TextMarshaler.
// Implementing a small standard interface is how a type plugs into the
// rest of Go; there is nothing to register.
func (s Scope) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

func (s *Scope) UnmarshalText(text []byte) error {
	for scope, name := range scopeNames {
		if name == string(text) {
			*s = scope
			return nil
		}
	}
	return fmt.Errorf("unknown scope %q: want host, domain or any", text)
}

// scopeSet is the part of the web a crawl is allowed on.
type scopeSet struct {
	mode Scope
	keys map[string]bool
}

func newScopeSet(mode Scope) *scopeSet {
	return &scopeSet{mode: mode, keys: make(map[string]bool)}
}

// keyOf maps a URL to what the scope is made of: a host[:port] in host
// mode, a registrable domain in domain mode.
func (s *scopeSet) keyOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if s.mode != ScopeDomain {
		return u.Host
	}
	name := u.Hostname()
	// The public suffix list knows that the registrable part of
	// a.b.example.co.uk is example.co.uk, which no amount of counting
	// dots can tell you. It makes no sense for IP addresses.
	if _, err := netip.ParseAddr(name); err == nil {
		return name
	}
	if domain, err := publicsuffix.EffectiveTLDPlusOne(name); err == nil {
		return domain
	}
	return name // "localhost", or a bare suffix such as "co.uk"
}

func (s *scopeSet) contains(rawURL string) bool {
	return s.mode == ScopeAny || s.keys[s.keyOf(rawURL)]
}

// add widens the scope to take in rawURL. It returns the key that was
// added, or "" if the scope already covered it.
func (s *scopeSet) add(rawURL string) string {
	if s.contains(rawURL) {
		return ""
	}
	key := s.keyOf(rawURL)
	s.keys[key] = true
	return key
}
