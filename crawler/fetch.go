package crawler

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html/charset"

	"github.com/darasus/grawl/robots"
	"github.com/darasus/grawl/warc"
)

// Page is the record of one URL: what came back, or why nothing did.
type Page struct {
	URL         string   `json:"url"`
	Depth       int      `json:"depth"`
	Status      int      `json:"status,omitempty"`
	RedirectTo  string   `json:"redirect_to,omitempty"`
	ContentType string   `json:"content_type,omitempty"`
	Title       string   `json:"title,omitempty"`
	Bytes       int64    `json:"bytes"`               // of HTML read, after decompression
	Truncated   bool     `json:"truncated,omitempty"` // the page was longer than MaxBody
	DurationMS  int64    `json:"duration_ms"`         // of the last attempt
	Retries     int      `json:"retries,omitempty"`
	Links       []string `json:"links,omitempty"`
	Markdown    string   `json:"markdown,omitempty"` // with Config.Markdown
	Error       string   `json:"error,omitempty"`
}

// result is what a worker hands back to the coordinator for one job.
type result struct {
	job   job
	page  Page          // for page jobs
	rules *robots.Rules // for robots jobs; nil if the fetch failed
	err   string        // for robots jobs: why it failed

	// archive holds the exchange as encoded WARC records, when the crawl
	// is writing an archive. The worker does the encoding and compressing;
	// the coordinator only appends the bytes to the file.
	archive []byte

	// retry is set when the failure looks temporary: a timeout, a dropped
	// connection, a 429 or a 503. retryAfter is how long the server asked
	// us to wait, if it said.
	retry      bool
	retryAfter time.Duration
}

const (
	acceptHTML    = "text/html,application/xhtml+xml;q=0.9,*/*;q=0.1"
	acceptText    = "text/plain,*/*;q=0.1"
	maxRobotsBody = 512 << 10 // the RFC asks parsers to accept at least 500 KiB
)

type fetcher struct {
	pages      *http.Client    // never follows redirects
	robots     *http.Client    // follows them
	transport  *http.Transport // ours to clean up; nil if the caller brought a client
	userAgent  string
	agentToken string // the name robots.txt files know us by
	maxBody    int64
	markdown   bool
	warc       *warc.Writer // nil when no archive is being written
}

// close drops the connections kept open for reuse.
func (f *fetcher) close() {
	if f.transport != nil {
		f.transport.CloseIdleConnections()
	}
}

func (f *fetcher) get(ctx context.Context, client *http.Client, rawURL, accept string, header http.Header) (*http.Response, error) {
	// The request carries ctx, so cancelling the crawl aborts the dial,
	// the TLS handshake and the body read, wherever the request happens
	// to be.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", f.userAgent)
	req.Header.Set("Accept", accept)
	for name, values := range header {
		req.Header[name] = values
	}
	return client.Do(req)
}

// Asking for gzip ourselves has a side effect we want. When net/http adds
// this header on its own, it also quietly decompresses the response and
// hides that it was ever compressed. When the caller sets it, net/http
// stays out of the way, and we see the bytes the server really sent, which
// is what an archive should hold.
var wantGzip = http.Header{"Accept-Encoding": {"gzip"}}

