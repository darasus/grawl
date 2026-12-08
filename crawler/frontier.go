package crawler

import (
	"container/heap"
	"net/url"
	"slices"
	"time"

	"github.com/darasus/grawl/robots"
)

// job is one request waiting to be made: a page, or a host's robots.txt.
type job struct {
	url     string
	host    string
	depth   int
	attempt int  // 0 for the first try
	robots  bool // fetch robots.txt, not a page
}

// frontier is the set of URLs still to fetch, and the policy for which one
// goes next. It keeps one queue per host so that being polite to a slow
// host never holds up the others.
//
// A frontier is not safe for concurrent use. It does not need to be: only
// the coordinator goroutine touches it. It also never reads the clock; the
// caller passes the time in, which lets tests run a day of crawling in a
// microsecond.
type frontier struct {
	hosts map[string]*host
	seen  map[string]struct{}

	// ready holds the hosts that could be sent a request, the one that
	// may go soonest on top. A host waiting for its robots.txt, at its
	// concurrency limit, or with nothing queued is not in it. Finding the
	// next job is therefore a look at the top of a heap, however many
	// thousands of hosts the crawl has met.
	ready hostHeap
	turns uint64 // hands out host.turn values

	queued     int // pages waiting, across all hosts
	delay      time.Duration
	perHost    int
	maxPerHost int // URLs accepted per host; 0 = unlimited
	useRobots  bool
}

// host is the crawl state of one host[:port].
type host struct {
	name      string
	robotsURL string
	queue     []job
	accepted  int // URLs ever queued for this host, done ones included

	inflight  int
	delay     time.Duration // minimum gap between request starts
	lastStart time.Time
	holdUntil time.Time // backing off after a failure

	// rules is nil until robots.txt has been fetched. Until then no page
	// on this host may be requested.
	rules          *robots.Rules
	fetchingRobots bool
	robotsAttempts int

	heapIndex int    // position in frontier.ready, or -1 if not in it
	turn      uint64 // among hosts ready at the same moment, lowest goes first
}

func newFrontier(delay time.Duration, perHost, maxPerHost int, useRobots bool) *frontier {
	return &frontier{
		hosts:      make(map[string]*host),
		seen:       make(map[string]struct{}),
		delay:      delay,
		perHost:    perHost,
		maxPerHost: maxPerHost,
		useRobots:  useRobots,
	}
}

type addResult int

const (
	added     addResult = iota // queued
	duplicate                  // seen before, in this crawl
	blocked                    // robots.txt forbids it
	capped                     // its host has had its share of URLs
	invalid                    // not a URL we can fetch
)

// add queues a normalized URL unless it has been seen, is known to be
// forbidden, or its host is full.
func (f *frontier) add(rawURL string, depth int) addResult {
	if _, dup := f.seen[rawURL]; dup {
		return duplicate
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return invalid
	}
	f.seen[rawURL] = struct{}{}
	h := f.hostOf(u)

	if f.maxPerHost > 0 && h.accepted >= f.maxPerHost {
		return capped
	}
	// If robots.txt is not in yet, queue anyway; setRules filters later.
	if h.rules != nil && !h.rules.Allowed(u.RequestURI()) {
		return blocked
	}
	h.accepted++
	h.queue = append(h.queue, job{url: rawURL, host: h.name, depth: depth})
	f.queued++
	f.reschedule(h)
	return added
}

// restore puts back one URL from a saved crawl: in the queue if it was
// still waiting, or only in the seen set if it was finished.
func (f *frontier) restore(rawURL string, depth int, done bool) {
	if !done {
		f.add(rawURL, depth)
		return
	}
	f.seen[rawURL] = struct{}{}
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		f.hostOf(u).accepted++ // it still counts toward the host's share
	}
}

// hostOf returns the state for u's host, creating it on first sight.
func (f *frontier) hostOf(u *url.URL) *host {
	if h := f.hosts[u.Host]; h != nil {
		return h
	}
	h := &host{
		name:      u.Host,
		robotsURL: u.Scheme + "://" + u.Host + "/robots.txt",
		delay:     f.delay,
		heapIndex: -1,
		turn:      f.nextTurn(),
	}
	if !f.useRobots {
		h.rules = robots.AllowAll()
	}
	f.hosts[u.Host] = h
	return h
}

// peek returns the next job that may start at now, without removing it.
//
// If no job may start yet but one will once a host's delay has passed, ok
// is false and wait says how long until the earliest of them. If ok is
// false and wait is zero, nothing can start until a running request
// finishes (or ever, if none is running).
func (f *frontier) peek(now time.Time) (next job, wait time.Duration, ok bool) {
	if len(f.ready) == 0 {
		return job{}, 0, false
	}
	h := f.ready[0]
	if d := h.readyAt().Sub(now); d > 0 {
		return job{}, d, false
	}
	if h.rules == nil {
		return job{url: h.robotsURL, host: h.name, robots: true, attempt: h.robotsAttempts}, 0, true
	}
	return h.queue[0], 0, true
}

