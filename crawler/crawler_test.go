package crawler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// site is a tiny website: path → HTML body. Links are written as paths.
//
//	/ ─▶ /a ─▶ /c ─▶ /d
//	  └▶ /b ─▶ /a, /file.pdf, /missing
var site = map[string]string{
	"/":  `<title>Home</title><a href="/a">a</a> <a href="b">b</a> <a href="/a#top">again</a> <a href="https://elsewhere.invalid/x">out</a> <a href="mailto:x@y.z">mail</a>`,
	"/a": `<title>A</title><a href="/c">c</a> <a href="/">home</a>`,
	"/b": `<title>B</title><a href="/a">a</a> <a href="/file.pdf">pdf</a> <a href="/missing">gone</a>`,
	"/c": `<title>C</title><a href="/d">d</a>`,
	"/d": `<title>D</title>`,
}

var wholeSite = []string{"/", "/a", "/b", "/c", "/d", "/file.pdf", "/missing"}

// newSite serves site. If robotsTxt is not empty it is served at
// /robots.txt; otherwise that path is a 404, like any other unknown path.
func newSite(t *testing.T, robotsTxt string) *httptest.Server {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/robots.txt" && robotsTxt != "":
			fmt.Fprint(w, robotsTxt)
		case r.URL.Path == "/file.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			fmt.Fprint(w, "%PDF-1.7")
		default:
			servePages(w, r, site)
		}
	})
}