// page downloads one URL and, if it is HTML, extracts its title and links.
// A failed fetch is still a result worth recording, so failures go into
// Page.Error, not a returned error.
//
// The result is named so the deferred function can set the duration on it.
// With an unnamed result, `return res` copies res out first and the
// deferred write lands on a local nobody reads.
func (f *fetcher) page(ctx context.Context, j job) (res result) {
	res.job = j
	res.page = Page{URL: j.url, Depth: j.depth, Retries: j.attempt}
	p := &res.page
	start := time.Now()
	defer func() { p.DurationMS = time.Since(start).Milliseconds() }()

	resp, err := f.get(ctx, f.pages, j.url, acceptHTML, wantGzip)
	if err != nil {
		p.Error = err.Error()
		res.retry = transient(ctx, err)
		return res
	}
	defer drainAndClose(resp.Body)

	p.Status = resp.StatusCode
	header := resp.Header.Get("Content-Type")
	p.ContentType, _, _ = mime.ParseMediaType(header)

	// body is where the rest of this function reads the response from:
	// straight off the network, or, when archiving, from memory.
	var body io.Reader = resp.Body
	cutShort := false // we stopped reading the raw body at the size limit
	if f.warc != nil {
		// An archive keeps every response whole, whatever its status or
		// type, so read it all before deciding anything.
		raw, truncated, err := readUpTo(resp.Body, f.maxBody)
		if err != nil {
			p.Error = "reading body: " + err.Error()
			res.retry = transient(ctx, err)
			return res
		}
		res.archive = f.archive(resp, raw, truncated, start)
		body = bytes.NewReader(raw)
		cutShort = truncated
	}

	switch {
	case isRedirect(resp.StatusCode):
		// Redirects are not followed here. The target goes back to the
		// coordinator as a URL like any other, so it is checked against
		// the scope, the seen set and robots.txt before it is fetched.
		target, err := resp.Location() // resolves a relative Location for us
		if err == nil {
			if to, ok := Normalize(target); ok {
				p.RedirectTo = to
				return res
			}
		}
		p.Error = fmt.Sprintf("status %d without a usable Location header", resp.StatusCode)
		return res

	case isTransient(resp.StatusCode):
		p.Error = fmt.Sprintf("status %d", resp.StatusCode)
		res.retry = true
		res.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return res

	case resp.StatusCode < 200 || resp.StatusCode > 299:
		p.Error = fmt.Sprintf("status %d", resp.StatusCode)
		return res
	}

	if p.ContentType != "text/html" && p.ContentType != "application/xhtml+xml" {
		return res // an image, a PDF, a download: record it, don't parse it
	}

	// Readers compose by wrapping. From the inside out: decompress, note
	// any read error, stop at the size limit, count, convert to UTF-8.
	// The parser at the end pulls the data through all of them.
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		unzipped, err := gzip.NewReader(body)
		if err != nil {
			p.Error = "decompressing body: " + err.Error()
			// A body that is not gzip at all will not improve on a
			// second try; a connection that died might.
			res.retry = !errors.Is(err, gzip.ErrHeader) && transient(ctx, err)
			return res
		}
		defer unzipped.Close()
		body = unzipped
	}
	watched := &watchedReader{r: body}
	// One byte past the limit, so that "exactly at the limit" and "more
	// than the limit" can be told apart.
	counted := &countingReader{r: io.LimitReader(watched, f.maxBody+1)}
	utf8Body, err := charset.NewReader(counted, header)
	if err != nil {
		p.Error = "decoding body: " + err.Error()
		return res
	}

	var doc parsed
	if f.markdown {
		// The Markdown converter needs the whole document as a tree, so
		// this path holds the page in memory.
		document, _ := io.ReadAll(utf8Body) // a read error is caught below
		doc = parseHTML(bytes.NewReader(document), resp.Request.URL)
		if md, err := toMarkdown(document, resp.Request.URL); err == nil {
			p.Markdown = md
		}
	} else {
		doc = parseHTML(utf8Body, resp.Request.URL)
	}

	// The parser shrugs off a body that ends early; it has to, the web is
	// full of broken HTML. But a connection that dropped halfway is not
	// broken HTML, it is half a page, and reporting it as a whole one
	// would lose the links in the other half for good.
	// (Unless we cut it short ourselves, which is truncation, not failure.)
	if watched.err != nil && !cutShort {
		p.Error = "reading body: " + watched.err.Error()
		res.retry = transient(ctx, watched.err)
		return res
	}

	p.Title = doc.Title
	p.Links = doc.Links
	p.Bytes = min(counted.n, f.maxBody)
	p.Truncated = cutShort || counted.n > f.maxBody
	return res
}