// pop records that j, the job peek just returned, has started.
func (f *frontier) pop(j job, now time.Time) {
	h := f.hosts[j.host]
	h.inflight++
	h.lastStart = now
	// Going to the back of the line is what makes hosts take turns when
	// several are ready at once.
	h.turn = f.nextTurn()
	if j.robots {
		h.fetchingRobots = true
	} else {
		h.queue = h.queue[1:]
		f.queued--
	}
	f.reschedule(h)
}

// finish records that j's request has ended, however it ended.
func (f *frontier) finish(j job) {
	h := f.hosts[j.host]
	h.inflight--
	if j.robots {
		h.fetchingRobots = false
	}
	f.reschedule(h)
}

// retry puts a page back at the head of its host's queue and keeps the
// whole host quiet until notBefore. A 503 from one URL is the host asking
// for room, so everything queued for it waits.
func (f *frontier) retry(j job, notBefore time.Time) {
	h := f.hosts[j.host]
	j.attempt++
	h.queue = slices.Insert(h.queue, 0, j)
	f.queued++
	h.hold(notBefore)
	f.reschedule(h)
}

// retryRobots makes the host's robots.txt be fetched again, not before
// notBefore.
func (f *frontier) retryRobots(hostname string, notBefore time.Time) {
	h := f.hosts[hostname]
	h.robotsAttempts++
	h.hold(notBefore)
	f.reschedule(h)
}

// setRules installs a host's robots.txt rules and its request gap, and
// drops queued URLs the rules forbid. It returns how many were dropped.
func (f *frontier) setRules(hostname string, rules *robots.Rules, delay time.Duration) (dropped int) {
	h := f.hosts[hostname]
	h.rules = rules
	h.delay = delay

	before := len(h.queue)
	// DeleteFunc filters in place and returns the shortened slice.
	h.queue = slices.DeleteFunc(h.queue, func(j job) bool {
		u, err := url.Parse(j.url)
		return err != nil || !rules.Allowed(u.RequestURI())
	})
	dropped = before - len(h.queue)
	f.queued -= dropped
	h.accepted -= dropped // forbidden URLs do not use up the host's share
	f.reschedule(h)
	return dropped
}

// reschedule puts h where it belongs in the ready heap after any change
// to it: in, out, or moved. Every method that alters a host ends here.
func (f *frontier) reschedule(h *host) {
	eligible := len(h.queue) > 0 && !h.fetchingRobots && h.inflight < f.perHost
	switch {
	case eligible && h.heapIndex < 0:
		heap.Push(&f.ready, h)
	case eligible:
		heap.Fix(&f.ready, h.heapIndex)
	case h.heapIndex >= 0:
		heap.Remove(&f.ready, h.heapIndex)
	}
}

func (f *frontier) nextTurn() uint64 {
	f.turns++
	return f.turns
}

// readyAt is the earliest time the host may be sent another request.
func (h *host) readyAt() time.Time {
	at := h.lastStart.Add(h.delay)
	if h.holdUntil.After(at) {
		return h.holdUntil
	}
	return at
}

func (h *host) hold(until time.Time) {
	if until.After(h.holdUntil) {
		h.holdUntil = until
	}
}

// hostHeap orders hosts by when they may next be sent a request.
//
// Go's container/heap does not hold the data itself. You supply a type
// with these five methods and it supplies the algorithms: heap.Push,
// heap.Pop, heap.Fix and heap.Remove. Each host records its own position
// (heapIndex) so that it can be moved or removed without a search.
type hostHeap []*host

func (q hostHeap) Len() int { return len(q) }

func (q hostHeap) Less(i, j int) bool {
	a, b := q[i].readyAt(), q[j].readyAt()
	if !a.Equal(b) {
		return a.Before(b)
	}
	return q[i].turn < q[j].turn
}

func (q hostHeap) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].heapIndex = i
	q[j].heapIndex = j
}

// Push and Pop have pointer receivers because they change the slice's
// length, not just its contents.
func (q *hostHeap) Push(x any) {
	h := x.(*host)
	h.heapIndex = len(*q)
	*q = append(*q, h)
}

func (q *hostHeap) Pop() any {
	old := *q
	last := len(old) - 1
	h := old[last]
	old[last] = nil // let the garbage collector have it
	h.heapIndex = -1
	*q = old[:last]
	return h
}
