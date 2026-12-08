// Command grawl crawls websites and prints one JSON object per page.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/darasus/grawl/crawler"
	"github.com/darasus/grawl/warc"
)

// version is what -version prints. A release build can replace it:
//
//	go build -ldflags "-X main.version=1.2.3" ./cmd/grawl
var version = "dev"

func main() {
	// main only translates an error into an exit code. Everything else is
	// in run, where deferred calls still execute; os.Exit skips them.
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "grawl:", err)
		os.Exit(1)
	}
}

func run() error {
	var cfg crawler.Config
	// TextVar works with any type that can turn itself into text and
	// back, which crawler.Scope can.
	flag.TextVar(&cfg.Scope, "scope", crawler.ScopeHost, "how far to roam: host (the start URLs' hosts), domain (their subdomains too) or any")
	flag.IntVar(&cfg.MaxDepth, "depth", 3, "link hops to follow from a start URL (-1 = unlimited)")
	flag.IntVar(&cfg.MaxPages, "max-pages", 500, "stop after this many pages (0 = unlimited)")
	flag.IntVar(&cfg.MaxPerHost, "max-per-host", 0, "URLs to take from any one host (0 = unlimited)")
	flag.DurationVar(&cfg.Delay, "delay", 500*time.Millisecond, "minimum gap between requests to one host")
	flag.IntVar(&cfg.PerHost, "per-host", 2, "concurrent requests to one host")
	flag.IntVar(&cfg.Workers, "workers", 32, "concurrent requests in total")
	flag.IntVar(&cfg.MaxRetries, "retries", 2, "tries after a temporary failure (-1 = none)")
	flag.DurationVar(&cfg.Timeout, "timeout", 15*time.Second, "per-request timeout")
	flag.StringVar(&cfg.StateDir, "state", "", "directory to save progress in; run again with the same one to resume")
	flag.DurationVar(&cfg.ProgressEvery, "progress", 10*time.Second, "how often to log progress (0 = never)")
	flag.BoolVar(&cfg.IgnoreRobots, "ignore-robots", false, "do not fetch or obey robots.txt (for sites you own)")
	flag.BoolVar(&cfg.AllowPrivate, "allow-private", false, "let links lead to private network addresses (start URLs always may)")
	flag.StringVar(&cfg.UserAgent, "user-agent", "", "User-Agent header (default grawl/0.1)")
	flag.BoolVar(&cfg.Markdown, "markdown", false, "add each page's main content as Markdown to its JSON line")
	warcFile := flag.String("warc", "", "also archive every response, in full, to this WARC file (.gz to compress)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	seedFile := flag.String("seeds", "", "file of start URLs, one per line (- for standard input)")
	verbose := flag.Bool("v", false, "log each fetch to stderr")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: grawl [flags] <url>...")
		fmt.Fprintln(os.Stderr, "\nCrawls from the start URLs and writes a JSON line per page to stdout.")
		fmt.Fprintln(os.Stderr, "\nflags:")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("grawl", version)
		return nil
	}

	seeds := flag.Args()
	if *seedFile != "" {
		fromFile, err := readSeeds(*seedFile)
		if err != nil {
			return err
		}
		seeds = append(seeds, fromFile...)
	}
	if len(seeds) == 0 {
		flag.Usage()
		return errors.New("no start URL given")
	}
	for i, seed := range seeds {
		if !strings.Contains(seed, "://") {
			seeds[i] = "https://" + seed
		}
	}

	// In Config, 0 retries means "use the default". On the command line
	// it should mean what it says.
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = -1
	}

	// Results go to stdout and logs to stderr, so `grawl site | jq` works.
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	cfg.Logger = log

	if *warcFile != "" {
		// Appending is always right for a WARC file: records are
		// self-contained, so a resumed crawl just adds more of them.
		file, err := os.OpenFile(*warcFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer file.Close()
		cfg.WARC = warc.NewWriter(file, strings.HasSuffix(*warcFile, ".gz"))
	}

	// ctx is cancelled on Ctrl-C or SIGTERM. A second Ctrl-C kills the
	// process the usual way, because stop() restores default handling.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
	}()

	out := json.NewEncoder(os.Stdout)
	out.SetEscapeHTML(false)

	stats, err := crawler.New(cfg).Run(ctx, seeds, func(p crawler.Page) {
		if err := out.Encode(p); err != nil {
			log.Error("writing result", "err", err)
		}
	})

	log.Info("done", "fetched", stats.Fetched, "redirected", stats.Redirected,
		"failed", stats.Failed, "blocked", stats.Blocked, "capped", stats.Capped,
		"retried", stats.Retried, "skipped", stats.Skipped, "hosts", stats.Hosts,
		"elapsed", stats.Elapsed.Round(time.Millisecond))

	if errors.Is(err, context.Canceled) {
		return nil // the user asked us to stop; that is not a failure
	}
	return err
}

// readSeeds reads start URLs from a file, one per line. Blank lines and
// lines starting with # are skipped. The name "-" means standard input.
func readSeeds(name string) ([]string, error) {
	var in io.Reader = os.Stdin
	if name != "-" {
		file, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		in = file
	}

	var seeds []string
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		seeds = append(seeds, line)
	}
	// Scan returns false at end of input and on a read error alike; Err
	// tells the two apart.
	return seeds, lines.Err()
}