// archive encodes one HTTP exchange as two WARC records: the response,
// then the request that led to it.
func (f *fetcher) archive(resp *http.Response, body []byte, truncated bool, at time.Time) []byte {
	// WARC stores an HTTP message as it looks on an HTTP/1.1 connection,
	// even when it travelled over HTTP/2, which has no such text form.
	var message bytes.Buffer
	fmt.Fprintf(&message, "HTTP/1.1 %s\r\n", resp.Status)
	resp.Header.Write(&message)
	message.WriteString("\r\n")
	message.Write(body)

	response := warc.Record{
		Type:        warc.TypeResponse,
		ID:          warc.NewID(),
		Date:        at,
		TargetURI:   resp.Request.URL.String(),
		ContentType: "application/http; msgtype=response",
		Block:       message.Bytes(),
	}
	if truncated {
		response.Truncated = "length"
	}

	req := resp.Request
	message = bytes.Buffer{} // a fresh buffer; the old one's bytes belong to response.Block
	fmt.Fprintf(&message, "GET %s HTTP/1.1\r\nHost: %s\r\n", req.URL.RequestURI(), req.URL.Host)
	req.Header.Write(&message)
	message.WriteString("\r\n")

	request := warc.Record{
		Type:         warc.TypeRequest,
		Date:         at,
		TargetURI:    response.TargetURI,
		ContentType:  "application/http; msgtype=request",
		ConcurrentTo: response.ID,
		Block:        message.Bytes(),
	}
	return append(f.warc.Marshal(response), f.warc.Marshal(request)...)
}

// robotsTxt downloads and parses a host's robots.txt. What the status code
// means is laid down by RFC 9309:
//
//	2xx      parse it
//	4xx      there is no robots.txt: everything is allowed
//	5xx      the server is in trouble: retry, and if that fails,
//	         treat the whole host as off limits
func (f *fetcher) robotsTxt(ctx context.Context, j job) (res result) {
	res.job = j

	resp, err := f.get(ctx, f.robots, j.url, acceptText, nil)
	if err != nil {
		res.err = err.Error()
		res.retry = transient(ctx, err)
		return res
	}
	defer drainAndClose(resp.Body)

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxRobotsBody))
		if err != nil {
			res.err = err.Error()
			res.retry = transient(ctx, err)
			return res
		}
		res.rules = robots.Parse(body, f.agentToken)

	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		res.err = fmt.Sprintf("status %d", resp.StatusCode)
		res.retry = true
		res.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())

	default:
		res.rules = robots.AllowAll()
	}
	return res
}

func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// isTransient reports whether a status code describes the server's state
// right now, as opposed to a verdict on the URL.
func isTransient(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// transient reports whether a failed request is worth trying again.
func transient(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false // we were told to stop
	}
	// errors.As walks the chain of wrapped errors looking for one of this
	// type. http.Client wraps the DNS error in a *url.Error, so a plain
	// type assertion on err would miss it.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false // the name does not exist; asking again won't help
	}
	// errors.Is does the same walk, looking for one particular value.
	if errors.Is(err, errPrivateAddress) {
		return false // refused by our own guard
	}
	return true
}

// parseRetryAfter reads a Retry-After header, which is either a number of
// seconds or an HTTP date. It returns zero if the header is absent,
// malformed or in the past.
func parseRetryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	if secs, err := strconv.Atoi(value); err == nil {
		// Clamp before multiplying so a huge number cannot overflow.
		return time.Duration(min(max(secs, 0), 24*60*60)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

// readUpTo reads all of r, but keeps no more than limit bytes. truncated
// reports that there was more.
func readUpTo(r io.Reader, limit int64) (data []byte, truncated bool, err error) {
	data, err = io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return data[:limit], true, err
	}
	return data, false, err
}

// drainAndClose reads what is left of a small body before closing it. A
// connection is only returned to the pool for reuse once its response has
// been read to the end, and reusing connections spares the server a TLS
// handshake per request.
func drainAndClose(body io.ReadCloser) {
	io.CopyN(io.Discard, body, 64<<10)
	body.Close()
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// watchedReader remembers the first real error from the reader it wraps.
// io.EOF is not one: it is how a reader says "that was all".
type watchedReader struct {
	r   io.Reader
	err error
}

func (w *watchedReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if err != nil && err != io.EOF && w.err == nil {
		w.err = err
	}
	return n, err
}
