package crawler

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/darasus/grawl/warc"
)

func TestToMarkdown(t *testing.T) {
	base, _ := url.Parse("https://example.com/docs/intro/")
	tests := []struct {
		name    string
		html    string
		has     []string
		hasNot  []string
		isExact string // if set, the whole output must equal this
	}{
		{
			name: "main content, without the furniture around it",
			html: `<html><head><title>T</title><style>.x{color:red}</style></head><body>
				<header><a href="/">Site name</a></header>
				<nav><a href="/menu">Menu item</a></nav>
				<main>
					<h1>Guide</h1>
					<p>Hello <strong>world</strong>, see <a href="../other">the other page</a>.</p>
					<ul><li>one</li><li>two</li></ul>
					<pre><code>go test ./...</code></pre>
					<img src="/pic.png" alt="A picture">
					<script>alert(1)</script>
					<form><input name="q"><button>Search</button></form>
				</main>
				<footer>Copyright</footer></body></html>`,
			has: []string{
				"# Guide",
				"Hello **world**, see [the other page](https://example.com/docs/other).",
				"- one\n- two",
				"go test ./...",
				"![A picture](https://example.com/pic.png)",
			},
			hasNot: []string{"Site name", "Menu item", "Copyright", "alert(1)", "Search", "color:red"},
		},
		{
			name: "a lone article is the content, and keeps its own header",
			html: `<body><div id="wrap"><header>Site header</header>
				<article><header><h1>Post title</h1></header><p>Text.</p><footer>By someone</footer></article>
				<aside>Sidebar</aside><footer>Site footer</footer></div></body>`,
			has:    []string{"# Post title", "Text.", "By someone"},
			hasNot: []string{"Site header", "Sidebar", "Site footer"},
		},
		{
			name: "a listing of articles falls back to the body, minus its furniture",
			html: `<body><header>Site header</header><div>
				<article><header><h2>First</h2></header></article>
				<article><header><h2>Second</h2></header></article>
				</div><footer>Site footer</footer></body>`,
			has:    []string{"## First", "## Second"},
			hasNot: []string{"Site header", "Site footer"},
		},
		{
			name:   "hidden elements are skipped",
			html:   `<body><p>Shown</p><p hidden>Secret</p><div aria-hidden="true">Decoration</div></body>`,
			has:    []string{"Shown"},
			hasNot: []string{"Secret", "Decoration"},
		},
		{
			name: "role=main works like <main>",
			html: `<body><div>Chrome</div><div role="main"><p>Content</p></div></body>`,
			has:  []string{"Content"}, hasNot: []string{"Chrome"},
		},
		{
			name: "base href decides where relative links point",
			html: `<head><base href="https://cdn.example.net/assets/"></head><body><a href="file">f</a></body>`,
			has:  []string{"[f](https://cdn.example.net/assets/file)"},
		},
		{
			name: "tables become Markdown tables",
			html: `<body><table><tr><th>Name</th><th>Qty</th></tr><tr><td>Apples</td><td>3</td></tr></table></body>`,
			has:  []string{"| Name", "| Apples", "---"},
		},
		{
			name:    "an empty page is an empty string",
			html:    `<body><script>only()</script></body>`,
			isExact: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toMarkdown([]byte(tt.html), base)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.has {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for _, unwanted := range tt.hasNot {
				if strings.Contains(got, unwanted) {
					t.Errorf("found %q, which should have been left out, in:\n%s", unwanted, got)
				}
			}
			if tt.has == nil && got != tt.isExact {
				t.Errorf("got %q, want %q", got, tt.isExact)
			}
		})
	}
}

func TestRunMarkdown(t *testing.T) {
	srv := newSite(t, "")
	pages, _, _ := crawlSite(t, srv.URL, Config{MaxDepth: 1, Markdown: true})
	if md := pages["/a"].Markdown; !strings.Contains(md, "[c]("+srv.URL+"/c)") {
		t.Errorf("/a as Markdown = %q, want its link to /c, made absolute", md)
	}
	// Links are still extracted for crawling when Markdown is on.
	if len(pages["/"].Links) == 0 {
		t.Error("the seed page has no links")
	}

	pages, _, _ = crawlSite(t, srv.URL, Config{MaxDepth: 1})
	if md := pages["/a"].Markdown; md != "" {
		t.Errorf("without Config.Markdown, Markdown = %q, want it empty", md)
	}
}

// gzipped writes body compressed, as a server does for a client that
// said it accepts gzip.
func gzipped(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Content-Encoding", "gzip")
	zw := gzip.NewWriter(w)
	io.WriteString(zw, body)
	zw.Close()
}

