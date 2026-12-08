// Package warc writes and reads WARC files, the standard container for
// archived web content (ISO 28500; this package writes version 1.1).
//
// A WARC file is a sequence of records. Each record is a few header lines,
// a blank line, a block of bytes, and two blank lines:
//
//	WARC/1.1
//	WARC-Type: response
//	WARC-Record-ID: <urn:uuid:6f1c…>
//	WARC-Date: 2026-12-07T18:00:00Z
//	WARC-Target-URI: https://example.com/
//	Content-Type: application/http; msgtype=response
//	Content-Length: 1270
//
//	HTTP/1.1 200 OK
//	…the response, byte for byte…
//
// Files are usually compressed one record at a time. Gzip allows several
// compressed streams to follow one another in a file, so a .warc.gz is
// still one valid gzip file, yet a reader that knows where a record starts
// can decompress that record alone.
package warc

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// Record types this package gives names to. Any other type is passed
// through untouched.
const (
	TypeInfo     = "warcinfo"
	TypeResponse = "response"
	TypeRequest  = "request"
)

// Record is one entry in a WARC file.
type Record struct {
	Type        string    // TypeResponse, TypeRequest, TypeInfo, …
	ID          string    // "<urn:uuid:…>"; Marshal makes one if it is empty
	Date        time.Time // when the capture happened
	TargetURI   string    // the URL this record is about; empty for warcinfo
	ContentType string    // of Block, e.g. "application/http; msgtype=response"

	// ConcurrentTo is the ID of a record made in the same exchange. A
	// request record points at its response this way.
	ConcurrentTo string

	// Truncated says why Block is shorter than what the server sent:
	// "length", "time" or "disconnect". Empty means it is complete.
	Truncated string

	Block []byte
}

