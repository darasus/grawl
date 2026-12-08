package crawler

import (
	"bytes"
	"net/url"
	"strings"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	mdbase "github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base" // renamed: "base" is our URL below
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Elements that never carry a page's content.
var neverContent = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true,
	atom.Iframe: true, atom.Svg: true, atom.Canvas: true, atom.Nav: true,
	atom.Form: true, atom.Button: true, atom.Dialog: true,
	atom.Select: true, atom.Input: true, atom.Textarea: true,
}

// Elements that are site furniture at the top of a page, but may be part
// of the content inside an article: an article's <header> usually holds
// its title.
var pageChrome = map[atom.Atom]bool{
	atom.Header: true, atom.Footer: true, atom.Aside: true,
}

// toMarkdown turns an HTML document into Markdown of its main content:
// the text a person came to read, without menus, footers and scripts.
// Links and images are made absolute against base.
//
// Finding "the main content" is a heuristic. It trusts the page's own
// markup first: a <main> element, or a single <article>. Failing that it
// takes the whole body and removes the parts that are furniture by
// definition.
func toMarkdown(document []byte, base *url.URL) (string, error) {
	doc, err := html.Parse(bytes.NewReader(document))
	if err != nil {
		return "", err
	}
	if href, ok := findBase(doc); ok {
		if b, err := base.Parse(href); err == nil {
			base = b
		}
	}

	root, isBody := mainContent(doc)
	prune(root, isBody)
	absolutize(root, base)

	conv := converter.NewConverter(converter.WithPlugins(
		mdbase.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(),
		table.NewTablePlugin(),
	))
	out, err := conv.ConvertNode(root)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// mainContent picks the element that holds the page's content. isBody
// reports that nothing better than <body> was found.
func mainContent(doc *html.Node) (root *html.Node, isBody bool) {
	var main, body *html.Node
	var articles []*html.Node
	walk(doc, func(n *html.Node) {
		switch {
		case n.DataAtom == atom.Main || attrOf(n, "role") == "main":
			if main == nil {
				main = n
			}
		case n.DataAtom == atom.Article:
			articles = append(articles, n)
		case n.DataAtom == atom.Body:
			body = n
		}
	})
	switch {
	case main != nil:
		return main, false
	case len(articles) == 1:
		return articles[0], false // several articles is a listing, not a page about one thing
	case body != nil:
		return body, true
	}
	return doc, true
}

// prune removes, in place, the elements under root that are not content.
func prune(root *html.Node, isBody bool) {
	var doomed []*html.Node
	walk(root, func(n *html.Node) {
		if n == root || n.Type != html.ElementNode {
			return
		}
		_, hidden := lookupAttr(n, "hidden")
		if neverContent[n.DataAtom] || hidden || attrOf(n, "aria-hidden") == "true" ||
			(isBody && pageChrome[n.DataAtom] && !insideArticle(n)) {
			doomed = append(doomed, n)
		}
	})
	// Removing while walking would cut the branch the walk is sitting on.
	for _, n := range doomed {
		if n.Parent != nil {
			n.Parent.RemoveChild(n)
		}
	}
}

func insideArticle(n *html.Node) bool {
	for p := n.Parent; p != nil; p = p.Parent {
		if p.DataAtom == atom.Article {
			return true
		}
	}
	return false
}

// absolutize rewrites link and image addresses to absolute URLs, so the
// Markdown still points somewhere once it has left the page it came from.
func absolutize(root *html.Node, base *url.URL) {
	walk(root, func(n *html.Node) {
		var name string
		switch n.DataAtom {
		case atom.A:
			name = "href"
		case atom.Img:
			name = "src"
		default:
			return
		}
		for i := range n.Attr {
			if n.Attr[i].Key != name {
				continue
			}
			if u, err := base.Parse(strings.TrimSpace(n.Attr[i].Val)); err == nil {
				n.Attr[i].Val = u.String()
			}
		}
	})
}

func findBase(doc *html.Node) (href string, ok bool) {
	walk(doc, func(n *html.Node) {
		if n.DataAtom == atom.Base && !ok {
			href, ok = lookupAttr(n, "href")
		}
	})
	return href, ok
}

// walk calls visit for n and everything under it, parents first.
func walk(n *html.Node, visit func(*html.Node)) {
	visit(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, visit)
	}
}

func lookupAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func attrOf(n *html.Node, key string) string {
	val, _ := lookupAttr(n, key)
	return val
}
