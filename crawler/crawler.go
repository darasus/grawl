// Package crawler implements a polite breadth-first web crawler. It can
// stay on one site, cover several, or follow links across the web.
package crawler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/darasus/grawl/robots"
	"github.com/darasus/grawl/warc"
)

const (
	// A wait longer than this is not a retry any more; give up on the URL.
	maxBackoff = time.Minute
	// A robots.txt asking for more than this between requests is honoured
	// only up to here, so one line in a file cannot stall a crawl for days.
	maxCrawlDelay = time.Minute
)

// Config controls a crawl. The zero value of a field means "use the
// default", except where noted.
type Config struct {
	Scope      Scope // how far from the start URLs to go (default ScopeHost)
	MaxDepth   int   // link hops from a start URL; 0 = start URLs only, negative = unlimited
	MaxPages   int   // stop after this many pages; 0 = unlimited
	MaxPerHost int   // URLs taken from any one host; 0 = unlimited

	Workers int           // concurrent requests in total (default 32)
	PerHost int           // concurrent requests to one host (default 2)
	Delay   time.Duration // minimum gap between requests to one host; 0 = none
	Timeout time.Duration // per request, body included (default 15s)
	MaxBody int64         // bytes read per page (default 5 MiB)

	MaxRetries   int           // tries after a temporary failure (default 2; negative = none)
	RetryBackoff time.Duration // wait before the first retry, doubling after (default 1s)

	IgnoreRobots bool   // do not fetch or obey robots.txt
	UserAgent    string // default "grawl/0.1"

	// AllowPrivate lets links lead to loopback and private network
	// addresses. Hosts named as start URLs are always allowed. It has no
	// effect if Client is set.
	AllowPrivate bool

	// Markdown fills Page.Markdown with the main content of each HTML
	// page, converted to Markdown.
	Markdown bool

	// WARC, if set, receives every response in full, as WARC records:
	// redirects, errors, images and all, as the server sent them.
	WARC *warc.Writer

	// StateDir is where the crawl keeps a journal of its progress. Run
	// again with the same start URLs and StateDir and the crawl picks up
	// where it stopped. Empty means keep everything in memory.
	StateDir string

	// ProgressEvery is how often a progress line is logged; 0 = never.
	ProgressEvery time.Duration

	Logger *slog.Logger // default: discard
	Client *http.Client // default: a client built for crawling
}

// Stats summarises a finished crawl.
type Stats struct {
	Fetched    int // pages that came back 2xx
	Redirected int // pages that came back as a redirect
	Failed     int // network errors and other statuses, after retries
	Blocked    int // URLs robots.txt told us not to fetch
	Capped     int // URLs left out because their host reached MaxPerHost
	Retried    int // requests repeated after a temporary failure
	Skipped    int // URLs still queued when a limit or cancellation ended the crawl
	Hosts      int // hosts the crawl has URLs for
	Elapsed    time.Duration
}

// Crawler runs crawls. Create one with New.
type Crawler struct {
	cfg Config
	log *slog.Logger

	// openJournal is a field so that a test can hand the crawl a journal
	// that is about to fail. Functions are values in Go; swapping one is
	// the lightest way to give a test a seam.
	openJournal func(dir string, seeds []string) (*journal, savedCrawl, error)
}