func TestCompressedPages(t *testing.T) {
	const page = `<title>Squeezed</title><a href="/next">next</a>`
	var sawAcceptGzip atomic.Bool
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		sawAcceptGzip.Store(strings.Contains(r.Header.Get("Accept-Encoding"), "gzip"))
		gzipped(w, page)
	})

	var archive bytes.Buffer
	pages, _, _ := crawlSite(t, srv.URL, Config{WARC: warc.NewWriter(&archive, false)})
	if !sawAcceptGzip.Load() {
		t.Error("the request did not offer to accept gzip")
	}
	got := pages["/"]
	if got.Title != "Squeezed" || len(got.Links) != 1 || got.Bytes != int64(len(page)) {
		t.Errorf("page = %+v, want it decompressed and parsed", got)
	}

	// The archive holds what the server sent: still compressed, and
	// labelled as such.
	response := responsesIn(t, &archive)[srv.URL+"/"]
	head, body, _ := bytes.Cut(response.Block, []byte("\r\n\r\n"))
	if !bytes.Contains(head, []byte("Content-Encoding: gzip")) {
		t.Errorf("archived headers lack Content-Encoding:\n%s", head)
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("archived body is not gzip: %v", err)
	}
	if plain, _ := io.ReadAll(zr); string(plain) != page {
		t.Errorf("archived body decompresses to %q, want the page", plain)
	}
}

// responsesIn reads a WARC file and returns its response records by URL,
// checking on the way that every request record points at a response.
func responsesIn(t *testing.T, archive io.Reader) map[string]warc.Record {
	t.Helper()
	records, err := warc.ReadAll(archive)
	if err != nil {
		t.Fatalf("reading archive: %v", err)
	}
	if len(records) == 0 || records[0].Type != warc.TypeInfo {
		t.Fatalf("archive does not open with a warcinfo record")
	}
	responses := make(map[string]warc.Record)
	ids := make(map[string]bool)
	for _, rec := range records {
		if rec.Type == warc.TypeResponse {
			if _, dup := responses[rec.TargetURI]; dup {
				t.Errorf("%s is archived twice", rec.TargetURI)
			}
			responses[rec.TargetURI] = rec
			ids[rec.ID] = true
		}
	}
	for _, rec := range records {
		if rec.Type == warc.TypeRequest && !ids[rec.ConcurrentTo] {
			t.Errorf("request for %s points at no response", rec.TargetURI)
		}
	}
	return responses
}

func TestRunWritesWARC(t *testing.T) {
	srv := newSite(t, "")
	var archive bytes.Buffer
	crawlSite(t, srv.URL, Config{MaxDepth: -1, WARC: warc.NewWriter(&archive, true)})

	records, err := warc.ReadAll(bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	// One warcinfo, then a response and a request for each of 7 URLs.
	if len(records) != 15 {
		t.Errorf("archive holds %d records, want 15", len(records))
	}

	responses := responsesIn(t, &archive)
	tests := map[string][]string{
		// path → things its archived response must contain
		"/":         {"HTTP/1.1 200 OK\r\n", "Content-Type: text/html", "<title>Home</title>"},
		"/missing":  {"HTTP/1.1 404 Not Found\r\n"},      // errors are part of the record
		"/file.pdf": {"HTTP/1.1 200 OK\r\n", "%PDF-1.7"}, // and so is what we do not parse
	}
	for path, wants := range tests {
		rec, ok := responses[srv.URL+path]
		if !ok {
			t.Errorf("%s is not in the archive", path)
			continue
		}
		for _, want := range wants {
			if !bytes.Contains(rec.Block, []byte(want)) {
				t.Errorf("archived %s lacks %q:\n%s", path, want, rec.Block)
			}
		}
	}

	for _, rec := range records {
		if rec.Type == warc.TypeRequest && rec.TargetURI == srv.URL+"/a" {
			host := strings.TrimPrefix(srv.URL, "http://")
			want := "GET /a HTTP/1.1\r\nHost: " + host + "\r\n"
			if !bytes.HasPrefix(rec.Block, []byte(want)) || !bytes.Contains(rec.Block, []byte("User-Agent: grawl/0.1\r\n")) {
				t.Errorf("archived request for /a:\n%s", rec.Block)
			}
		}
	}
}

func TestWARCHoldsOnlyTheFinalAttempt(t *testing.T) {
	var hits atomic.Int32
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && hits.Add(1) <= 2 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		servePages(w, r, map[string]string{"/": "<title>Made it</title>"})
	})
	var archive bytes.Buffer
	crawlSite(t, srv.URL, Config{WARC: warc.NewWriter(&archive, false)})

	rec := responsesIn(t, &archive)[srv.URL+"/"] // responsesIn fails on a URL archived twice
	if !bytes.Contains(rec.Block, []byte("Made it")) {
		t.Errorf("archived response is not the successful one:\n%s", rec.Block)
	}
}

