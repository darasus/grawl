package warc

import (
	"bytes"
	"compress/gzip"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"
)

var when = time.Date(2026, 12, 7, 19, 30, 0, 0, time.FixedZone("CET", 3600))

func sample() []Record {
	response := Record{
		Type:        TypeResponse,
		ID:          NewID(),
		Date:        when,
		TargetURI:   "https://example.com/a?b=c",
		ContentType: "application/http; msgtype=response",
		Block:       []byte("HTTP/1.1 200 OK\r\nContent-Type: text/html\r\n\r\n<h1>Hi</h1>\r\n\r\n\x00\xff binary too"),
	}
	request := Record{
		Type:         TypeRequest,
		ID:           NewID(),
		Date:         when,
		TargetURI:    response.TargetURI,
		ContentType:  "application/http; msgtype=request",
		ConcurrentTo: response.ID,
		Block:        []byte("GET /a?b=c HTTP/1.1\r\nHost: example.com\r\n\r\n"),
	}
	cut := Record{Type: TypeResponse, ID: NewID(), Date: when, TargetURI: "https://example.com/big", Truncated: "length", Block: []byte("part")}
	empty := Record{Type: "metadata", ID: NewID(), Date: when}
	return []Record{Info("warc_test/1.0"), response, request, cut, empty}
}

func TestRoundTrip(t *testing.T) {
	for _, compress := range []bool{false, true} {
		var file bytes.Buffer
		w := NewWriter(&file, compress)
		want := sample()
		for i := range want {
			if want[i].ID == "" {
				want[i].ID = NewID() // so the comparison below knows it
			}
			if err := w.Write(want[i]); err != nil {
				t.Fatal(err)
			}
		}
		if isGzip := bytes.HasPrefix(file.Bytes(), []byte{0x1f, 0x8b}); isGzip != compress {
			t.Errorf("compress=%v but file starts with gzip magic: %v", compress, isGzip)
		}

		got, err := ReadAll(&file)
		if err != nil {
			t.Fatalf("compress=%v: ReadAll: %v", compress, err)
		}
		if len(got) != len(want) {
			t.Fatalf("compress=%v: read %d records, want %d", compress, len(got), len(want))
		}
		for i := range want {
			g, w := got[i], want[i]
			if g.Type != w.Type || g.ID != w.ID || g.TargetURI != w.TargetURI || g.ContentType != w.ContentType ||
				g.ConcurrentTo != w.ConcurrentTo || g.Truncated != w.Truncated || !bytes.Equal(g.Block, w.Block) {
				t.Errorf("compress=%v: record %d came back as %+v\nwant %+v", compress, i, g, w)
			}
			// Dates are stored in UTC to the second.
			if !g.Date.Equal(w.Date.Truncate(time.Second)) {
				t.Errorf("record %d date = %v, want %v", i, g.Date, w.Date)
			}
		}
	}
}

func TestMarshalLayout(t *testing.T) {
	rec := Record{
		Type:        TypeResponse,
		ID:          "<urn:uuid:11111111-2222-4333-8444-555555555555>",
		Date:        when,
		TargetURI:   "https://example.com/",
		ContentType: "application/http; msgtype=response",
		Block:       []byte("hello"),
	}
	want := "WARC/1.1\r\n" +
		"WARC-Type: response\r\n" +
		"WARC-Record-ID: <urn:uuid:11111111-2222-4333-8444-555555555555>\r\n" +
		"WARC-Date: 2026-12-07T18:30:00Z\r\n" + // converted to UTC
		"WARC-Target-URI: https://example.com/\r\n" +
		"WARC-Block-Digest: sha1:VL2MMHO4YXUKFWV63YHTWSBM3GXKSQ2N\r\n" +
		"Content-Type: application/http; msgtype=response\r\n" +
		"Content-Length: 5\r\n" +
		"\r\n" +
		"hello\r\n\r\n"
	if got := string(Marshal(rec, false)); got != want {
		t.Errorf("Marshal produced:\n%q\nwant:\n%q", got, want)
	}
}

func TestEachRecordIsItsOwnGzipStream(t *testing.T) {
	first := Marshal(Record{Type: TypeResponse, Date: when, Block: []byte("one")}, true)
	second := Marshal(Record{Type: TypeResponse, Date: when, Block: []byte("two")}, true)
	file := append(first, second...)

	// Start reading at the second record's offset, as an index would.
	zr, err := gzip.NewReader(bytes.NewReader(file[len(first):]))
	if err != nil {
		t.Fatal(err)
	}
	text, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text), "\r\n\r\ntwo\r\n\r\n") || strings.Contains(string(text), "one") {
		t.Errorf("decompressing from the second record's offset gave:\n%s", text)
	}
}

func TestNewID(t *testing.T) {
	format := regexp.MustCompile(`^<urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}>$`)
	seen := make(map[string]bool)
	for range 1000 {
		id := NewID()
		if !format.MatchString(id) {
			t.Fatalf("NewID() = %q, not a version 4 UUID URN", id)
		}
		if seen[id] {
			t.Fatalf("NewID() repeated %s", id)
		}
		seen[id] = true
	}
}

func TestReaderRejectsDamage(t *testing.T) {
	good := string(Marshal(Record{Type: TypeResponse, Date: when, Block: []byte("payload")}, false))
	tests := map[string]string{
		"a changed block":       strings.Replace(good, "payload", "pAyload", 1),
		"a file cut mid-record": good[:len(good)-8],
		"a missing blank line":  strings.TrimSuffix(good, "\r\n"),
		"not a WARC file":       "<html>hello</html>\n",
		"no content length":     strings.Replace(good, "Content-Length: 7\r\n", "", 1),
	}
	for name, file := range tests {
		if _, err := ReadAll(strings.NewReader(file)); err == nil {
			t.Errorf("%s: ReadAll succeeded, want an error", name)
		}
	}
}

func TestEmptyFile(t *testing.T) {
	records, err := ReadAll(strings.NewReader(""))
	if err != nil || len(records) != 0 {
		t.Errorf("empty file: %d records, err %v; want none and no error", len(records), err)
	}
}