// New returns a Crawler with defaults filled in.
func New(cfg Config) *Crawler {
	if cfg.Workers <= 0 {
		cfg.Workers = 32
	}
	if cfg.PerHost <= 0 {
		cfg.PerHost = 2
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 5 << 20
	}
	switch {
	case cfg.MaxRetries == 0:
		cfg.MaxRetries = 2
	case cfg.MaxRetries < 0:
		cfg.MaxRetries = 0
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = time.Second
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "grawl/0.1"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Crawler{cfg: cfg, log: cfg.Logger, openJournal: openJournal}
}

// crawl is the state of one Run. Only the coordinator goroutine touches it.
type crawl struct {
	*Crawler  // embedded: c.cfg, c.log and c.backoff are reachable directly
	ctx       context.Context
	abort     context.CancelCauseFunc // stops the crawl from the inside, with a reason
	frontier  *frontier
	journal   *journal        // nil when the crawl is not resumable
	scope     *scopeSet       // where the crawl may go
	seedHosts map[string]bool // host names of the start URLs
	stats     Stats
	emitted   int // pages reported, earlier runs included
	onPage    func(Page)
}

// Run crawls from the start URLs until the frontier is empty, a limit is
// hit, or ctx is cancelled. onPage is called once per page, always from
// the same goroutine, so it needs no locking.
//
// If ctx is cancelled, Run waits for in-flight requests to abort, then
// returns the stats so far together with ctx's error.
//
// With cfg.StateDir set, the crawl continues the one saved there, if any.
// Pages finished in earlier runs are not fetched or reported again, and
// MaxPages counts them. Stats describe this run only.
//
// # How it works
//
// There is one coordinator (this function) and cfg.Workers workers.
//
//	coordinator ──jobs──▶ workers ──results──▶ coordinator
//
// The coordinator owns all crawl state: the frontier, the scope, the
// counters. Workers own nothing; they turn a job into a result. Because
// only one goroutine ever touches the state, there is no mutex anywhere.
func (c *Crawler) Run(ctx context.Context, seeds []string, onPage func(Page)) (Stats, error) {
	starts, err := normalizeSeeds(seeds)
	if err != nil {
		return Stats{}, err
	}

	// abort stops the crawl from the inside, with a reason. It is used
	// when the journal or the archive cannot be written: carrying on
	// would mean work that is silently lost.
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)

	run := &crawl{
		Crawler:   c,
		ctx:       ctx,
		abort:     abort,
		frontier:  newFrontier(c.cfg.Delay, c.cfg.PerHost, c.cfg.MaxPerHost, !c.cfg.IgnoreRobots),
		scope:     newScopeSet(c.cfg.Scope),
		seedHosts: make(map[string]bool),
		onPage:    onPage,
	}
	for _, start := range starts {
		run.scope.add(start)
		u, _ := url.Parse(start)
		run.seedHosts[u.Hostname()] = true
	}

	fetch := c.newFetcher(run.seedHosts)
	defer fetch.close()

	var saved savedCrawl
	if c.cfg.StateDir != "" {
		run.journal, saved, err = c.openJournal(c.cfg.StateDir, starts)
		if err != nil {
			return Stats{}, err
		}
		defer run.journal.close()
	}
	if len(saved.urls) == 0 {
		for _, start := range starts {
			run.frontier.add(start, 0)
			run.journal.add(start, 0)
		}
	} else {
		for _, key := range saved.scope {
			run.scope.keys[key] = true
		}
		for _, u := range saved.urls {
			run.frontier.restore(u.url, u.depth, u.done)
		}
		run.emitted = saved.done
		c.log.Info("resuming", "done", saved.done, "queued", run.frontier.queued)
		if saved.tornBytes > 0 {
			c.log.Warn("the last run was cut off mid-write; dropped its unfinished record",
				"bytes", saved.tornBytes)
		}
	}
	if err := run.journal.commit(); err != nil {
		return Stats{}, err
	}
	if c.cfg.WARC != nil {
		if err := c.cfg.WARC.Write(warc.Info(c.cfg.UserAgent)); err != nil {
			return Stats{}, fmt.Errorf("writing archive: %w", err)
		}
	}

	// Unbuffered channels: a send completes only when a receiver takes the
	// value. So "a job was sent" means "a worker has it", which keeps the
	// inflight counts below exact.
	jobs := make(chan job)
	results := make(chan result)

	var wg sync.WaitGroup
	for range c.cfg.Workers {
		wg.Go(func() {
			// Ranging over a channel ends when the channel is closed and
			// drained. Closing jobs is how the coordinator stops workers.
			// Every job must produce exactly one result, or the
			// coordinator would wait for it forever.
			for j := range jobs {
				if j.robots {
					results <- fetch.robotsTxt(ctx, j)
				} else {
					results <- fetch.page(ctx, j)
				}
			}
		})
	}

	// A nil channel never delivers, so with ProgressEvery at zero the
	// progress case in the select below is simply never taken.
	var progress <-chan time.Time
	if c.cfg.ProgressEvery > 0 {
		ticker := time.NewTicker(c.cfg.ProgressEvery)
		defer ticker.Stop()
		progress = ticker.C
	}

	var (
		began         = time.Now()
		inflight      = 0 // jobs handed to workers whose results we have not read
		inflightPages = 0 // the same, not counting robots.txt fetches
		done          = ctx.Done()
		stopping      = false
	)

	for {
		// A send on a nil channel blocks forever, and so does a receive.
		// A nil channel in a select is therefore a case that is switched
		// off. Each pass decides which cases are live.
		var (
			out   chan<- job
			next  job
			timer <-chan time.Time
		)
		underLimit := c.cfg.MaxPages <= 0 || run.emitted+inflightPages < c.cfg.MaxPages
		if !stopping && underLimit {
			j, wait, ok := run.frontier.peek(time.Now())
			switch {
			case ok:
				out, next = jobs, j
			case wait > 0:
				// Every host with work is inside its delay. Wake up when
				// the first one is due.
				timer = time.After(wait)
			}
		}

		// Nothing to send, nothing to wait for, nothing coming back: the
		// crawl is over. This is the whole termination condition.
		if out == nil && timer == nil && inflight == 0 {
			break
		}

		select {
		case out <- next:
			run.frontier.pop(next, time.Now())
			inflight++
			if !next.robots {
				inflightPages++
			}

		case r := <-results:
			inflight--
			run.frontier.finish(r.job)
			if r.job.robots {
				run.handleRobots(r)
			} else {
				inflightPages--
				run.handlePage(r)
				if err := run.journal.commit(); err != nil {
					abort(fmt.Errorf("saving crawl state: %w", err))
				}
			}

		case <-timer:
			// Nothing to do; the next pass will find a host that is ready.

		case <-progress:
			pages := run.stats.Fetched + run.stats.Redirected + run.stats.Failed
			c.log.Info("progress", "pages", pages, "queued", run.frontier.queued,
				"hosts", len(run.frontier.hosts), "in_flight", inflight,
				"pages_per_sec", fmt.Sprintf("%.1f", float64(pages)/time.Since(began).Seconds()))

		case <-done:
			// Stop handing out work, but keep looping to collect the
			// results of requests that are being aborted. Setting done to
			// nil switches this case off so it does not fire again.
			stopping = true
			done = nil
		}
	}

	close(jobs)
	wg.Wait()

	run.stats.Skipped = run.frontier.queued
	run.stats.Hosts = len(run.frontier.hosts)
	run.stats.Elapsed = time.Since(began)
	// Cause is the reason given to abort, or the caller's own
	// cancellation, or nil if the crawl ran to the end.
	if err := context.Cause(ctx); err != nil {
		return run.stats, err
	}
	return run.stats, run.journal.close()
}

