package crawler

import (
	"testing"
	"time"

	"github.com/darasus/grawl/robots"
)

// The frontier never reads the clock, so these tests invent one. t0 is an
// arbitrary instant; "later" is t0.Add(...). Nothing here sleeps.
var t0 = time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

// start peeks and pops in one step, failing the test if nothing is ready.
func start(t *testing.T, f *frontier, now time.Time) job {
	t.Helper()
	j, wait, ok := f.peek(now)
	if !ok {
		t.Fatalf("nothing ready (wait %v), want a job", wait)
	}
	f.pop(j, now)
	return j
}

// idle asserts that nothing may start at now, and returns the wait.
func idle(t *testing.T, f *frontier, now time.Time) time.Duration {
	t.Helper()
	j, wait, ok := f.peek(now)
	if ok {
		t.Fatalf("%s is ready, want nothing", j.url)
	}
	return wait
}

func TestFrontierDeduplicates(t *testing.T) {
	f := newFrontier(0, 1, 0, false)
	if got := f.add("https://a.test/x", 0); got != added {
		t.Errorf("first add = %v, want added", got)
	}
	if got := f.add("https://a.test/x", 3); got != duplicate {
		t.Errorf("second add = %v, want duplicate", got)
	}
	if f.queued != 1 {
		t.Errorf("queued = %d, want 1", f.queued)
	}
}

func TestFrontierFetchesRobotsFirst(t *testing.T) {
	f := newFrontier(0, 2, 0, true)
	f.add("https://a.test/x", 0)
	f.add("https://a.test/y", 0)

	first := start(t, f, t0)
	if !first.robots || first.url != "https://a.test/robots.txt" {
		t.Fatalf("first job is %+v, want robots.txt", first)
	}
	// Until the rules are in, the host's pages stay put, even though it
	// could take a second concurrent request.
	if wait := idle(t, f, t0); wait != 0 {
		t.Errorf("wait = %v, want 0: only the robots.txt result can unblock this", wait)
	}

	f.finish(first)
	f.setRules("a.test", robots.AllowAll(), 0)
	if got := start(t, f, t0); got.url != "https://a.test/x" {
		t.Errorf("after robots.txt got %s, want /x", got.url)
	}
}

func TestFrontierAppliesRules(t *testing.T) {
	f := newFrontier(0, 1, 0, true)
	f.add("https://a.test/public", 0)
	f.add("https://a.test/private/1", 0)
	f.add("https://a.test/private/2?x=1", 0)

	robotsJob := start(t, f, t0)
	f.finish(robotsJob)
	rules := robots.Parse([]byte("User-agent: *\nDisallow: /private"), "grawl")

	if dropped := f.setRules("a.test", rules, 0); dropped != 2 {
		t.Errorf("setRules dropped %d queued URLs, want 2", dropped)
	}
	if f.queued != 1 {
		t.Errorf("queued = %d, want 1", f.queued)
	}
	// Once the rules are known, add checks them straight away.
	if got := f.add("https://a.test/private/3", 0); got != blocked {
		t.Errorf("add of a forbidden URL = %v, want blocked", got)
	}
	// And a blocked URL counts as seen, so it is not reported twice.
	if got := f.add("https://a.test/private/3", 0); got != duplicate {
		t.Errorf("second add of a forbidden URL = %v, want duplicate", got)
	}
}

func TestFrontierSpacesRequestsToOneHost(t *testing.T) {
	f := newFrontier(time.Second, 4, 0, false)
	f.add("https://a.test/1", 0)
	f.add("https://a.test/2", 0)

	start(t, f, t0)
	if wait := idle(t, f, t0.Add(400*time.Millisecond)); wait != 600*time.Millisecond {
		t.Errorf("wait = %v, want the 600ms left of the delay", wait)
	}
	if got := start(t, f, t0.Add(time.Second)); got.url != "https://a.test/2" {
		t.Errorf("got %s, want /2", got.url)
	}
}

func TestFrontierHostsDoNotWaitForEachOther(t *testing.T) {
	f := newFrontier(time.Hour, 1, 0, false)
	f.add("https://a.test/1", 0)
	f.add("https://a.test/2", 0)
	f.add("https://b.test/1", 0)

	// a.test is now inside an hour-long delay; b.test is not.
	start(t, f, t0)
	if got := start(t, f, t0); got.host != "b.test" {
		t.Errorf("got a job for %s, want b.test", got.host)
	}
}

func TestFrontierTakesTurns(t *testing.T) {
	f := newFrontier(0, 8, 0, false)
	for _, u := range []string{
		"https://a.test/1", "https://a.test/2", "https://a.test/3",
		"https://b.test/1", "https://b.test/2",
		"https://c.test/1",
	} {
		f.add(u, 0)
	}
	var order []string
	for f.queued > 0 {
		order = append(order, start(t, f, t0).host)
	}
	want := []string{"a.test", "b.test", "c.test", "a.test", "b.test", "a.test"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("hosts were served in order %v, want %v", order, want)
		}
	}
}

func TestFrontierLimitsRequestsPerHost(t *testing.T) {
	f := newFrontier(0, 2, 0, false)
	f.add("https://a.test/1", 0)
	f.add("https://a.test/2", 0)
	f.add("https://a.test/3", 0)

	first := start(t, f, t0)
	start(t, f, t0)
	if wait := idle(t, f, t0); wait != 0 {
		t.Errorf("wait = %v, want 0: a third request must wait for one to finish, not for time to pass", wait)
	}
	f.finish(first)
	if got := start(t, f, t0); got.url != "https://a.test/3" {
		t.Errorf("got %s, want /3", got.url)
	}
}

func TestFrontierRetryHoldsTheHost(t *testing.T) {
	f := newFrontier(0, 1, 0, false)
	f.add("https://a.test/1", 0)
	f.add("https://a.test/2", 0)

	failed := start(t, f, t0)
	f.finish(failed)
	f.retry(failed, t0.Add(5*time.Second))

	if wait := idle(t, f, t0.Add(time.Second)); wait != 4*time.Second {
		t.Errorf("wait = %v, want the 4s left of the back-off", wait)
	}
	again := start(t, f, t0.Add(5*time.Second))
	if again.url != "https://a.test/1" || again.attempt != 1 {
		t.Errorf("got %+v, want /1 again as attempt 1, ahead of /2", again)
	}
}

func TestFrontierRetriesRobots(t *testing.T) {
	f := newFrontier(0, 1, 0, true)
	f.add("https://a.test/1", 0)

	first := start(t, f, t0)
	f.finish(first)
	f.retryRobots("a.test", t0.Add(2*time.Second))

	idle(t, f, t0.Add(time.Second))
	second := start(t, f, t0.Add(2*time.Second))
	if !second.robots || second.attempt != 1 {
		t.Errorf("got %+v, want robots.txt again as attempt 1", second)
	}
}
