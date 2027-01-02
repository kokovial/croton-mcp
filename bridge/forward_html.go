package bridge

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

// forwardHTML renders the complete decoded HTML source as text, offline and
// without truncation. It keeps text that CSS would hide, but no attribute, so
// no link address, image source or alternative text. Source that parseHTML
// refuses or that shows no text at all is refused.
func forwardHTML(ctx context.Context, source string) (string, error) {
	document, err := parseHTML(ctx, strings.TrimPrefix(source, "\ufeff"))
	if err != nil {
		return "", err
	}
	var out forwardRenderer
	out.render(document, false)
	if !out.visible {
		return "", errorCode(CodeUnsupported)
	}
	return out.text.String(), nil
}

// formattedHTML rebuilds the complete decoded HTML source, offline, from a
// fixed list of elements. It writes every tag itself and the source's text
// escaped, and no attribute but a small colspan or rowspan. Like forwardHTML,
// it keeps text that CSS would hide. More than MaxForwardMIMEBytes is refused,
// and so are source that parseHTML refuses and a result whose text has no
// visible character.
func formattedHTML(ctx context.Context, source string) (string, error) {
	document, err := parseHTML(ctx, strings.TrimPrefix(source, "\ufeff"))
	if err != nil {
		return "", err
	}
	var out forwardFormatter
	formatNode(&out, document, false)
	if out.Len() > MaxForwardMIMEBytes {
		return "", errorCode(CodeBoundsExceeded)
	}
	if !out.visible {
		return "", errorCode(CodeUnsupported)
	}
	return out.String(), nil
}

// parseHTML parses all sender HTML, offline. Source that takes more than
// maxParseWork returns CodeBoundsExceeded, and source the parser refuses
// CodeUnsupported. Parsing stops when ctx ends, with that end's own code.
func parseHTML(ctx context.Context, source string) (*html.Node, error) {
	reader := &parseReader{ctx: ctx, source: source}
	document, err := html.ParseWithOptions(reader, reader.option())
	if reader.err != nil {
		return nil, reader.err
	}
	if err != nil {
		return nil, errorCode(CodeUnsupported)
	}
	return document, nil
}

// maxParseWork limits the elements and attributes that the parser may copy.
// Ordinary mail leaves few elements open and stays far below it.
const maxParseWork = 1 << 19

// parseReader gives the parser its source one tag at a time and stops it when
// ctx ends or its work passes maxParseWork. The parser copies each formatting
// element left open, with its attributes, into every later block, and goes
// through those of html and body again at each such tag. It reads on only once
// it has handled all it was given, so its own lists then show what the next
// tag can make it copy. It exports neither list, hence the reflection.
type parseReader struct {
	ctx    context.Context
	source string
	parser reflect.Value
	work   int
	err    error
}

func (reader *parseReader) option() html.ParseOption {
	return reflect.MakeFunc(reflect.TypeFor[html.ParseOption](), func(args []reflect.Value) []reflect.Value {
		reader.parser = args[0].Elem()
		return nil
	}).Interface().(html.ParseOption)
}

func (reader *parseReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		reader.err = mapIMAPError(reader.ctx, err)
		return 0, reader.err
	}
	// Only the elements after the last marker, which is no element, are copied.
	formatting := reader.parser.FieldByName("afe")
	for i := formatting.Len() - 1; i >= 0; i-- {
		node := formatting.Index(i).Elem()
		if html.NodeType(node.FieldByName("Type").Uint()) != html.ElementNode {
			break
		}
		reader.work += 1 + node.FieldByName("Attr").Len()
	}
	// The html and body elements are the first two open ones.
	open := reader.parser.FieldByName("oe")
	for i := range min(open.Len(), 2) {
		reader.work += open.Index(i).Elem().FieldByName("Attr").Len()
	}
	if reader.work > maxParseWork {
		reader.err = errorCode(CodeBoundsExceeded)
		return 0, reader.err
	}
	if reader.source == "" {
		return 0, io.EOF
	}
	end := strings.IndexByte(reader.source, '>') + 1
	if end == 0 {
		end = len(reader.source)
	}
	n := copy(buffer, reader.source[:end])
	reader.source = reader.source[n:]
	return n, nil
}

type forwardFormatter struct {
	strings.Builder
	visible bool
}

// visibleRune excludes spaces, controls and the characters that Unicode gives
// no glyph, such as zero-width spaces, which pad mail that shows only images.
func visibleRune(r rune) bool {
	return unicode.IsGraphic(r) && !unicode.IsSpace(r) && r != '\u2800' &&
		!unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

var spaceControls = strings.NewReplacer("\v", " ", "\f", " ", "\r", " ", "\u0085", " ")

// formatNode writes nothing more once out is over the limit: misnested source
// can parse into a far larger tree.
func formatNode(out *forwardFormatter, node *html.Node, pre bool) {
	if out.Len() > MaxForwardMIMEBytes {
		return
	}
	tag := ""
	switch node.Type {
	case html.TextNode:
		text := node.Data
		if !pre {
			// forwardHTML collapses these, which only a character reference
			// can name here, so the text check never sees them.
			text = spaceControls.Replace(text)
		}
		out.visible = out.visible || strings.ContainsFunc(text, visibleRune)
		out.WriteString(html.EscapeString(text))
		return
	case html.ElementNode:
		switch node.Data {
		case "head", "script", "style", "template", "noscript", "iframe", "noembed", "noframes",
			"textarea", "select", "object", "svg", "math":
			return
		case "br":
			out.WriteString("<br>")
			return
		case "table":
			// Without its element, a caption's content is not valid in a table.
			for child := range node.ChildNodes() {
				if isCaption(child) {
					formatNode(out, child, pre)
				}
			}
			tag = "table"
		case "thead", "tbody", "tfoot", "tr", "td", "th", "h1", "h2", "h3", "h4", "h5", "h6",
			"p", "div", "ul", "ol", "li", "pre", "strong", "b", "em", "i":
			tag = node.Data
		}
	}

	if tag != "" {
		out.WriteString("<" + tag)
		if tag == "td" || tag == "th" {
			writeSpans(out, node)
		}
		out.WriteString(">")
	}
	if tag == "pre" {
		// HTML drops one line end here, so a line end of the content stays.
		out.WriteString("\n")
		pre = true
	}
	for child := range node.ChildNodes() {
		if tag != "table" || !isCaption(child) {
			formatNode(out, child, pre)
		}
	}
	if tag != "" {
		out.WriteString("</" + tag + ">")
	}
}

func isCaption(node *html.Node) bool {
	return node.Type == html.ElementNode && node.Data == "caption"
}

func writeSpans(out *forwardFormatter, cell *html.Node) {
	for _, name := range []string{"colspan", "rowspan"} {
		index := slices.IndexFunc(cell.Attr, func(attr html.Attribute) bool { return attr.Key == name })
		if index < 0 {
			continue
		}
		if span, err := strconv.Atoi(cell.Attr[index].Val); err == nil && span >= 2 && span <= 20 {
			fmt.Fprintf(out, ` %s="%d"`, name, span)
		}
	}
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
