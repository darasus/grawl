package crawler

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

var testSeeds = []string{"https://a.test/"}

// mustOpen opens the journal in dir, failing the test on error. The
// journal is closed when the test ends unless the test closes it first.
func mustOpen(t *testing.T, dir string) (*journal, savedCrawl) {
	t.Helper()
	j, saved, err := openJournal(dir, testSeeds)
	if err != nil {
		t.Fatalf("openJournal: %v", err)
	}
	t.Cleanup(func() { j.close() })
	return j, saved
}

func journalPath(dir string) string { return filepath.Join(dir, "journal.jsonl") }

func TestJournalRoundTrip(t *testing.T) {
	dir := t.TempDir() // removed automatically when the test ends

	j, saved := mustOpen(t, dir)
	if len(saved.urls) != 0 {
		t.Fatalf("a new journal holds %d URLs, want none", len(saved.urls))
	}
	j.add("https://a.test/", 0)
	j.add("https://a.test/x", 1)
	j.add("https://a.test/y", 1)
	j.scope("www.a.test")
	j.done("https://a.test/")
	j.add("https://a.test/z", 2)
	j.done("https://a.test/y")
	if err := j.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	_, saved = mustOpen(t, dir)
	want := []savedURL{
		{"https://a.test/", 0, true},
		{"https://a.test/x", 1, false},
		{"https://a.test/y", 1, true},
		{"https://a.test/z", 2, false},
	}
	if !slices.Equal(saved.urls, want) {
		t.Errorf("urls = %+v\nwant   %+v", saved.urls, want)
	}
	if saved.done != 2 {
		t.Errorf("done = %d, want 2", saved.done)
	}
	if !slices.Equal(saved.scope, []string{"www.a.test"}) {
		t.Errorf("scope = %v, want [www.a.test]", saved.scope)
	}
}

func TestJournalAppendsAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	for _, u := range []string{"https://a.test/1", "https://a.test/2", "https://a.test/3"} {
		j, _ := mustOpen(t, dir)
		j.add(u, 1)
		if err := j.close(); err != nil {
			t.Fatal(err)
		}
	}
	_, saved := mustOpen(t, dir)
	if len(saved.urls) != 3 {
		t.Errorf("after three runs the journal holds %d URLs, want 3", len(saved.urls))
	}
	// One start record, however many times the journal was opened.
	data, _ := os.ReadFile(journalPath(dir))
	if n := strings.Count(string(data), `"op":"start"`); n != 1 {
		t.Errorf("%d start records, want 1", n)
	}
}

func TestJournalDropsTornTail(t *testing.T) {
	// Each tail is what a kill at the wrong moment could leave behind.
	tails := map[string]string{
		"half a record":            `{"op":"add","url":"https://a.te`,
		"a record with no newline": `{"op":"add","url":"https://a.test/torn","depth":1}`,
		"garbage with a newline":   "\x00\x00\x00\x00\n",
	}
	for name, tail := range tails {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			j, _ := mustOpen(t, dir)
			j.add("https://a.test/kept", 1)
			j.close()

			file, err := os.OpenFile(journalPath(dir), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			file.WriteString(tail)
			file.Close()

			j, saved := mustOpen(t, dir)
			if len(saved.urls) != 1 || saved.urls[0].url != "https://a.test/kept" {
				t.Errorf("urls = %+v, want only /kept", saved.urls)
			}
			if saved.tornBytes != int64(len(tail)) {
				t.Errorf("tornBytes = %d, want %d", saved.tornBytes, len(tail))
			}

			// Writing must continue cleanly where the good records end.
			j.add("https://a.test/after", 1)
			j.close()
			_, saved = mustOpen(t, dir)
			if len(saved.urls) != 2 || saved.tornBytes != 0 {
				t.Errorf("after repair: urls = %+v, torn = %d; want 2 URLs and a clean file", saved.urls, saved.tornBytes)
			}
		})
	}
}

func TestJournalRejectsDamageInTheMiddle(t *testing.T) {
	dir := t.TempDir()
	content := `{"op":"start","seeds":["https://a.test/"],"v":2}` + "\n" +
		"this is not json\n" +
		`{"op":"add","url":"https://a.test/x","depth":1}` + "\n"
	if err := os.WriteFile(journalPath(dir), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Truncating here would silently throw away the records after the
	// damage, so the only safe answer is to refuse.
	if _, _, err := openJournal(dir, testSeeds); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want one naming line 2", err)
	}
}

