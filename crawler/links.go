package crawler

import (
	"io"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// parsed is what we pull out of one HTML document.
type parsed struct {
	Title string
	Links []string // normalized, absolute, deduplicated within the page
}

// parseHTML reads an HTML document and returns its title and outgoing links.
// Relative links are resolved against base, or against <base href> if the
// document has one.
//
// It uses the tokenizer, not the tree builder: we only care about a few
// tags, and the tokenizer streams through the body without building a DOM.
func parseHTML(r io.Reader, base *url.URL) parsed {
	var out parsed
	seen := make(map[string]struct{})
	z := html.NewTokenizer(r)
	inTitle := false

	for {
		switch z.Next() {
		case html.ErrorToken:
			// io.EOF or a read error. Either way we keep what we have:
			// half a page of links is better than none.
			return out

		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			switch string(name) {
			case "title":
				inTitle = out.Title == ""
			case "base":
				if href, ok := attr(z, hasAttr, "href"); ok {
					if b, err := base.Parse(href); err == nil {
						base = b
					}
				}
			case "a":
				href, ok := attr(z, hasAttr, "href")
				if !ok {
					continue
				}
				u, err := base.Parse(strings.TrimSpace(href))
				if err != nil {
					continue
				}
				link, ok := Normalize(u)
				if !ok {
					continue
				}
				if _, dup := seen[link]; !dup {
					seen[link] = struct{}{}
					out.Links = append(out.Links, link)
				}
			}

		case html.TextToken:
			if inTitle {
				// Fields splits on any run of whitespace, so this also
				// collapses the newlines templates leave inside <title>.
				out.Title = strings.Join(strings.Fields(string(z.Text())), " ")
			}

		case html.EndTagToken:
			if name, _ := z.TagName(); string(name) == "title" {
				inTitle = false
			}
		}
	}
}

// attr scans the current tag's attributes for key.
func attr(z *html.Tokenizer, hasAttr bool, key string) (string, bool) {
	for hasAttr {
		var k, v []byte
		k, v, hasAttr = z.TagAttr()
		if string(k) == key {
			return string(v), true
		}
	}
	return "", false
}
