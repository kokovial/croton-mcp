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

// formattedHTML rebuilds the complete decoded HTML source, offline, from a
// fixed list of elements. It writes every tag itself and the source's text
// escaped, and no attribute but a small colspan or rowspan. With keepLinks, an
// anchor with a linkAddress also stays, with that address as its only
// attribute and in brackets after it, source with a forwardControl outside the
// first href of an anchor is refused, and text loses its directionControls,
// which could show an address reversed. Like forwardHTML, it keeps text that
// CSS would hide. More than MaxForwardMIMEBytes is refused, and so are source
// that takes more than maxParseWork to parse and a result whose text has no
// visible character. Parsing stops when ctx ends.
func formattedHTML(ctx context.Context, source string, keepLinks bool) (string, error) {
	reader := &parseReader{ctx: ctx, source: strings.TrimPrefix(source, "\ufeff")}
	if keepLinks {
		reader.links = map[*html.Node]bool{}
	}
	document, err := html.ParseWithOptions(reader, reader.option())
	if reader.err != nil {
		return "", reader.err
	}
	if err != nil || keepLinks && countControls(reader.source) != reader.controls {
		return "", errorCode(CodeUnsupported)
	}
	out := forwardFormatter{links: reader.links}
	formatNode(&out, document, false)
	if out.Len() > MaxForwardMIMEBytes {
		return "", errorCode(CodeBoundsExceeded)
	}
	if !out.visible {
		return "", errorCode(CodeUnsupported)
	}
	return out.String(), nil
}

// maxParseWork limits the elements and attributes that the parser may copy.
// Ordinary mail leaves few elements open and stays far below it.
const maxParseWork = 1 << 19

// parseReader gives html.Parse its source one tag at a time and stops it when
// ctx ends or its work passes maxParseWork. The parser copies each formatting
// element left open, with its attributes, into every later block, and goes
// through those of html and body again at each such tag. It reads on only once
// it has handled all it was given, so its own lists then show what the next
// tag can make it copy. It exports neither list, hence the reflection.
type parseReader struct {
	ctx    context.Context
	source string
	offset int
	parser reflect.Value
	work   int
	err    error
	// links is nil without keepLinks. It holds the anchors that followLinks
	// lets linkAddress see, and link the last of them until its link ends.
	// passed is set once other content follows a link that has no end tag yet.
	// controls counts the controls in the first href of every anchor.
	links    map[*html.Node]bool
	link     *html.Node
	passed   bool
	controls int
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
	if reader.links != nil {
		reader.followLinks()
	}
	rest := reader.source[reader.offset:]
	if rest == "" {
		return 0, io.EOF
	}
	end := strings.IndexByte(rest, '>') + 1
	if end == 0 {
		end = len(rest)
	}
	n := copy(buffer, rest[:end])
	reader.offset += n
	return n, nil
}

// followLinks records each anchor just opened by a tag with exactly one href,
// and drops it again once its link goes around anything but bold and italic.
// The tree shows neither: the tokenizer drops a repeated attribute, and a block
// can close the anchor and leave the rest of its link to copies or to nothing.
// Copies are never recorded.
func (reader *parseReader) followLinks() {
	tokenizer, token := reader.parser.FieldByName("tokenizer").Elem(), reader.parser.FieldByName("tok")
	if tokenizer.FieldByName("raw").FieldByName("end").Int() != 0 {
		return // The source given so far ends inside a token.
	}
	kind := html.TokenType(token.FieldByName("Type").Uint())
	started := kind == html.StartTagToken
	anchorTag := (started || kind == html.EndTagToken) && token.FieldByName("Data").String() == "a"
	open := reader.parser.FieldByName("oe")

	if reader.link != nil {
		i, around := open.Len()-1, false
		for ; i >= 0 && openNode(open, i) != reader.link; i-- {
			around = around || !boldOrItalic(openNode(open, i))
		}
		switch closed := i < 0; {
		case !closed && !around:
			// Its caption goes on.
		case closed && anchorTag && (started || !reader.passed):
			reader.link = nil // The next link or its own end tag ends it.
		case closed && !anchorTag && (reader.passed || !started && !reader.contentNext()):
			// Its own end tag may still come.
		case closed && !anchorTag && !started && !reader.copying():
			// The end of a table cell or the like ended it, unless its end tag
			// comes after this content.
			reader.passed = true
		default:
			delete(reader.links, reader.link)
			reader.link = nil
		}
	}

	// Between tokens, the spans of the last tag's attributes count back from
	// offset.
	attrs := tokenizer.FieldByName("attr")
	if !started || !anchorTag {
		return
	}
	span := func(attr, part int, end string) int {
		return reader.offset + int(attrs.Index(attr).Index(part).FieldByName(end).Int())
	}
	for i := range attrs.Len() {
		if !strings.EqualFold(reader.source[span(i, 0, "start"):span(i, 0, "end")], "href") {
			continue
		}
		reader.controls += countControls(reader.source[span(i, 1, "start"):span(i, 1, "end")])
		// The byte after the value, such as its quote, belongs to no name.
		later := html.NewTokenizer(strings.NewReader("<a " + reader.source[span(i, 1, "end")+1:reader.offset]))
		later.Next()
		repeated := slices.ContainsFunc(later.Token().Attr, func(attr html.Attribute) bool { return attr.Key == "href" })
		if anchor := openNode(open, open.Len()-1); !repeated && isAnchor(anchor) {
			reader.links[anchor], reader.link, reader.passed = true, anchor, false
		}
		return
	}
}