func TestJournalRejectsAnotherSeed(t *testing.T) {
	dir := t.TempDir()
	j, _ := mustOpen(t, dir)
	j.close()
	for _, other := range [][]string{
		{"https://b.test/"},
		{"https://a.test/", "https://b.test/"},
	} {
		if _, _, err := openJournal(dir, other); err == nil {
			t.Errorf("opening a.test's journal for %v succeeded, want an error", other)
		}
	}
}

func TestJournalSeedOrderDoesNotMatter(t *testing.T) {
	dir := t.TempDir()
	j, _, err := openJournal(dir, []string{"https://b.test/", "https://a.test/"})
	if err != nil {
		t.Fatal(err)
	}
	j.close()
	j, saved, err := openJournal(dir, []string{"https://a.test/", "https://b.test/"})
	if err != nil {
		t.Fatalf("same start URLs in another order: %v", err)
	}
	j.close()
	if len(saved.seeds) != 2 {
		t.Errorf("saved seeds = %v, want both", saved.seeds)
	}
}

func TestJournalRejectsUnknownVersion(t *testing.T) {
	dir := t.TempDir()
	content := `{"op":"start","seeds":["https://a.test/"],"v":99}` + "\n"
	os.WriteFile(journalPath(dir), []byte(content), 0o644)
	if _, _, err := openJournal(dir, testSeeds); err == nil {
		t.Error("opened a journal from the future, want an error")
	}
}

func TestJournalIsLocked(t *testing.T) {
	dir := t.TempDir()
	first, _ := mustOpen(t, dir)
	if _, _, err := openJournal(dir, testSeeds); err == nil {
		t.Fatal("a second open succeeded while the first holds the journal")
	}
	first.close()
	second, _, err := openJournal(dir, testSeeds)
	if err != nil {
		t.Fatalf("open after the first closed: %v", err)
	}
	second.close()
}

func TestNilJournalDoesNothing(t *testing.T) {
	var j *journal // a crawl with no state directory carries this
	j.add("https://a.test/", 0)
	j.done("https://a.test/")
	j.scope("a.test")
	if err := j.commit(); err != nil {
		t.Errorf("commit on nil journal: %v", err)
	}
	if err := j.close(); err != nil {
		t.Errorf("close on nil journal: %v", err)
	}
}

// The tests below run real crawls in several sittings against one state
// directory, the way a user would after Ctrl-C.

func TestResumeFinishesTheCrawl(t *testing.T) {
	srv := newSite(t, "")
	dir := t.TempDir()

	// First sitting: stop after three pages.
	_, first, stats := crawlSite(t, srv.URL, Config{MaxDepth: -1, MaxPages: 3, StateDir: dir})
	if len(first) != 3 || stats.Skipped == 0 {
		t.Fatalf("first run fetched %v and left %d queued, want 3 pages and some left", first, stats.Skipped)
	}

	// Second sitting: no limit. It must fetch exactly the rest.
	_, second, stats := crawlSite(t, srv.URL, Config{MaxDepth: -1, StateDir: dir})
	for _, path := range second {
		if slices.Contains(first, path) {
			t.Errorf("%s was fetched in both runs", path)
		}
	}
	all := append(first, second...)
	slices.Sort(all)
	if !slices.Equal(all, wholeSite) {
		t.Errorf("the two runs fetched %v, want %v", all, wholeSite)
	}
	if stats.Skipped != 0 {
		t.Errorf("second run left %d queued, want 0", stats.Skipped)
	}

	// Third sitting: nothing left, so the server is not even contacted.
	var hits atomic.Int32
	srv.Config.Handler = countHits(&hits, srv.Config.Handler)
	_, third, _ := crawlSite(t, srv.URL, Config{MaxDepth: -1, StateDir: dir})
	if len(third) != 0 || hits.Load() != 0 {
		t.Errorf("a finished crawl fetched %v with %d requests, want nothing", third, hits.Load())
	}
}

func countHits(n *atomic.Int32, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		next.ServeHTTP(w, r)
	})
}

