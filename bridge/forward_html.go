package bridge

import (
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// forwardHTML renders the complete decoded HTML source as text, offline and
// without truncation. It keeps text that CSS would hide, but no attribute, so
// no link address, image source or alternative text. Source that shows no
// text at all is refused.
func forwardHTML(source string) (string, error) {
	document, err := html.Parse(strings.NewReader(strings.TrimPrefix(source, "\ufeff")))
	if err != nil {
		return "", errorCode(CodeUnsupported)
	}
	var out forwardRenderer
	out.render(document, false)
	if !out.visible {
		return "", errorCode(CodeUnsupported)
	}
	return out.text.String(), nil
}

// forwardRenderer holds back separators until something follows them, so
// adjacent breaks give one line end and none starts or ends the text.
type forwardRenderer struct {
	text strings.Builder
	// prefix is the marker of the list item or later table cell just
	// entered, or both for an item that opens such a cell. A break before
	// the first content adds nothing to it.
	prefix  string
	brk     bool
	space   bool
	visible bool
}

func (out *forwardRenderer) render(node *html.Node, pre bool) {
	block, cell, start := false, false, out.text.Len()
	switch node.Type {
	case html.TextNode:
		out.write(node.Data, pre)
		return
	case html.ElementNode:
		switch node.Data {
		case "head", "script", "style", "template", "noscript":
			return
		case "br":
			out.lineBreak()
			return
		case "li":
			// An item that opens a later cell keeps its marker after the tab.
			if out.prefix != "\t" {
				out.flush()
				out.lineBreak()
			}
			out.prefix += "- "
			block = true
		case "td", "th":
			if hasEarlierCell(node) {
				out.flush()
				out.prefix = "\t"
			}
			cell = true
		case "p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "tr", "pre":
			out.lineBreak()
			block = true
			pre = pre || node.Data == "pre"
		}
	}

	for child := range node.ChildNodes() {
		out.render(child, pre)
	}
	// The tab or the row's own break follows a cell, not a break that ends its
	// content. A break still pending before an empty cell starts the row.
	if cell && out.text.Len() > start {
		out.brk = false
	}
	if block {
		// An empty item or last cell still shows its marker.
		if node.Data == "li" || node.Data == "tr" {
			out.flush()
		}
		out.lineBreak()
	}
}

func hasEarlierCell(cell *html.Node) bool {
	for node := cell.PrevSibling; node != nil; node = node.PrevSibling {
		if node.Type == html.ElementNode && (node.Data == "td" || node.Data == "th") {
			return true
		}
	}
	return false
}

func (out *forwardRenderer) lineBreak() {
	if out.prefix == "" {
		out.brk = true
	}
}

// flush writes the pending prefix, if any, after its pending line end.
func (out *forwardRenderer) flush() {
	if out.prefix != "" {
		out.separate()
	}
}

// write appends text after any pending separators, verbatim in pre and with
// whitespace collapsed across inline elements elsewhere.
func (out *forwardRenderer) write(text string, pre bool) {
	if !pre {
		for _, r := range text {
			if unicode.IsSpace(r) {
				out.space = true
				continue
			}
			out.separate()
			out.text.WriteRune(r)
			out.visible = true
		}
		return
	}
	out.separate()
	out.text.WriteString(text)
	out.visible = out.visible || strings.TrimSpace(text) != ""
}

func (out *forwardRenderer) separate() {
	switch {
	case out.brk || out.prefix != "":
		if out.brk && out.text.Len() > 0 {
			out.text.WriteByte('\n')
		}
		out.text.WriteString(out.prefix)
	case out.space && out.text.Len() > 0:
		out.text.WriteByte(' ')
	}
	out.brk, out.space, out.prefix = false, false, ""
}