func TestLongPagesAreTruncated(t *testing.T) {
	const limit = 1000
	long := "<title>Long</title><a href='/early'>e</a>" + strings.Repeat("<p>filler</p>", 500) + "<a href='/late'>l</a>"
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		servePages(w, r, map[string]string{"/": long, "/exact": long[:limit]})
	})

	for _, archiving := range []bool{false, true} {
		cfg := Config{MaxBody: limit}
		var archive bytes.Buffer
		if archiving {
			cfg.WARC = warc.NewWriter(&archive, false)
		}
		pages, _, _ := crawlSite(t, srv.URL, cfg)
		got := pages["/"]
		if !got.Truncated || got.Bytes != limit {
			t.Errorf("archiving=%v: Truncated=%v Bytes=%d, want true and %d", archiving, got.Truncated, got.Bytes, limit)
		}
		if len(got.Links) != 1 || !strings.HasSuffix(got.Links[0], "/early") {
			t.Errorf("archiving=%v: links = %v, want only the one inside the limit", archiving, got.Links)
		}
		if archiving {
			rec := responsesIn(t, &archive)[srv.URL+"/"]
			_, body, _ := bytes.Cut(rec.Block, []byte("\r\n\r\n"))
			if rec.Truncated != "length" || len(body) != limit {
				t.Errorf("archived record: Truncated=%q, %d body bytes; want \"length\" and %d", rec.Truncated, len(body), limit)
			}
		}
	}

	// A page of exactly the limit is whole.
	pages, _, _ := crawlSite(t, srv.URL+"/exact", Config{MaxBody: limit})
	if got := pages["/exact"]; got.Truncated || got.Bytes != limit {
		t.Errorf("a page of exactly MaxBody: Truncated=%v Bytes=%d, want false and %d", got.Truncated, got.Bytes, limit)
	}
}

// A server that promises 1000 bytes, sends a few and hangs up. The few
// bytes parse fine as HTML, which is exactly the trap: the page must be
// reported as failed, not as a short page.
func TestDroppedConnectionIsNotAShortPage(t *testing.T) {
	var hits atomic.Int32
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		// Hijack takes the raw connection away from net/http, so the
		// test can misbehave in ways a handler normally cannot.
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: 1000\r\n\r\n")
		buf.WriteString(`<title>Half</title><a href="/found">found</a>`)
		buf.Flush()
		conn.Close()
	})

	for _, archiving := range []bool{false, true} {
		hits.Store(0)
		cfg := Config{MaxDepth: 1}
		var archive bytes.Buffer
		if archiving {
			cfg.WARC = warc.NewWriter(&archive, false)
		}
		pages, paths, stats := crawlSite(t, srv.URL, cfg)
		got := pages["/"]
		if !strings.HasPrefix(got.Error, "reading body") || got.Retries != 2 {
			t.Errorf("archiving=%v: error %q after %d retries, want a read error after 2", archiving, got.Error, got.Retries)
		}
		if len(paths) != 1 || hits.Load() != 3 || stats.Failed != 1 {
			t.Errorf("archiving=%v: fetched %v in %d requests, %d failed; want only / in 3 requests, failed", archiving, paths, hits.Load(), stats.Failed)
		}
	}
}

// failingWriter accepts a number of writes, then reports a full disk.
type failingWriter struct{ writesLeft int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.writesLeft <= 0 {
		return 0, errors.New("no space left on device")
	}
	w.writesLeft--
	return len(p), nil
}

func TestRunStopsWhenTheArchiveFails(t *testing.T) {
	srv := newSite(t, "")
	tests := map[string]int{
		"at the very first record": 0,
		"in the middle of a crawl": 3,
	}
	for name, writes := range tests {
		pages := 0
		cfg := Config{MaxDepth: -1, WARC: warc.NewWriter(&failingWriter{writesLeft: writes}, false)}
		_, err := New(cfg).Run(t.Context(), []string{srv.URL}, func(Page) { pages++ })
		if err == nil || !strings.Contains(err.Error(), "writing archive") {
			t.Errorf("%s: Run returned %v, want a 'writing archive' error", name, err)
		}
		if pages >= len(wholeSite) {
			t.Errorf("%s: the crawl ran to the end (%d pages) despite the failure", name, pages)
		}
	}
}

func ExamplePage_markdown() {
	// What a consumer of the JSON lines sees for one page with -markdown.
	base, _ := url.Parse("https://example.com/")
	md, _ := toMarkdown([]byte(`<nav>Menu</nav><main><h1>Hello</h1><p>Read <a href="/more">more</a>.</p></main>`), base)
	fmt.Println(md)
	// Output:
	// # Hello
	//
	// Read [more](https://example.com/more).
}
