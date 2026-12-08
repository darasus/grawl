package robots

import (
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	// The cases are the examples from Google's robots.txt documentation,
	// which is what most site owners test their files against.
	tests := []struct {
		pattern string
		yes     []string
		no      []string
	}{
		{
			pattern: "/",
			yes:     []string{"/", "/anything", "/a/b?c=d"},
		},
		{
			pattern: "/fish",
			yes:     []string{"/fish", "/fish.html", "/fish/salmon.html", "/fishheads", "/fish.php?id=anything"},
			no:      []string{"/Fish.asp", "/catfish", "/?id=fish", "/desert/fish"},
		},
		{
			pattern: "/fish*",
			yes:     []string{"/fish", "/fish.html", "/fishheads/yummy.html"},
			no:      []string{"/Fish.asp", "/catfish"},
		},
		{
			pattern: "/fish/",
			yes:     []string{"/fish/", "/fish/?id=anything", "/fish/salmon.htm"},
			no:      []string{"/fish", "/fish.html", "/animals/fish/", "/Fish/Salmon.asp"},
		},
		{
			pattern: "/*.php",
			yes:     []string{"/index.php", "/filename.php", "/folder/filename.php", "/folder/filename.php?parameters", "/folder/any.php.file.html", "/filename.php/"},
			no:      []string{"/", "/windows.PHP"},
		},
		{
			pattern: "/*.php$",
			yes:     []string{"/filename.php", "/folder/filename.php"},
			no:      []string{"/filename.php?parameters", "/filename.php/", "/filename.php5", "/windows.PHP"},
		},
		{
			pattern: "/fish*.php",
			yes:     []string{"/fish.php", "/fishheads/catfish.php?parameters"},
			no:      []string{"/Fish.PHP"},
		},
		{
			pattern: "/a*b*c$",
			yes:     []string{"/abc", "/axbxc", "/axbxbc"},
			no:      []string{"/abcd", "/acb", "/bc"},
		},
		{
			pattern: "/$",
			yes:     []string{"/"},
			no:      []string{"/a"},
		},
		{
			pattern: "/dir/*$",
			yes:     []string{"/dir/", "/dir/x"},
			no:      []string{"/dir"},
		},
	}
	for _, tt := range tests {
		for _, path := range tt.yes {
			if !match(tt.pattern, path) {
				t.Errorf("match(%q, %q) = false, want true", tt.pattern, path)
			}
		}
		for _, path := range tt.no {
			if match(tt.pattern, path) {
				t.Errorf("match(%q, %q) = true, want false", tt.pattern, path)
			}
		}
	}
}