func serve(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// servePages serves pages[path] as HTML, or a 404.
func servePages(w http.ResponseWriter, r *http.Request, pages map[string]string) {
	body, ok := pages[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, body)
}

// crawlSite runs a crawl from seed and returns the pages by path, plus the
// paths in sorted order.
func crawlSite(t *testing.T, seed string, cfg Config) (map[string]Page, []string, Stats) {
	t.Helper()
	if cfg.RetryBackoff == 0 {
		cfg.RetryBackoff = time.Millisecond // keep retries from slowing tests down
	}
	pages := make(map[string]Page)
	var paths []string
	stats, err := New(cfg).Run(t.Context(), []string{seed}, func(p Page) {
		u, _ := url.Parse(p.URL)
		if _, dup := pages[u.Path]; dup {
			t.Errorf("%s was reported twice", u.Path)
		}
		pages[u.Path] = p
		paths = append(paths, u.Path)
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	slices.Sort(paths)
	return pages, paths, stats
}

func TestRun(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want []string
	}{
		{"whole site, each page once", Config{MaxDepth: -1}, wholeSite},
		{"depth 0 is the seed only", Config{MaxDepth: 0}, []string{"/"}},
		{"depth 1 stops at the seed's links", Config{MaxDepth: 1}, []string{"/", "/a", "/b"}},
		{"one worker finds the same pages", Config{MaxDepth: -1, Workers: 1}, wholeSite},
		{"many requests per host find the same pages", Config{MaxDepth: -1, PerHost: 8}, wholeSite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, got, _ := crawlSite(t, newSite(t, "").URL, tt.cfg)
			if !slices.Equal(got, tt.want) {
				t.Errorf("fetched %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunStats(t *testing.T) {
	_, _, stats := crawlSite(t, newSite(t, "").URL, Config{MaxDepth: -1})
	// /missing is a 404; everything else, the PDF included, is a 2xx.
	if stats.Fetched != 6 || stats.Failed != 1 || stats.Skipped != 0 || stats.Blocked != 0 {
		t.Errorf("got %+v, want 6 fetched, 1 failed, nothing skipped or blocked", stats)
	}
}

func TestRunMaxPages(t *testing.T) {
	_, got, stats := crawlSite(t, newSite(t, "").URL, Config{MaxDepth: -1, MaxPages: 3, PerHost: 8})
	if len(got) != 3 {
		t.Errorf("fetched %d pages %v, want 3", len(got), got)
	}
	if stats.Skipped == 0 {
		t.Error("Skipped = 0, want the URLs left in the queue to be counted")
	}
}

func TestRunDelay(t *testing.T) {
	const delay = 30 * time.Millisecond
	_, _, stats := crawlSite(t, newSite(t, "").URL, Config{MaxDepth: -1, Delay: delay, PerHost: 8})
	// robots.txt plus seven pages is eight requests, so seven gaps.
	if min := 7 * delay; stats.Elapsed < min {
		t.Errorf("crawl took %v, want at least %v", stats.Elapsed, min)
	}
}

func TestRunObeysRobots(t *testing.T) {
	srv := newSite(t, "User-agent: *\nDisallow: /b\n")
	_, got, stats := crawlSite(t, srv.URL, Config{MaxDepth: -1})
	// /file.pdf and /missing are only linked from /b, so they go unseen.
	want := []string{"/", "/a", "/c", "/d"}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
	if stats.Blocked != 1 {
		t.Errorf("Blocked = %d, want 1", stats.Blocked)
	}
}

func TestRunRobotsBlocksSeed(t *testing.T) {
	srv := newSite(t, "User-agent: grawl\nDisallow: /\n")
	_, got, stats := crawlSite(t, srv.URL, Config{MaxDepth: -1})
	if len(got) != 0 || stats.Blocked != 1 {
		t.Errorf("fetched %v with %d blocked, want nothing fetched and the seed blocked", got, stats.Blocked)
	}
}

func TestRunRobotsUnreachable(t *testing.T) {
	var robotsHits atomic.Int32
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			robotsHits.Add(1)
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		servePages(w, r, site)
	})
	_, got, stats := crawlSite(t, srv.URL, Config{MaxDepth: -1})
	if len(got) != 0 {
		t.Errorf("fetched %v, want nothing: a broken robots.txt puts the host off limits", got)
	}
	if robotsHits.Load() != 3 || stats.Retried != 2 {
		t.Errorf("robots.txt requested %d times with %d retries, want 3 and 2", robotsHits.Load(), stats.Retried)
	}
}

func TestRunIgnoreRobots(t *testing.T) {
	var robotsHits atomic.Int32
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			robotsHits.Add(1)
			fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
			return
		}
		servePages(w, r, site)
	})
	_, got, _ := crawlSite(t, srv.URL, Config{MaxDepth: 1, IgnoreRobots: true})
	if want := []string{"/", "/a", "/b"}; !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
	if robotsHits.Load() != 0 {
		t.Errorf("robots.txt was requested %d times, want 0", robotsHits.Load())
	}
}

func TestRunCrawlDelay(t *testing.T) {
	srv := newSite(t, "User-agent: *\nCrawl-delay: 0.03\n")
	_, got, stats := crawlSite(t, srv.URL, Config{MaxDepth: -1, PerHost: 8})
	if !slices.Equal(got, wholeSite) {
		t.Errorf("fetched %v, want %v", got, wholeSite)
	}
	// Seven pages, each at least 30ms after the request before it.
	if min := 7 * 30 * time.Millisecond; stats.Elapsed < min {
		t.Errorf("crawl took %v, want at least %v", stats.Elapsed, min)
	}
}

func TestRunRetries(t *testing.T) {
	tests := []struct {
		name        string
		failures    int32 // how many times /flaky answers 503 before a 200
		status      int
		wantHits    int32
		wantRetries int
		wantError   string
	}{
		{"recovers after two failures", 2, http.StatusServiceUnavailable, 3, 2, ""},
		{"gives up after two retries", 99, http.StatusServiceUnavailable, 3, 2, "status 503"},
		{"too many requests is retried too", 1, http.StatusTooManyRequests, 2, 1, ""},
		{"a 404 is a verdict, not a hiccup", 99, http.StatusNotFound, 1, 0, "status 404"},
		{"a 500 is not retried either", 99, http.StatusInternalServerError, 1, 0, "status 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/flaky" {
					http.NotFound(w, r)
					return
				}
				if hits.Add(1) <= tt.failures {
					http.Error(w, "not now", tt.status)
					return
				}
				servePages(w, r, map[string]string{"/flaky": "<title>Made it</title>"})
			})

			pages, _, stats := crawlSite(t, srv.URL+"/flaky", Config{})
			page := pages["/flaky"]
			if page.Error != tt.wantError || page.Retries != tt.wantRetries {
				t.Errorf("page has error %q after %d retries, want %q after %d",
					page.Error, page.Retries, tt.wantError, tt.wantRetries)
			}
			if hits.Load() != tt.wantHits || stats.Retried != tt.wantRetries {
				t.Errorf("server saw %d requests, stats count %d retries; want %d and %d",
					hits.Load(), stats.Retried, tt.wantHits, tt.wantRetries)
			}
		})
	}
}