// NewID returns a fresh record ID.
func NewID() string {
	var b [16]byte
	rand.Read(b[:]) // never fails; the runtime aborts if the OS has no randomness
	// A random UUID has its version (4) and variant recorded in a few
	// fixed bits; the other 122 are random.
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("<urn:uuid:%x-%x-%x-%x-%x>", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Info returns the warcinfo record that conventionally opens a file and
// says what wrote it.
func Info(software string) Record {
	fields := "software: " + software + "\r\n" +
		"format: WARC File Format 1.1\r\n" +
		"conformsTo: https://iipc.github.io/warc-specifications/specifications/warc-format/warc-1.1/\r\n"
	return Record{
		Type:        TypeInfo,
		Date:        time.Now(),
		ContentType: "application/warc-fields",
		Block:       []byte(fields),
	}
}

// Marshal returns r in WARC format, ready to be appended to a file. With
// compress set, the record is a complete gzip stream of its own.
func Marshal(r Record, compress bool) []byte {
	if r.ID == "" {
		r.ID = NewID()
	}
	var plain bytes.Buffer
	header := func(name, value string) {
		if value != "" {
			fmt.Fprintf(&plain, "%s: %s\r\n", name, value)
		}
	}
	plain.WriteString("WARC/1.1\r\n")
	header("WARC-Type", r.Type)
	header("WARC-Record-ID", r.ID)
	header("WARC-Date", r.Date.UTC().Format(time.RFC3339))
	header("WARC-Target-URI", r.TargetURI)
	header("WARC-Concurrent-To", r.ConcurrentTo)
	header("WARC-Truncated", r.Truncated)
	header("WARC-Block-Digest", digest(r.Block))
	header("Content-Type", r.ContentType)
	header("Content-Length", strconv.Itoa(len(r.Block)))
	plain.WriteString("\r\n")
	plain.Write(r.Block)
	plain.WriteString("\r\n\r\n")

	if !compress {
		return plain.Bytes()
	}
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	zw.Write(plain.Bytes()) // writes to a bytes.Buffer cannot fail
	zw.Close()
	return packed.Bytes()
}

// digest is the checksum format WARC tools have settled on: SHA-1 in
// base32. It guards against corruption, not against tampering.
func digest(block []byte) string {
	sum := sha1.Sum(block)
	return "sha1:" + base32.StdEncoding.EncodeToString(sum[:])
}

// Writer appends records to a WARC file.
//
// Marshal and Append are separate steps so that a program with many
// workers can do the expensive part, compression, in each of them, and
// leave one goroutine to do the cheap part, the write. Marshal may be
// called from any goroutine; Append and Write need one caller at a time.
type Writer struct {
	w        io.Writer
	compress bool
}

// NewWriter returns a Writer that appends to w. With compress set, each
// record is gzipped separately, the convention for files named .warc.gz.
func NewWriter(w io.Writer, compress bool) *Writer {
	return &Writer{w: w, compress: compress}
}

// Marshal encodes r the way this writer's file needs it.
func (w *Writer) Marshal(r Record) []byte { return Marshal(r, w.compress) }

// Append writes records already encoded by Marshal.
func (w *Writer) Append(encoded []byte) error {
	_, err := w.w.Write(encoded)
	return err
}

// Write encodes and appends one record.
func (w *Writer) Write(r Record) error { return w.Append(w.Marshal(r)) }

// Reader reads records from a WARC file, compressed or not.
type Reader struct {
	r *bufio.Reader
}

// NewReader returns a Reader for a WARC file. It detects gzip by the two
// bytes every gzip stream starts with.
func NewReader(r io.Reader) (*Reader, error) {
	br := bufio.NewReader(r)
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		// A gzip.Reader moves on to the next stream when one ends, so a
		// file of separately compressed records reads as one long text.
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		br = bufio.NewReader(zr)
	}
	return &Reader{r: br}, nil
}

// Next returns the next record. At the end of the file it returns io.EOF.
func (r *Reader) Next() (Record, error) {
	var rec Record

	version, err := r.r.ReadString('\n')
	if err == io.EOF && strings.TrimSpace(version) == "" {
		return rec, io.EOF
	}
	if err != nil {
		return rec, err
	}
	if !strings.HasPrefix(version, "WARC/1.") {
		return rec, fmt.Errorf("warc: expected a record to start with WARC/1.x, got %q", strings.TrimSpace(version))
	}

	// WARC headers have the shape of HTTP and mail headers, which
	// net/textproto already knows how to read. It normalises the names,
	// so "WARC-Type" is looked up as "Warc-Type".
	headers, err := textproto.NewReader(r.r).ReadMIMEHeader()
	if err != nil {
		return rec, fmt.Errorf("warc: reading record headers: %w", err)
	}
	length, err := strconv.Atoi(headers.Get("Content-Length"))
	if err != nil || length < 0 {
		return rec, errors.New("warc: record has no usable Content-Length")
	}

	rec.Type = headers.Get("Warc-Type")
	rec.ID = headers.Get("Warc-Record-Id")
	rec.TargetURI = headers.Get("Warc-Target-Uri")
	rec.ContentType = headers.Get("Content-Type")
	rec.ConcurrentTo = headers.Get("Warc-Concurrent-To")
	rec.Truncated = headers.Get("Warc-Truncated")
	rec.Date, _ = time.Parse(time.RFC3339, headers.Get("Warc-Date"))

	rec.Block = make([]byte, length)
	if _, err := io.ReadFull(r.r, rec.Block); err != nil {
		return rec, fmt.Errorf("warc: record %s is cut short: %w", rec.ID, err)
	}
	if want := headers.Get("Warc-Block-Digest"); strings.HasPrefix(want, "sha1:") && want != digest(rec.Block) {
		return rec, fmt.Errorf("warc: record %s does not match its checksum", rec.ID)
	}

	// Two blank lines end a record.
	var tail [4]byte
	if _, err := io.ReadFull(r.r, tail[:]); err != nil || string(tail[:]) != "\r\n\r\n" {
		return rec, fmt.Errorf("warc: record %s is not followed by two blank lines", rec.ID)
	}
	return rec, nil
}

// ReadAll returns every record in a WARC file.
func ReadAll(r io.Reader) ([]Record, error) {
	reader, err := NewReader(r)
	if err != nil {
		return nil, err
	}
	var records []Record
	for {
		rec, err := reader.Next()
		if err == io.EOF {
			return records, nil
		}
		if err != nil {
			return records, err
		}
		records = append(records, rec)
	}
}