func TestAllowed(t *testing.T) {
	tests := []struct {
		name string
		file string
		want map[string]bool // path → allowed
	}{
		{
			name: "empty file allows everything",
			file: "",
			want: map[string]bool{"/": true, "/private": true},
		},
		{
			name: "simple disallow",
			file: "User-agent: *\nDisallow: /private",
			want: map[string]bool{"/": true, "/private": false, "/private/x": false, "/public": true},
		},
		{
			name: "longest match wins, whatever the order",
			file: "User-agent: *\nAllow: /p\nDisallow: /",
			want: map[string]bool{"/page": true, "/other": false},
		},
		{
			name: "allow wins a tie",
			file: "User-agent: *\nDisallow: /folder\nAllow: /folder",
			want: map[string]bool{"/folder/page": true},
		},
		{
			name: "a longer wildcard pattern beats a shorter literal",
			file: "User-agent: *\nAllow: /page\nDisallow: /*.htm",
			want: map[string]bool{"/page": true, "/page.htm": false},
		},
		{
			name: "only the root is allowed",
			file: "User-agent: *\nAllow: /$\nDisallow: /",
			want: map[string]bool{"/": true, "/page.htm": false},
		},
		{
			name: "empty disallow means no restriction",
			file: "User-agent: *\nDisallow:",
			want: map[string]bool{"/anything": true},
		},
		{
			name: "our own group replaces the wildcard group",
			file: "User-agent: *\nDisallow: /\n\nUser-agent: grawl\nDisallow: /tmp",
			want: map[string]bool{"/": true, "/page": true, "/tmp/x": false},
		},
		{
			name: "agent names match in any case",
			file: "User-agent: GRAWL\nDisallow: /x",
			want: map[string]bool{"/x": false, "/y": true},
		},
		{
			name: "other crawlers' groups do not apply",
			file: "User-agent: otherbot\nDisallow: /",
			want: map[string]bool{"/": true},
		},
		{
			name: "several agents share one group",
			file: "User-agent: otherbot\nUser-agent: grawl\nDisallow: /shared",
			want: map[string]bool{"/shared": false, "/": true},
		},
		{
			name: "groups for the same agent are merged",
			file: "User-agent: grawl\nDisallow: /a\n\nUser-agent: grawl\nDisallow: /b",
			want: map[string]bool{"/a": false, "/b": false, "/c": true},
		},
		{
			name: "a user-agent line after a rule starts a new group",
			file: "User-agent: otherbot\nDisallow: /\nUser-agent: grawl\nDisallow: /only-this",
			want: map[string]bool{"/": true, "/only-this": false},
		},
		{
			name: "unknown lines do not split a group",
			file: "User-agent: grawl\nSitemap: https://example.com/sitemap.xml\nDisallow: /x",
			want: map[string]bool{"/x": false},
		},
		{
			name: "rules before any user-agent are ignored",
			file: "Disallow: /\nUser-agent: *\nDisallow: /x",
			want: map[string]bool{"/": true, "/x": false},
		},
		{
			name: "comments, CRLF, odd spacing and a byte order mark",
			file: "\xef\xbb\xbf# hello\r\n  USER-AGENT :  *  # everyone\r\n\r\nDisAllow:/secret # shh\r\n",
			want: map[string]bool{"/secret": false, "/open": true},
		},
		{
			name: "query strings are part of the path",
			file: "User-agent: *\nDisallow: /*?sort=",
			want: map[string]bool{"/list?sort=asc": false, "/list": true},
		},
		{
			name: "robots.txt itself is always allowed",
			file: "User-agent: *\nDisallow: /",
			want: map[string]bool{"/robots.txt": true, "/": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rules := Parse([]byte(tt.file), "grawl")
			for path, want := range tt.want {
				if got := rules.Allowed(path); got != want {
					t.Errorf("Allowed(%q) = %v, want %v", path, got, want)
				}
			}
		})
	}
}

func TestCrawlDelay(t *testing.T) {
	tests := []struct {
		file string
		want time.Duration
	}{
		{"User-agent: *\nCrawl-delay: 2", 2 * time.Second},
		{"User-agent: *\nCrawl-delay: 0.5", 500 * time.Millisecond},
		{"User-agent: *\nCrawl-delay: 1\n\nUser-agent: grawl\nCrawl-delay: 3", 3 * time.Second},
		{"User-agent: otherbot\nCrawl-delay: 9", 0},
		{"User-agent: *\nCrawl-delay: soon", 0},
		{"User-agent: *\nCrawl-delay: -4", 0},
		{"User-agent: *\nCrawl-delay: NaN", 0},
		{"User-agent: *\nCrawl-delay: 1e99", 24 * time.Hour},
		{"Crawl-delay: 5", 0},
	}
	for _, tt := range tests {
		if got := Parse([]byte(tt.file), "grawl").CrawlDelay; got != tt.want {
			t.Errorf("CrawlDelay of %q = %v, want %v", tt.file, got, tt.want)
		}
	}
}

func TestAllowAllAndDisallowAll(t *testing.T) {
	if !AllowAll().Allowed("/x") {
		t.Error("AllowAll forbids /x")
	}
	if DisallowAll().Allowed("/x") {
		t.Error("DisallowAll permits /x")
	}
	var zero Rules
	if !zero.Allowed("/x") {
		t.Error("the zero Rules forbids /x")
	}
}

// FuzzParse feeds arbitrary bytes to the parser and matcher. robots.txt is
// written by strangers, so the one hard requirement is: never panic.
//
//	go test ./robots -fuzz FuzzParse -fuzztime 20s
func FuzzParse(f *testing.F) {
	f.Add([]byte("User-agent: *\nDisallow: /a*b$\nCrawl-delay: 1"), "/axb")
	f.Add([]byte("user-agent:grawl\nallow:*$\ndisallow:**"), "/")
	f.Add([]byte(":\n::\n#\nUser-agent\n"), "")
	f.Fuzz(func(t *testing.T, body []byte, path string) {
		rules := Parse(body, "grawl")
		rules.Allowed(path)
		if rules.CrawlDelay < 0 {
			t.Errorf("negative crawl delay %v", rules.CrawlDelay)
		}
	})
}
