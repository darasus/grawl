package crawler

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// web is a pretend internet: host → path → HTML.
type web map[string]map[string]string

// A handful of sites that link to each other.
//
//	site.test ──▶ blog.site.test (a subdomain)
//	    └───────▶ other.test ──▶ third.test
var smallWeb = web{
	"site.test": {
		"/":  `<a href="/a">a</a> <a href="http://blog.site.test/">blog</a> <a href="http://other.test/">other</a>`,
		"/a": `<title>A</title>`,
	},
	"blog.site.test": {
		"/":     `<a href="/post">post</a> <a href="http://site.test/a">back</a>`,
		"/post": `<title>Post</title>`,
	},
	"other.test": {
		"/":  `<a href="http://third.test/">third</a> <a href="/x">x</a>`,
		"/x": `<title>X</title>`,
	},
	"third.test": {
		"/": `<title>Third</title>`,
	},
}

// client returns an HTTP client for which every host name leads to one
// local server, which serves each request according to its Host header.
// That gives tests real HTTP between many "hosts" without any DNS.
func (w web) client(t *testing.T) *http.Client {
	t.Helper()
	srv := serve(t, func(rw http.ResponseWriter, r *http.Request) {
		pages, ok := w[r.Host]
		if !ok {
			http.NotFound(rw, r)
			return
		}
		servePages(rw, r, pages)
	})
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// crawlWeb crawls smallWeb and returns what was fetched as sorted
// "host/path" strings.
func crawlWeb(t *testing.T, cfg Config, seeds ...string) ([]string, Stats) {
	t.Helper()
	cfg.Client = smallWeb.client(t)
	var got []string
	stats, err := New(cfg).Run(t.Context(), seeds, func(p Page) {
		u, _ := url.Parse(p.URL)
		got = append(got, u.Host+u.Path)
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	slices.Sort(got)
	return got, stats
}

func TestScopes(t *testing.T) {
	tests := []struct {
		name  string
		cfg   Config
		seeds []string
		want  []string
	}{
		{
			name:  "host scope stays on the start URL's host",
			cfg:   Config{Scope: ScopeHost, MaxDepth: -1},
			seeds: []string{"http://site.test/"},
			want:  []string{"site.test/", "site.test/a"},
		},
		{
			name:  "domain scope takes in subdomains",
			cfg:   Config{Scope: ScopeDomain, MaxDepth: -1},
			seeds: []string{"http://site.test/"},
			want:  []string{"blog.site.test/", "blog.site.test/post", "site.test/", "site.test/a"},
		},
		{
			name:  "domain scope from a subdomain reaches the parent",
			cfg:   Config{Scope: ScopeDomain, MaxDepth: -1},
			seeds: []string{"http://blog.site.test/"},
			want:  []string{"blog.site.test/", "blog.site.test/post", "site.test/a"},
		},
		{
			name:  "any scope follows links everywhere",
			cfg:   Config{Scope: ScopeAny, MaxDepth: -1},
			seeds: []string{"http://site.test/"},
			want: []string{"blog.site.test/", "blog.site.test/post", "other.test/", "other.test/x",
				"site.test/", "site.test/a", "third.test/"},
		},
		{
			name:  "depth still limits a crawl of any scope",
			cfg:   Config{Scope: ScopeAny, MaxDepth: 1},
			seeds: []string{"http://site.test/"},
			want:  []string{"blog.site.test/", "other.test/", "site.test/", "site.test/a"},
		},
		{
			name:  "several start URLs, each its own site",
			cfg:   Config{Scope: ScopeHost, MaxDepth: -1},
			seeds: []string{"http://site.test/", "http://other.test/"},
			want:  []string{"other.test/", "other.test/x", "site.test/", "site.test/a"},
		},
		{
			name:  "a start URL given twice is crawled once",
			cfg:   Config{Scope: ScopeHost, MaxDepth: 0},
			seeds: []string{"http://third.test/", "http://THIRD.test"},
			want:  []string{"third.test/"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := crawlWeb(t, tt.cfg, tt.seeds...)
			if !slices.Equal(got, tt.want) {
				t.Errorf("fetched %v\nwant    %v", got, tt.want)
			}
		})
	}
}

func TestMaxPerHost(t *testing.T) {
	got, stats := crawlWeb(t, Config{Scope: ScopeAny, MaxDepth: -1, MaxPerHost: 1}, "http://site.test/")
	// One URL from each host: the first one found there.
	want := []string{"blog.site.test/", "other.test/", "site.test/", "third.test/"}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v\nwant    %v", got, want)
	}
	if stats.Capped != 3 || stats.Hosts != 4 {
		t.Errorf("got %+v, want 3 capped URLs across 4 hosts", stats)
	}
}

func TestScopeKeys(t *testing.T) {
	tests := []struct {
		mode Scope
		url  string
		want string
	}{
		{ScopeHost, "https://docs.example.com/x", "docs.example.com"},
		{ScopeHost, "https://docs.example.com:8443/x", "docs.example.com:8443"},
		{ScopeDomain, "https://docs.example.com:8443/x", "example.com"},
		{ScopeDomain, "https://example.com/", "example.com"},
		{ScopeDomain, "https://a.b.example.co.uk/", "example.co.uk"},
		// On a shared platform, each customer's subdomain is its own site.
		{ScopeDomain, "https://someone.github.io/", "someone.github.io"},
		{ScopeDomain, "http://127.0.0.1:8080/", "127.0.0.1"},
		{ScopeDomain, "http://[::1]:8080/", "::1"},
		{ScopeDomain, "http://localhost:3000/", "localhost"},
	}
	for _, tt := range tests {
		if got := newScopeSet(tt.mode).keyOf(tt.url); got != tt.want {
			t.Errorf("%v scope: key of %s = %q, want %q", tt.mode, tt.url, got, tt.want)
		}
	}
}

func TestScopeText(t *testing.T) {
	for _, name := range []string{"host", "domain", "any"} {
		var s Scope
		if err := s.UnmarshalText([]byte(name)); err != nil || s.String() != name {
			t.Errorf("%q parsed to %v (err %v)", name, s, err)
		}
	}
	var s Scope
	if err := s.UnmarshalText([]byte("everything")); err == nil {
		t.Error(`"everything" was accepted as a scope`)
	}
}

func TestFrontierCapsURLsPerHost(t *testing.T) {
	f := newFrontier(0, 1, 2, false)
	results := []addResult{
		f.add("https://a.test/1", 0),
		f.add("https://a.test/2", 0),
		f.add("https://a.test/3", 0),
		f.add("https://b.test/1", 0), // another host has its own allowance
	}
	want := []addResult{added, added, capped, added}
	if !slices.Equal(results, want) {
		t.Errorf("add results = %v, want %v", results, want)
	}

	// Pages finished in an earlier run count toward the limit too.
	g := newFrontier(0, 1, 2, false)
	g.restore("https://a.test/1", 0, true)
	g.restore("https://a.test/2", 0, true)
	if got := g.add("https://a.test/3", 0); got != capped {
		t.Errorf("add after two restored pages = %v, want capped", got)
	}
}

func TestFrontierServesTheSoonestHost(t *testing.T) {
	f := newFrontier(0, 1, 0, false)
	f.add("https://a.test/1", 0)
	f.add("https://a.test/2", 0)
	f.add("https://b.test/1", 0)
	f.add("https://b.test/2", 0)

	// Both hosts fail once and back off: a.test for 9s, b.test for 3s.
	a := start(t, f, t0)
	b := start(t, f, t0)
	f.finish(a)
	f.finish(b)
	f.retry(a, t0.Add(9*time.Second))
	f.retry(b, t0.Add(3*time.Second))

	if wait := idle(t, f, t0); wait != 3*time.Second {
		t.Errorf("wait = %v, want 3s: b.test comes back first", wait)
	}
	if got := start(t, f, t0.Add(3*time.Second)); got.host != "b.test" {
		t.Errorf("at 3s got %s, want b.test", got.host)
	}
}

// TestFrontierManyHosts drains a frontier of 500 hosts and checks the two
// things the heap must get right at scale: no host is asked twice within
// its delay, and nobody is kept waiting longer than needed.
func TestFrontierManyHosts(t *testing.T) {
	const hosts, pagesEach, delay = 500, 3, time.Second
	f := newFrontier(delay, 1, 0, false)
	for p := range pagesEach {
		for h := range hosts {
			f.add(fmt.Sprintf("https://h%d.test/%d", h, p), 0)
		}
	}

	now := t0
	last := make(map[string]time.Time)
	for f.queued > 0 {
		j, wait, ok := f.peek(now)
		if !ok {
			if wait == 0 {
				t.Fatal("frontier has work but offers nothing and no wait")
			}
			now = now.Add(wait) // time travel
			continue
		}
		f.pop(j, now)
		if prev, seen := last[j.host]; seen && now.Sub(prev) < delay {
			t.Fatalf("%s was asked again after %v, inside its %v delay", j.host, now.Sub(prev), delay)
		}
		last[j.host] = now
		f.finish(j)
	}
	// Three rounds, a delay apart: the whole thing takes two delays.
	if took := now.Sub(t0); took != (pagesEach-1)*delay {
		t.Errorf("draining took %v of pretend time, want %v", took, (pagesEach-1)*delay)
	}
}

func TestIsPublic(t *testing.T) {
	tests := map[string]bool{
		"93.184.216.34":          true,
		"2606:2800:220:1::1":     true,
		"127.0.0.1":              false,
		"::1":                    false,
		"10.1.2.3":               false,
		"172.16.0.1":             false,
		"192.168.1.1":            false,
		"169.254.169.254":        false, // cloud metadata
		"100.64.0.1":             false, // carrier NAT
		"0.0.0.0":                false,
		"fd00::1":                false,
		"fe80::1":                false,
		"224.0.0.1":              false,
		"::ffff:127.0.0.1":       false, // IPv4 loopback dressed as IPv6
		"::ffff:93.184.216.34":   true,
		"172.32.0.1":             true, // just outside 172.16/12
		"2001:4860:4860::8888":   true,
		"192.167.255.255":        true,
		"11.0.0.1":               true,
		"169.255.0.1":            true,
		"100.128.0.1":            true, // just outside 100.64/10
		"fc00::1":                false,
		"ff02::1":                false,
		"::":                     false,
		"255.255.255.255":        true, // broadcast: not routable, but not ours to judge
		"198.51.100.7":           true,
		"2001:db8::1":            true,
		"::ffff:10.0.0.1":        false,
		"::ffff:169.254.169.254": false,
	}
	for text, want := range tests {
		if got := isPublic(netip.MustParseAddr(text)); got != want {
			t.Errorf("isPublic(%s) = %v, want %v", text, got, want)
		}
	}
}

// A page on the site we were pointed at links to the same machine under
// another name, the way a hostile page might link to an admin panel on
// localhost. The crawl must not follow.
func TestPrivateAddressesNeedPermission(t *testing.T) {
	var localhostHits atomic.Int32
	var srv = serve(t, nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	inside := "http://localhost:" + port + "/secret"
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "localhost") {
			localhostHits.Add(1)
		}
		servePages(w, r, map[string]string{
			"/":       `<a href="` + inside + `">way in</a>`,
			"/secret": `<title>Secret</title>`,
		})
	})

	run := func(cfg Config) (Page, Stats) {
		cfg.Scope, cfg.MaxDepth, cfg.IgnoreRobots = ScopeAny, 1, true
		var secret Page
		stats, err := New(cfg).Run(t.Context(), []string{srv.URL}, func(p Page) {
			if p.URL == inside {
				secret = p
			}
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return secret, stats
	}

	// srv.URL is 127.0.0.1, which is private too, but we named it.
	page, stats := run(Config{})
	if !strings.Contains(page.Error, "private network address") {
		t.Errorf("following a link to localhost gave error %q, want a refusal", page.Error)
	}
	if localhostHits.Load() != 0 || stats.Retried != 0 {
		t.Errorf("localhost got %d requests and %d retries, want none of either", localhostHits.Load(), stats.Retried)
	}

	page, _ = run(Config{AllowPrivate: true})
	if page.Error != "" || page.Title != "Secret" {
		t.Errorf("with AllowPrivate: page = %+v, want it fetched", page)
	}
}

func TestProgressIsLogged(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(40 * time.Millisecond)
	})
	// The logger is only used by the coordinator goroutine, and the
	// buffer is read after Run returns, so no locking is needed.
	var logs bytes.Buffer
	cfg := Config{
		ProgressEvery: 5 * time.Millisecond,
		Logger:        slog.New(slog.NewTextHandler(&logs, nil)),
	}
	if _, err := New(cfg).Run(t.Context(), []string{srv.URL}, func(Page) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "msg=progress") {
		t.Errorf("no progress line in the log:\n%s", logs.String())
	}
}