// handlePage deals with the result of fetching a page: retry it, or record
// it and queue what it links to.
func (c *crawl) handlePage(r result) {
	page := r.page
	if page.Error != "" && c.ctx.Err() != nil {
		return // aborted by cancellation, not a real result
	}

	if r.retry && r.job.attempt < c.cfg.MaxRetries {
		if wait, ok := c.backoff(r.job.attempt, r.retryAfter); ok {
			c.log.Debug("will retry", "url", page.URL, "err", page.Error, "in", wait)
			c.frontier.retry(r.job, time.Now().Add(wait))
			c.stats.Retried++
			return
		}
	}

	switch {
	case page.Error != "":
		c.stats.Failed++
	case page.RedirectTo != "":
		c.stats.Redirected++
	default:
		c.stats.Fetched++
	}
	c.emitted++
	c.log.Debug("fetched", "url", page.URL, "status", page.Status, "depth", page.Depth,
		"links", len(page.Links), "queued", c.frontier.queued)
	c.onPage(page)
	if r.archive != nil {
		if err := c.cfg.WARC.Append(r.archive); err != nil {
			c.abort(fmt.Errorf("writing archive: %w", err))
		}
	}

	// The order matters for resuming: first the page's links go into the
	// journal, then the page is marked done. See the journal type.
	c.follow(page)
	c.journal.done(page.URL)
}

// follow queues the URLs a page leads to.
func (c *crawl) follow(page Page) {
	if page.RedirectTo != "" {
		// A redirect is the same page at another address, so it keeps its
		// depth. A start URL that redirects (example.com →
		// www.example.com) moves the site, and the crawl moves with it.
		if page.Depth == 0 {
			if key := c.scope.add(page.RedirectTo); key != "" {
				c.journal.scope(key)
			}
		}
		c.enqueue(page.RedirectTo, page.Depth)
		return
	}
	if c.cfg.MaxDepth >= 0 && page.Depth >= c.cfg.MaxDepth {
		return
	}
	for _, link := range page.Links {
		c.enqueue(link, page.Depth+1)
	}
}

func (c *crawl) enqueue(rawURL string, depth int) {
	if !c.scope.contains(rawURL) {
		return
	}
	switch c.frontier.add(rawURL, depth) {
	case added:
		c.journal.add(rawURL, depth)
	case blocked:
		c.stats.Blocked++
		c.log.Debug("blocked by robots.txt", "url", rawURL)
	case capped:
		c.stats.Capped++
	}
}

