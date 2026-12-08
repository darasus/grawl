package crawler

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// journalVersion is bumped when the record format changes incompatibly.
const journalVersion = 2

// How stale the on-disk copy may get. A crash of grawl loses nothing,
// because the operating system already has every committed record. A crash
// of the machine can lose up to this much, which then gets crawled again.
const syncEvery = time.Second

// A journal makes a crawl resumable. It is an append-only file with one
// JSON record per line, saying what happened to the frontier:
//
//	{"op":"start","seeds":["https://example.com/"],"v":2}
//	{"op":"add","url":"https://example.com/a","depth":1}
//	{"op":"scope","host":"www.example.com"}
//	{"op":"done","url":"https://example.com/"}
//
// Nothing is ever rewritten. To resume, the file is read from the top and
// the frontier is rebuilt: every URL that was added and is not done goes
// back in the queue.
//
// The order of records is what makes this safe. A page's links are written
// before the page is marked done. If the file is cut short at any point,
// the worst case is a page whose "done" is missing: it is fetched again and
// its links, already in the journal, are recognised as duplicates. No
// ordering of events can leave a link forgotten.
//
// All methods are no-ops on a nil *journal, so a crawl without a state
// directory needs no special cases: it just carries a nil journal around.
type journal struct {
	file   *os.File
	buf    *bufio.Writer
	enc    *json.Encoder
	synced time.Time
	err    error // the first write error; once set, the journal is dead
}

type record struct {
	Op      string   `json:"op"`
	URL     string   `json:"url,omitempty"`
	Depth   int      `json:"depth,omitempty"`
	Host    string   `json:"host,omitempty"` // for "scope": a host or a domain
	Seeds   []string `json:"seeds,omitempty"`
	Version int      `json:"v,omitempty"`
}

// savedCrawl is what a journal says about an earlier run.
type savedCrawl struct {
	seeds []string   // the start URLs, sorted; nil for a new journal
	urls  []savedURL // in the order they were first queued
	scope []string   // what was added to the scope along the way
	done  int

	// tornBytes is the size of an incomplete last record that was cut
	// off, the mark of a run that was killed mid-write.
	tornBytes int64
}

type savedURL struct {
	url   string
	depth int
	done  bool
}

// openJournal opens the journal in dir, creating both if needed, and
// returns what it already holds. A journal belongs to one set of start
// URLs; opening it with another is an error, so that a mistyped directory
// cannot silently merge two crawls.
func openJournal(dir string, seeds []string) (*journal, savedCrawl, error) {
	seeds = slices.Sorted(slices.Values(seeds)) // a sorted copy
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, savedCrawl{}, err
	}
	path := filepath.Join(dir, "journal.jsonl")
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, savedCrawl{}, err
	}
	// From here on, any failure must close the file. A function literal
	// keeps that in one place.
	fail := func(err error) (*journal, savedCrawl, error) {
		file.Close()
		return nil, savedCrawl{}, err
	}

	if err := lockFile(file); err != nil {
		return fail(fmt.Errorf("%s is in use by another grawl: %w", dir, err))
	}

	saved, end, err := replay(file)
	if err != nil {
		return fail(fmt.Errorf("%s: %w", path, err))
	}
	if saved.seeds != nil && !slices.Equal(saved.seeds, seeds) {
		return fail(fmt.Errorf("%s holds a crawl started from %s, not %s; use another directory",
			dir, describe(saved.seeds), describe(seeds)))
	}

	// Drop a torn last record, then continue writing where the good
	// records end.
	if saved.tornBytes > 0 {
		if err := file.Truncate(end); err != nil {
			return fail(err)
		}
	}
	if _, err := file.Seek(end, io.SeekStart); err != nil {
		return fail(err)
	}

	j := &journal{file: file, buf: bufio.NewWriter(file), synced: time.Now()}
	j.enc = json.NewEncoder(j.buf)
	j.enc.SetEscapeHTML(false)
	if saved.seeds == nil {
		j.write(record{Op: "start", Seeds: seeds, Version: journalVersion})
	}
	return j, saved, j.err
}

// describe names a list of start URLs briefly, for an error message.
func describe(seeds []string) string {
	if len(seeds) == 1 {
		return seeds[0]
	}
	return fmt.Sprintf("%s and %d more", seeds[0], len(seeds)-1)
}

// replay reads a journal from the top. It returns the saved crawl and the
// offset just past the last complete record.
func replay(r io.Reader) (saved savedCrawl, end int64, err error) {
	index := make(map[string]int) // URL → position in saved.urls
	reader := bufio.NewReader(r)

	for line := 1; ; line++ {
		// ReadBytes, unlike bufio.Scanner, has no limit on line length.
		raw, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return saved, end, readErr
		}
		complete := bytes.HasSuffix(raw, []byte("\n"))

		var rec record
		if len(raw) > 0 {
			if jsonErr := json.Unmarshal(raw, &rec); jsonErr != nil || !complete {
				// A bad record is forgivable only as the very last thing
				// in the file, where a kill mid-write would leave it.
				if _, peekErr := reader.Peek(1); peekErr != io.EOF {
					return saved, end, fmt.Errorf("line %d is damaged", line)
				}
				saved.tornBytes = int64(len(raw))
				return saved, end, nil
			}
			end += int64(len(raw))
		}

		switch rec.Op {
		case "start":
			if rec.Version != journalVersion {
				return saved, end, fmt.Errorf("journal format %d is not supported by this version of grawl", rec.Version)
			}
			saved.seeds = rec.Seeds
		case "add":
			if _, dup := index[rec.URL]; !dup {
				index[rec.URL] = len(saved.urls)
				saved.urls = append(saved.urls, savedURL{url: rec.URL, depth: rec.Depth})
			}
		case "done":
			if i, ok := index[rec.URL]; ok && !saved.urls[i].done {
				saved.urls[i].done = true
				saved.done++
			}
		case "scope":
			saved.scope = append(saved.scope, rec.Host)
		}

		if readErr == io.EOF {
			if len(saved.urls) > 0 && saved.seeds == nil {
				return saved, end, errors.New("journal has no start record")
			}
			return saved, end, nil
		}
	}
}

func (j *journal) add(rawURL string, depth int) {
	j.write(record{Op: "add", URL: rawURL, Depth: depth})
}

func (j *journal) done(rawURL string) {
	j.write(record{Op: "done", URL: rawURL})
}

func (j *journal) scope(host string) {
	j.write(record{Op: "scope", Host: host})
}

func (j *journal) write(rec record) {
	if j == nil || j.err != nil {
		return
	}
	j.err = j.enc.Encode(rec) // Encode ends each record with a newline
}

// commit hands everything written so far to the operating system, and now
// and then asks it to put the file on the disk. It returns the first error
// the journal has run into, if any.
func (j *journal) commit() error {
	if j == nil {
		return nil
	}
	if j.err == nil {
		j.err = j.buf.Flush()
	}
	if j.err == nil && time.Since(j.synced) >= syncEvery {
		j.err = j.file.Sync()
		j.synced = time.Now()
	}
	return j.err
}

// close commits, forces the file to disk and releases it. Calling close
// again does nothing.
func (j *journal) close() error {
	if j == nil || j.file == nil {
		return nil
	}
	j.commit()
	if j.err == nil {
		j.err = j.file.Sync()
	}
	// Closing the file also releases the lock.
	if err := j.file.Close(); j.err == nil {
		j.err = err
	}
	j.file = nil
	return j.err
}