func TestRunNoRetries(t *testing.T) {
	var hits atomic.Int32
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	})
	crawlSite(t, srv.URL, Config{MaxRetries: -1, IgnoreRobots: true})
	if hits.Load() != 1 {
		t.Errorf("server saw %d requests, want 1", hits.Load())
	}
}

func TestRunRedirects(t *testing.T) {
	var elsewhereHits atomic.Int32
	elsewhere := serve(t, func(w http.ResponseWriter, r *http.Request) {
		elsewhereHits.Add(1)
	})
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			http.Redirect(w, r, "/new", http.StatusMovedPermanently)
		case "/away":
			http.Redirect(w, r, elsewhere.URL+"/", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			servePages(w, r, map[string]string{
				"/":    `<a href="/old">old</a> <a href="/away">away</a> <a href="/loop">loop</a>`,
				"/new": `<title>New</title><a href="/deeper">deeper</a>`,
			})
		}
	})

	pages, got, stats := crawlSite(t, srv.URL, Config{MaxDepth: 1})

	// /deeper is two hops from the seed, so depth 1 leaves it out. That
	// only holds if /new kept the depth of /old instead of adding one.
	want := []string{"/", "/away", "/loop", "/new", "/old"}
	if !slices.Equal(got, want) {
		t.Errorf("fetched %v, want %v", got, want)
	}
	if to := pages["/old"].RedirectTo; to != srv.URL+"/new" {
		t.Errorf("/old redirects to %q, want /new", to)
	}
	if pages["/new"].Depth != 1 {
		t.Errorf("/new is at depth %d, want 1, the depth of /old", pages["/new"].Depth)
	}
	if stats.Redirected != 3 || stats.Fetched != 2 {
		t.Errorf("got %+v, want 3 redirected and 2 fetched", stats)
	}
	if elsewhereHits.Load() != 0 {
		t.Errorf("the other host got %d requests, want 0: redirects off the site are not followed", elsewhereHits.Load())
	}
}

func TestRunFollowsSeedRedirect(t *testing.T) {
	target := newSite(t, "")
	// A second server, so a different host, that redirects to the first.
	front := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/", http.StatusMovedPermanently)
	})

	var urls []string
	_, err := New(Config{MaxDepth: 1}).Run(t.Context(), []string{front.URL}, func(p Page) {
		urls = append(urls, p.URL)
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(urls)
	want := []string{front.URL + "/", target.URL + "/", target.URL + "/a", target.URL + "/b"}
	slices.Sort(want)
	if !slices.Equal(urls, want) {
		t.Errorf("fetched %v, want %v", urls, want)
	}
}

func TestRunCancel(t *testing.T) {
	// A site where every page but the first hangs until the client gives up.
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			http.NotFound(w, r)
		case "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<a href="/1">1</a><a href="/2">2</a><a href="/3">3</a>`)
		default:
			<-r.Context().Done()
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	pages := 0
	finished := make(chan error, 1)
	go func() {
		_, err := New(Config{MaxDepth: -1}).Run(ctx, []string{srv.URL}, func(Page) {
			pages++
			cancel() // the first page arrived; pull the plug
		})
		finished <- err
	}()

	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want context.Canceled", err)
		}
		if pages != 1 {
			t.Errorf("onPage called %d times, want 1 (aborted fetches are not results)", pages)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestFetchRecordsDuration(t *testing.T) {
	const lag = 20 * time.Millisecond
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(lag)
	})
	pages, _, _ := crawlSite(t, srv.URL, Config{})
	if got := pages["/"].DurationMS; got < lag.Milliseconds() {
		t.Errorf("DurationMS = %d, want at least %d", got, lag.Milliseconds())
	}
}

func TestRunRejectsBadSeed(t *testing.T) {
	for _, seed := range []string{"ftp://example.com", "mailto:a@b.c", "/just/a/path", "://"} {
		if _, err := New(Config{}).Run(t.Context(), []string{seed}, func(Page) {}); err == nil {
			t.Errorf("Run(%q) succeeded, want an error", seed)
		}
	}
	if _, err := New(Config{}).Run(t.Context(), nil, func(Page) {}); err == nil {
		t.Error("Run with no start URLs succeeded, want an error")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		header string
		want   time.Duration
	}{
		{"", 0},
		{"5", 5 * time.Second},
		{"0", 0},
		{"-3", 0},
		{"99999999999", 24 * time.Hour},
		{"Mon, 07 Dec 2026 12:00:30 GMT", 30 * time.Second},
		{"Mon, 07 Dec 2026 11:00:00 GMT", 0}, // already past
		{"soon", 0},
	}
	for _, tt := range tests {
		if got := parseRetryAfter(tt.header, now); got != tt.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.header, got, tt.want)
		}
	}
}

