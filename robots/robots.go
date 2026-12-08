// Package robots parses robots.txt files and answers whether a crawler may
// fetch a path, following RFC 9309.
package robots

import (
	"bytes"
	"strconv"
	"strings"
	"time"
)

// Rules are the rules of one robots.txt file that apply to one crawler.
// The zero value allows everything.
type Rules struct {
	rules []rule

	// CrawlDelay is the gap between requests the site asks for with a
	// Crawl-delay line, or zero. It is not part of RFC 9309, but sites
	// use it and polite crawlers honour it.
	CrawlDelay time.Duration
}

type rule struct {
	pattern string
	allow   bool
}

// AllowAll returns rules that permit every path. Use it when a site has no
// robots.txt.
func AllowAll() *Rules { return &Rules{} }

// DisallowAll returns rules that forbid every path. Use it when robots.txt
// cannot be reached: the RFC says to assume the worst.
func DisallowAll() *Rules { return &Rules{rules: []rule{{pattern: "/"}}} }

// Parse reads a robots.txt body and returns the rules for the crawler whose
// product token is agent ("grawl", not "grawl/0.1"). Parse never fails:
// lines it does not understand are skipped, as the RFC requires.
func Parse(body []byte, agent string) *Rules {
	type group struct {
		agents []string
		rules  []rule
		delay  time.Duration
	}
	var (
		groups []*group
		cur    *group
		// A group starts with one or more User-agent lines in a row. A
		// User-agent line after a rule therefore starts a new group.
		lastWasAgent bool
	)

	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")) // UTF-8 byte order mark
	for line := range strings.SplitSeq(string(body), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)

		switch key {
		case "user-agent":
			if !lastWasAgent {
				cur = &group{}
				groups = append(groups, cur)
			}
			cur.agents = append(cur.agents, strings.ToLower(value))
			lastWasAgent = true

		case "allow", "disallow":
			lastWasAgent = false
			// A rule before any User-agent line belongs to nobody. An
			// empty value ("Disallow:") means "no restriction".
			if cur == nil || value == "" {
				continue
			}
			cur.rules = append(cur.rules, rule{pattern: value, allow: key == "allow"})

		case "crawl-delay":
			lastWasAgent = false
			if cur == nil {
				continue
			}
			secs, err := strconv.ParseFloat(value, 64)
			if err != nil || !(secs > 0) { // written this way so NaN is rejected too
				continue
			}
			secs = min(secs, 24*60*60)
			cur.delay = time.Duration(secs * float64(time.Second))
		}
		// Anything else (Sitemap, Host, typos) is ignored and does not
		// end a run of User-agent lines.
	}

	// Groups that name us win over the "*" groups; they are not combined
	// with them. Several groups for the same agent are merged.
	agent = strings.ToLower(agent)
	var named, wildcard []*group
	for _, g := range groups {
		for _, a := range g.agents {
			if a == agent {
				named = append(named, g)
				break
			}
			if a == "*" {
				wildcard = append(wildcard, g)
				break
			}
		}
	}
	chosen := named
	if len(chosen) == 0 {
		chosen = wildcard
	}

	out := &Rules{}
	for _, g := range chosen {
		out.rules = append(out.rules, g.rules...)
		out.CrawlDelay = max(out.CrawlDelay, g.delay)
	}
	return out
}

// Allowed reports whether the crawler may fetch path, which is the URL's
// path plus its query string, as sent in the request line: "/a/b?c=d".
//
// The longest matching pattern decides. If an Allow and a Disallow of the
// same length both match, Allow wins. If nothing matches, the path is
// allowed.
func (r *Rules) Allowed(path string) bool {
	if path == "/robots.txt" {
		return true
	}
	longest, allowed := -1, true
	for _, rule := range r.rules {
		if !match(rule.pattern, path) {
			continue
		}
		n := len(rule.pattern)
		if n > longest || (n == longest && rule.allow) {
			longest, allowed = n, rule.allow
		}
	}
	return allowed
}

// match reports whether a robots.txt pattern matches path. A pattern
// matches any path it is a prefix of. Two characters are special: '*'
// matches any run of characters, and a trailing '$' pins the pattern to
// the end of the path.
func match(pattern, path string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	if anchored {
		pattern = pattern[:len(pattern)-1]
	}

	// Splitting on '*' leaves literal pieces that must appear in order.
	// The first must be at the very start.
	pieces := strings.Split(pattern, "*")
	if !strings.HasPrefix(path, pieces[0]) {
		return false
	}
	path = path[len(pieces[0]):]
	pieces = pieces[1:]

	if len(pieces) == 0 {
		return !anchored || path == ""
	}
	for i, piece := range pieces {
		if anchored && i == len(pieces)-1 {
			return strings.HasSuffix(path, piece)
		}
		at := strings.Index(path, piece)
		if at < 0 {
			return false
		}
		path = path[at+len(piece):]
	}
	return true
}