// contentNext reports whether anything but space, a comment or an end tag is
// next in the source.
func (reader *parseReader) contentNext() bool {
	next := html.NewTokenizer(strings.NewReader(reader.source[reader.offset:]))
	kind := next.Next()
	if kind == html.TextToken && strings.TrimSpace(string(next.Text())) == "" {
		kind = next.Next()
	}
	return kind == html.TextToken || kind == html.StartTagToken || kind == html.SelfClosingTagToken
}

// copying reports whether the parser would copy an anchor into what follows.
func (reader *parseReader) copying() bool {
	list := reader.parser.FieldByName("afe")
	for i := list.Len() - 1; i >= 0 && openNode(list, i).Type == html.ElementNode; i-- {
		if isAnchor(openNode(list, i)) {
			return true
		}
	}
	return false
}

// openNode returns node i of one of the parser's lists.
func openNode(list reflect.Value, i int) *html.Node {
	return (*html.Node)(list.Index(i).UnsafePointer())
}

func boldOrItalic(node *html.Node) bool {
	return slices.Contains([]string{"strong", "b", "em", "i"}, node.Data)
}

// forwardControl reports whether r is a control other than a line end or tab.
func forwardControl(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\t'
}

func countControls(text string) int {
	count := 0
	for _, r := range text {
		if forwardControl(r) {
			count++
		}
	}
	return count
}

type forwardFormatter struct {
	strings.Builder
	links   map[*html.Node]bool
	visible bool
}

// visibleRune excludes spaces, controls and the characters that Unicode gives
// no glyph, such as zero-width spaces, which pad mail that shows only images.
func visibleRune(r rune) bool {
	return unicode.IsGraphic(r) && !unicode.IsSpace(r) && r != '\u2800' &&
		!unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

var spaceControls = strings.NewReplacer("\v", " ", "\f", " ", "\r", " ", "\u0085", " ")

// directionControls are the invisible characters that embed, override or
// isolate the direction of the text after them.
var directionControls = strings.NewReplacer("\u202a", "", "\u202b", "", "\u202c", "", "\u202d", "", "\u202e", "",
	"\u2066", "", "\u2067", "", "\u2068", "", "\u2069", "")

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
		if out.links != nil {
			text = directionControls.Replace(text)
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
		case "a":
			if !out.links[node] {
				break
			}
			if address := html.EscapeString(linkAddress(node)); address != "" {
				out.WriteString(`<a href="` + address + `">`)
				for child := range node.ChildNodes() {
					formatNode(out, child, pre)
				}
				out.WriteString("</a> [" + address + "]")
				return
			}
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

// maxLinkBytes limits the address of a kept link.
const maxLinkBytes = 2048

// linkAddress returns, exactly as parsed, the href of an anchor that
// followLinks recorded if its link may be kept, or "". Its caption must show
// some text and hold no element but strong, b, em and i.
func linkAddress(anchor *html.Node) string {
	address := anchor.Attr[slices.IndexFunc(anchor.Attr, func(attr html.Attribute) bool { return attr.Key == "href" })].Val
	if !plainHTTPS(address) {
		return ""
	}

	visible := false
	for node := range anchor.Descendants() {
		switch node.Type {
		case html.TextNode:
			visible = visible || strings.ContainsFunc(node.Data, visibleRune)
		case html.ElementNode:
			if !boldOrItalic(node) {
				return ""
			}
		}
	}
	if !visible {
		return ""
	}
	return address
}

// plainHTTPS reports whether address is an absolute https address of printable
// ASCII, at most maxLinkBytes long, that is only a DNS name with a dot, even
// when fully qualified by a final one, and an optional path. No escape in it
// may hide a slash, backslash, percent sign or control.
func plainHTTPS(address string) bool {
	scheme, rest, _ := strings.Cut(address, "://")
	if len(address) > maxLinkBytes || !strings.EqualFold(scheme, "https") ||
		strings.ContainsFunc(address, func(r rune) bool { return r <= ' ' || r >= 127 || strings.ContainsRune(`?#\`, r) }) {
		return false
	}
	// A user name, a port or an escape is no part of a DNS name.
	host, _, _ := strings.Cut(rest, "/")
	host = strings.TrimSuffix(host, ".")
	if !strings.Contains(host, ".") || !dnsName(host) {
		return false
	}
	for _, escape := range strings.Split(address, "%")[1:] {
		octet, err := strconv.ParseUint(escape[:min(2, len(escape))], 16, 8)
		if len(escape) < 2 || err != nil || octet < ' ' || octet == 127 || strings.ContainsRune(`/\%`, rune(octet)) {
			return false
		}
	}
	return true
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