func TestBackoff(t *testing.T) {
	c := New(Config{RetryBackoff: time.Second})
	for attempt, ceiling := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		for range 100 { // it is random, so sample it
			wait, ok := c.backoff(attempt, 0)
			if !ok || wait < ceiling/2 || wait > ceiling {
				t.Fatalf("backoff(%d) = %v, %v; want between %v and %v", attempt, wait, ok, ceiling/2, ceiling)
			}
		}
	}
	if wait, ok := c.backoff(0, 10*time.Second); !ok || wait != 10*time.Second {
		t.Errorf("with Retry-After 10s: got %v, %v; want the server's 10s", wait, ok)
	}
	if _, ok := c.backoff(0, time.Hour); ok {
		t.Error("with Retry-After 1h: want to give up, not wait")
	}
}

func TestProductToken(t *testing.T) {
	tests := map[string]string{
		"grawl/0.1":                         "grawl",
		"grawl":                             "grawl",
		"MyBot/2.0 (+https://example.com/)": "MyBot",
		"Some Bot":                          "Some",
	}
	for ua, want := range tests {
		if got := productToken(ua); got != want {
			t.Errorf("productToken(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct {
		in   string
		want string // "" means rejected
	}{
		{"https://Example.COM/Path", "https://example.com/Path"},
		{"https://example.com", "https://example.com/"},
		{"https://example.com/a#section", "https://example.com/a"},
		{"https://example.com:443/a", "https://example.com/a"},
		{"http://example.com:80/a", "http://example.com/a"},
		{"http://example.com:8080/a", "http://example.com:8080/a"},
		{"https://user:pw@example.com/a", "https://example.com/a"},
		{"https://example.com/a?b=2&a=1", "https://example.com/a?b=2&a=1"},
		{"mailto:someone@example.com", ""},
		{"javascript:void(0)", ""},
		{"ftp://example.com/file", ""},
		{"https:///no-host", ""},
	}
	for _, tt := range tests {
		u, err := url.Parse(tt.in)
		if err != nil {
			t.Fatalf("parse %q: %v", tt.in, err)
		}
		got, ok := Normalize(u)
		if got != tt.want || ok != (tt.want != "") {
			t.Errorf("Normalize(%q) = %q, %v; want %q", tt.in, got, ok, tt.want)
		}
	}
}

func TestParseHTML(t *testing.T) {
	base, _ := url.Parse("https://example.com/docs/intro")
	tests := []struct {
		name      string
		html      string
		wantTitle string
		wantLinks []string
	}{
		{
			name:      "relative, absolute and root-relative links",
			html:      "<title> Intro |\n    Docs </title>" + `<a href="next">n</a><a href="/top">t</a><a href="https://other.org/x">o</a>`,
			wantTitle: "Intro | Docs",
			wantLinks: []string{"https://example.com/docs/next", "https://example.com/top", "https://other.org/x"},
		},
		{
			name:      "duplicates and fragments collapse",
			html:      `<a href="next">1</a><a href="next#a">2</a><a href="./next">3</a>`,
			wantLinks: []string{"https://example.com/docs/next"},
		},
		{
			name:      "base href changes resolution",
			html:      `<base href="/other/"><a href="page">p</a>`,
			wantLinks: []string{"https://example.com/other/page"},
		},
		{
			name:      "non-http schemes and anchors without href are skipped",
			html:      `<a name="x">x</a><a href="mailto:a@b.c">m</a><a href="tel:123">t</a><a href="javascript:go()">j</a>`,
			wantLinks: nil,
		},
		{
			name:      "broken markup still yields links",
			html:      `<div><a href="/ok">ok</a><p><a href="/also`,
			wantLinks: []string{"https://example.com/ok"},
		},
		{
			name:      "only the first title counts",
			html:      `<title>One</title><svg><title>Two</title></svg>`,
			wantTitle: "One",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseHTML(strings.NewReader(tt.html), base)
			if got.Title != tt.wantTitle {
				t.Errorf("title = %q, want %q", got.Title, tt.wantTitle)
			}
			if !slices.Equal(got.Links, tt.wantLinks) {
				t.Errorf("links = %v, want %v", got.Links, tt.wantLinks)
			}
		})
	}
}
