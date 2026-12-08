# grawl

A polite web crawler in a single binary. Give it one start URL or a
thousand; it follows links breadth-first and prints one JSON object per
page.

```bash
go run ./cmd/grawl -depth 2 -max-pages 50 example.com | jq -c '{url, status, title}'
```

Results go to stdout, logs to stderr. Ctrl-C stops the crawl cleanly.

## Output

Every page is one line of JSON on stdout:

```json
{"url":"https://example.com/","depth":0,"status":200,"content_type":"text/html","title":"Example Domain","bytes":1256,"duration_ms":84,"links":["https://www.iana.org/domains/example"]}
```

Failures and redirects get a line too, with `error` or `redirect_to`.

**Markdown.** `-markdown` adds a `markdown` field with each page's main
content: the text a person came to read, without menus, footers and
scripts, and with links made absolute. It is the format to feed a search
index or a language model.

```bash
grawl -markdown -depth 2 docs.example.com | jq -r '"# " + .url, .markdown, ""' > docs.md
```

**WARC.** `-warc crawl.warc.gz` also writes a web archive: every response
in full, headers and body exactly as the server sent them, redirects,
errors and images included. WARC is the format of the Internet Archive
and Common Crawl, so the file opens in their tools, and you can
re-extract anything later without crawling again.

```bash
grawl -warc site.warc.gz -depth 5 example.com > pages.jsonl
```

A WARC file is appended to, never overwritten, so it works with `-state`.

## How far it goes

`-scope` decides which links are followed:

| Scope | Follows links to |
| --- | --- |
| `host` (default) | the hosts of the start URLs only |
| `domain` | those sites and their subdomains (`docs.example.com` → `www.example.com`) |
| `any` | anywhere |

```bash
# Two sites, each kept to itself
grawl example.com example.org

# A list of sites from a file, at most 200 URLs from each
grawl -seeds sites.txt -max-per-host 200 -max-pages 0

# Wherever the links lead, three hops out, a few pages per host
grawl -scope any -depth 3 -max-per-host 5 -max-pages 2000 example.com
```

Whatever the scope, `-depth`, `-max-pages` and `-max-per-host` bound the
crawl.

## Flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `-scope` | `host` | `host`, `domain` or `any`; see above |
| `-seeds` | none | File of start URLs, one per line (`-` for standard input) |
| `-depth` | 3 | Link hops to follow from a start URL (-1 = unlimited) |
| `-max-pages` | 500 | Stop after this many pages (0 = unlimited) |
| `-max-per-host` | 0 | URLs to take from any one host (0 = unlimited) |
| `-delay` | 500ms | Minimum gap between requests to one host |
| `-per-host` | 2 | Concurrent requests to one host |
| `-workers` | 32 | Concurrent requests in total |
| `-retries` | 2 | Tries after a temporary failure (-1 = none) |
| `-timeout` | 15s | Per-request timeout |
| `-markdown` | off | Add each page's main content as Markdown to its JSON line |
| `-warc` | none | Also archive every response to this WARC file (`.gz` to compress) |
| `-state` | none | Directory to save progress in; see Resuming |
| `-progress` | 10s | How often to log progress (0 = never) |
| `-ignore-robots` | off | Do not fetch or obey robots.txt (for sites you own) |
| `-allow-private` | off | Let links lead to private network addresses |
| `-user-agent` | `grawl/0.1` | User-Agent header |
| `-v` | off | Log each fetch |
| `-version` | | Print the version and exit |

## Manners

grawl is built to be a guest, not a burglar:

- It reads each host's robots.txt before anything else and obeys it
  (RFC 9309), including `Crawl-delay`. If robots.txt answers with a server
  error, the host is left alone.
- Requests to one host are spaced by `-delay`, or by the site's
  `Crawl-delay` if that is longer.
- A 429 or 503 backs off the whole host, with exponential delays and
  `Retry-After` honoured.
- Redirects are not followed blindly: the target is checked against the
  scope and robots.txt like any other URL.
- Hosts take turns. One slow or strict host never holds up the others,
  and a fast one never gets more than its share.

It also protects the machine it runs on. A page can link to
`http://localhost:8080/admin` or to a cloud metadata address, hoping the
crawler will fetch it from inside your network. grawl refuses to connect
to loopback and private addresses, checked after DNS, unless you named
the host as a start URL (so `grawl localhost:3000` works) or passed
`-allow-private`.

## Resuming

Give a crawl a state directory and it survives Ctrl-C, a crash or a
reboot. Run the same command, with the same start URLs, and it carries on:

```bash
grawl -state ./crawl-state -depth 5 example.com >> pages.jsonl
```

- Pages finished in an earlier run are not fetched or printed again, so
  append (`>>`) to collect the output of all runs in one file.
- `-max-pages` counts pages from earlier runs too. The same command always
  ends in the same place.
- A page that was in flight when the crawl died is fetched again. Nothing
  is lost; at worst a page is printed twice after a machine crash.
- To start over, delete the directory.

The state is one file, `journal.jsonl`: an append-only log of every URL
queued and every page finished. It is plain JSON lines, so `grep` and
`jq` work on it.

## Status

Early. It does not run JavaScript. The frontier is held in memory (the journal only makes it recoverable), so a
crawl is limited to what fits in RAM: millions of URLs, not billions.

Roadmap:

1. One site, in memory (done)
2. Politeness: robots.txt, per-host rate limits, retries with backoff (done)
3. Resumable crawls, with a journal on disk (done)
4. Many hosts at once: several start URLs, scopes, a scheduler that
   scales, private-network guard (done)
5. Markdown and WARC output (done)

## Layout

- `cmd/grawl` is the command line.
- `crawler` is the engine: a coordinator, a pool of workers, and the
  frontier that decides which URL goes next.
- `robots` is a standalone robots.txt parser.
- `warc` is a standalone WARC writer and reader.

## Development

```bash
go test -race ./...
```

```bash
go test ./robots -fuzz FuzzParse -fuzztime 20s
```