func TestResumeAfterCancel(t *testing.T) {
	srv := newSite(t, "")
	dir := t.TempDir()

	// Pull the plug as soon as the first page arrives. Requests in flight
	// at that moment are aborted and must come back in the next run.
	ctx, cancel := context.WithCancel(t.Context())
	var first []string
	_, err := New(Config{MaxDepth: -1, PerHost: 4, StateDir: dir}).Run(ctx, []string{srv.URL}, func(p Page) {
		first = append(first, strings.TrimPrefix(p.URL, srv.URL))
		cancel()
	})
	if err == nil {
		t.Fatal("cancelled run returned no error")
	}

	_, second, _ := crawlSite(t, srv.URL, Config{MaxDepth: -1, StateDir: dir})
	all := append(first, second...)
	slices.Sort(all)
	if !slices.Equal(all, wholeSite) {
		t.Errorf("the two runs fetched %v, want each page of %v exactly once", all, wholeSite)
	}
}

func TestResumeCountsEarlierPagesTowardMaxPages(t *testing.T) {
	srv := newSite(t, "")
	dir := t.TempDir()
	crawlSite(t, srv.URL, Config{MaxDepth: -1, MaxPages: 3, StateDir: dir})
	_, second, _ := crawlSite(t, srv.URL, Config{MaxDepth: -1, MaxPages: 5, StateDir: dir})
	if len(second) != 2 {
		t.Errorf("second run fetched %d pages, want 2: the limit of 5 includes the 3 already done", len(second))
	}
}

func TestResumeRemembersScope(t *testing.T) {
	target := newSite(t, "")
	front := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/", http.StatusMovedPermanently)
	})
	dir := t.TempDir()

	// Two hosts both have a "/", so collect whole URLs here.
	run := func(cfg Config) []string {
		var urls []string
		if _, err := New(cfg).Run(t.Context(), []string{front.URL}, func(p Page) { urls = append(urls, p.URL) }); err != nil {
			t.Fatalf("Run: %v", err)
		}
		slices.Sort(urls)
		return urls
	}

	// The seed redirects to another host. Stop right after following it,
	// so the scope change is all the first run leaves behind.
	first := run(Config{MaxDepth: 1, MaxPages: 2, StateDir: dir})
	if len(first) != 2 {
		t.Fatalf("first run fetched %v, want the seed and its redirect target", first)
	}

	// If the second run forgot that the site moved, it would refuse the
	// target host's links and fetch nothing.
	second := run(Config{MaxDepth: 1, StateDir: dir})
	want := []string{target.URL + "/a", target.URL + "/b"}
	if !slices.Equal(second, want) {
		t.Errorf("second run fetched %v, want %v", second, want)
	}
}

func TestResumeRejectsAnotherSeed(t *testing.T) {
	srv := newSite(t, "")
	dir := t.TempDir()
	crawlSite(t, srv.URL, Config{StateDir: dir})
	_, err := New(Config{StateDir: dir}).Run(t.Context(), []string{srv.URL + "/a"}, func(Page) {})
	if err == nil {
		t.Error("resuming with a different seed succeeded, want an error")
	}
}

func TestJournalErrorsStick(t *testing.T) {
	j, _ := mustOpen(t, t.TempDir())
	j.file.Close() // every write from now on fails

	j.add("https://a.test/x", 1)
	first := j.commit()
	if first == nil {
		t.Fatal("commit to a closed file succeeded")
	}
	j.add("https://a.test/y", 1)
	if again := j.commit(); again != first {
		t.Errorf("second commit returned %v, want the first error again: %v", again, first)
	}
}

func TestRunStopsWhenTheJournalFails(t *testing.T) {
	srv := newSite(t, "")

	// Keep hold of the journal the crawl opens, so the test can break it.
	c := New(Config{MaxDepth: -1, StateDir: t.TempDir()})
	var jr *journal
	c.openJournal = func(dir string, seeds []string) (*journal, savedCrawl, error) {
		j, saved, err := openJournal(dir, seeds)
		jr = j
		return j, saved, err
	}

	pages := 0
	_, err := c.Run(t.Context(), []string{srv.URL}, func(Page) {
		// onPage runs on the coordinator goroutine, the only one that
		// touches the journal, so reaching into it here is not a race.
		if pages++; pages == 1 {
			jr.file.Close()
		}
	})
	if err == nil || !strings.Contains(err.Error(), "saving crawl state") {
		t.Errorf("Run returned %v, want a 'saving crawl state' error", err)
	}
	// Requests already in flight may still land; nothing new is started.
	if pages > 3 {
		t.Errorf("the crawl went on for %d pages after the journal broke", pages)
	}
}