// handleRobots deals with the result of fetching a host's robots.txt.
func (c *crawl) handleRobots(r result) {
	rules := r.rules
	if rules == nil {
		if c.ctx.Err() != nil {
			return
		}
		if r.retry && r.job.attempt < c.cfg.MaxRetries {
			if wait, ok := c.backoff(r.job.attempt, r.retryAfter); ok {
				c.log.Debug("will retry robots.txt", "host", r.job.host, "err", r.err, "in", wait)
				c.frontier.retryRobots(r.job.host, time.Now().Add(wait))
				c.stats.Retried++
				return
			}
		}
		// On a site you asked for, this explains an empty crawl. Among
		// the thousands of hosts of a wide crawl, dead ones are routine.
		level := slog.LevelDebug
		if c.seedHosts[hostname(r.job.host)] {
			level = slog.LevelWarn
		}
		c.log.Log(c.ctx, level, "robots.txt could not be fetched; leaving this host alone",
			"host", r.job.host, "err", r.err)
		rules = robots.DisallowAll()
	}

	delay := c.cfg.Delay
	if rules.CrawlDelay > delay {
		delay = min(rules.CrawlDelay, maxCrawlDelay)
		c.log.Debug("robots.txt asks for a slower crawl", "host", r.job.host, "delay", delay)
	}
	dropped := c.frontier.setRules(r.job.host, rules, delay)
	c.stats.Blocked += dropped
	if dropped > 0 {
		c.log.Debug("blocked by robots.txt", "host", r.job.host, "urls", dropped)
	}
}

// newFetcher builds the HTTP side of one crawl.
func (c *Crawler) newFetcher(seedHosts map[string]bool) *fetcher {
	f := &fetcher{
		userAgent:  c.cfg.UserAgent,
		agentToken: productToken(c.cfg.UserAgent),
		maxBody:    c.cfg.MaxBody,
		markdown:   c.cfg.Markdown,
		warc:       c.cfg.WARC,
	}
	base := c.cfg.Client
	if base == nil {
		f.transport = newTransport(c.cfg, seedHosts)
		base = &http.Client{Transport: f.transport, Timeout: c.cfg.Timeout}
	}

	// Two clients sharing one connection pool. An http.Client is a small
	// struct of settings, so copying it is cheap and leaves the caller's
	// client untouched.
	pages := *base
	pages.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // hand the 3xx back to us
	}
	robotsClient := *base
	f.pages, f.robots = &pages, &robotsClient
	return f
}

// normalizeSeeds validates the start URLs and removes repeats, keeping
// their order.
func normalizeSeeds(seeds []string) ([]string, error) {
	if len(seeds) == 0 {
		return nil, errors.New("no start URL given")
	}
	var starts []string
	seen := make(map[string]bool)
	for _, seed := range seeds {
		u, err := url.Parse(seed)
		if err != nil {
			return nil, fmt.Errorf("start URL %q: %w", seed, err)
		}
		start, ok := Normalize(u)
		if !ok {
			return nil, fmt.Errorf("start URL %q: must be an http or https URL", seed)
		}
		if !seen[start] {
			seen[start] = true
			starts = append(starts, start)
		}
	}
	return starts, nil
}

// backoff returns how long to wait before retry number attempt+1. It
// reports false if the wait would be too long to be worth it.
func (c *Crawler) backoff(attempt int, retryAfter time.Duration) (time.Duration, bool) {
	// Doubling each time: 1s, 2s, 4s. Then pick a random point in the
	// upper half, so that many URLs failing together do not all come back
	// at the same instant.
	wait := c.cfg.RetryBackoff << attempt
	wait = wait/2 + rand.N(wait/2+1)
	// If the server named a time, it knows better than we do.
	wait = max(wait, retryAfter)
	return wait, wait <= maxBackoff
}

// productToken returns the name a crawler goes by in robots.txt files: its
// User-Agent up to the first slash or space. "grawl/0.1 (+https://…)" is
// "grawl".
func productToken(userAgent string) string {
	if i := strings.IndexAny(userAgent, "/ "); i >= 0 {
		return userAgent[:i]
	}
	return userAgent
}

// hostname strips the port, if any, from a host[:port].
func hostname(hostport string) string {
	u := url.URL{Host: hostport}
	return u.Hostname()
}
