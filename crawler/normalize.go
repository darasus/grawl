package crawler

import (
	"net/url"
	"strings"
)

// Normalize returns the canonical form of u that the crawler uses as a
// dedup key, or false if the URL is not something we crawl.
//
// Two URLs that a server treats as the same page should normalize to the
// same string, otherwise the page is fetched twice. The rules here are the
// safe ones: they never change which resource a URL points at.
func Normalize(u *url.URL) (string, bool) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	if u.Hostname() == "" {
		return "", false
	}

	// Copy so the caller's URL is left alone. url.URL is a struct, so
	// assignment copies it.
	n := *u

	// Hosts are case-insensitive; paths are not.
	host := strings.ToLower(n.Hostname())
	port := n.Port()
	if (n.Scheme == "http" && port == "80") || (n.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	n.Host = host

	// The fragment never reaches the server.
	n.Fragment = ""
	n.RawFragment = ""
	n.User = nil

	if n.Path == "" {
		n.Path = "/"
	}

	return n.String(), true
}
