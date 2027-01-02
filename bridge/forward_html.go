package bridge

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// forwardHTML renders the complete decoded HTML source as text, offline and
// without truncation. It keeps text that CSS would hide, but no attribute, so
// no link address, image source or alternative text. Source that parseHTML
// refuses or that shows no text at all is refused. With images, an img shows as
// "[Image]".
func forwardHTML(ctx context.Context, source string, images bool) (string, error) {
	document, err := parseHTML(ctx, strings.TrimPrefix(source, "\ufeff"))
	if err != nil {
		return "", err
	}
	out := forwardRenderer{images: images}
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
// attribute and in brackets after it, source with a forwardControl outside an
// href of an anchor is refused, and text loses its directionControls, which
// could show an address reversed. Like forwardHTML, it keeps text that CSS
// would hide. More than MaxForwardMIMEBytes is refused, and so are source that
// parse refuses and a result with neither a visible character nor a picture.
//
// A nonempty pictureID is the Content-ID of the one picture to keep. The source
// must then refer to it exactly once, as the src of an img that stays, and that
// img names draftID instead. Every other img is left out.
func formattedHTML(ctx context.Context, source string, keepLinks bool, pictureID, draftID string) (string, error) {
	reader := &parseReader{ctx: ctx, source: strings.TrimPrefix(source, "\ufeff")}
	if keepLinks {
		reader.links = map[*html.Node]bool{}
	}
	document, err := reader.parse()
	if err != nil {
		return "", err
	}
	if keepLinks && countControls(reader.source) != reader.controls {
		return "", errorCode(CodeUnsupported)
	}
	out := forwardFormatter{links: reader.links, pictureID: pictureID, draftID: draftID}
	formatNode(&out, document, false)
	if out.Len() > MaxForwardMIMEBytes {
		return "", errorCode(CodeBoundsExceeded)
	}
	if !out.visible || (pictureID != "" && out.pictures != 1) {
		return "", errorCode(CodeUnsupported)
	}
	for _, scripting := range []bool{true, false} {
		if pictureID == "" {
			break
		}
		references, err := pictureReferences(ctx, reader.source, pictureID, scripting)
		if err != nil {
			return "", err
		}
		if references > 1 {
			return "", errorCode(CodeUnsupported)
		}
	}
	return out.String(), nil
}

// pictureReferences counts the places in source that can name id by its cid
// address, in any attribute that is not plain text and in CSS. Where it knows
// no syntax, it counts wherever an address can start, even in a comment or
// selector of CSS: that refuses a picture, and a miss would not. Scripting
// decides whether a noscript holds text or elements.
func pictureReferences(ctx context.Context, source, id string, scripting bool) (int, error) {
	document, err := (&parseReader{ctx: ctx, source: source}).parse(html.ParseOptionEnableScripting(scripting))
	if err != nil {
		return 0, err
	}
	count := 0
	// The parser can copy an element, with its attributes, many times over.
	counted := map[html.Attribute]int{}
	for node := range document.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		if node.Data == "style" {
			var sheet strings.Builder
			for child := range node.ChildNodes() {
				if child.Type == html.TextNode {
					sheet.WriteString(child.Data)
				}
			}
			count += countAddresses(sheet.String(), id)
		}
		for _, attr := range node.Attr {
			references, ok := counted[attr]
			if !ok {
				references = attributeReferences(attr, id)
				counted[attr] = references
			}
			count += references
		}
	}
	return count, nil
}

// attributeReferences counts the references to id in one attribute.
func attributeReferences(attr html.Attribute, id string) int {
	value := attr.Val
	switch attr.Key {
	case "alt", "title", "id", "class", "name", "label", "summary", "placeholder", "originalsrc":
		// Text, or a mail client's own note of the src beside it.
		return 0
	case "src", "href", "background":
		if contentID(value) == id {
			return 1
		}
		return 0
	case "srcset", "imagesrcset":
		count := 0
		for _, candidate := range sourceCandidate.FindAllStringSubmatch(value, -1) {
			if contentID(candidate[1]) == id {
				count++
			}
		}
		return count
	case "srcdoc":
		// A page of its own, which is not read, so it counts as a reference.
		return 1
	case "archive", "values":
		value = listSeparators.Replace(value)
	case "content":
		value = refreshDelay.ReplaceAllString(value, "")
	default:
		if strings.HasPrefix(attr.Key, "data-") || strings.HasPrefix(attr.Key, "aria-") {
			return 0
		}
	}
	return countAddresses(value, id)
}

var (
	listSeparators = strings.NewReplacer(",", " ", ";", " ")
	refreshDelay   = regexp.MustCompile(`(?i)^[\s\d.]*[;,]?\s*(?:url\s*=)?`)
	// sourceCandidate matches an address and its descriptors, in which a comma
	// inside parentheses does not end them.
	sourceCandidate = regexp.MustCompile(`[\s,]*(\S*[^\s,])(?:\s(?:[^,(]|\([^)]*\)?)*)?`)
	// addressStart finds a cid scheme that starts a value or follows a space, a
	// quote or a bracket. After any other character it is part of a longer
	// address.
	addressStart  = regexp.MustCompile(`(?i)(?:^|[\x00-\x20"'(])c[\t\n\r]*i[\t\n\r]*d[\t\n\r]*:`)
	styleEscape   = regexp.MustCompile(`(?s)\\(?:[0-9A-Fa-f]{1,6}(?:\r\n|\s)?|\r\n|.)`)
	percentEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
)

// countAddresses counts the cid addresses of id in value, as it is or without
// its CSS escapes, whichever has more.
func countAddresses(value, id string) int {
	plain := styleEscape.ReplaceAllStringFunc(value, func(escape string) string {
		if code, err := strconv.ParseInt(strings.TrimSpace(escape[1:]), 16, 32); err == nil {
			return string(rune(code))
		}
		// CSS joins the lines around an escaped line end.
		return strings.TrimLeft(escape[1:], "\r\n\f")
	})
	most := 0
	for _, text := range []string{value, plain} {
		count := 0
		for _, match := range addressStart.FindAllStringIndex(text, -1) {
			if startsWithID(text[match[1]:], id) {
				count++
			}
		}
		most = max(most, count)
	}
	return most
}

// startsWithID reports whether address, after its scheme, is id up to its end
// or a character that can end it, read as contentID reads it.
func startsWithID(address, id string) bool {
	for address != "" {
		octet, size := address[0], 1
		if octet == '\t' || octet == '\n' || octet == '\r' {
			address = address[1:]
			continue
		}
		if id == "" {
			return octet <= ' ' || strings.IndexByte(`"'),;#`, octet) >= 0
		}
		if octet == '%' && len(address) >= 3 {
			if decoded, err := hex.DecodeString(address[1:3]); err == nil {
				octet, size = decoded[0], 3
			}
		}
		if octet != id[0] {
			return false
		}
		address, id = address[size:], id[1:]
	}
	return id == ""
}

var addressBreaks = strings.NewReplacer("\t", "", "\n", "", "\r", "")

// contentID returns the Content-ID that address names as a cid URL, or "". Like
// a URL parser, it ignores the controls and spaces around address, every tab
// and line break in it and a fragment after it.
func contentID(address string) string {
	address = strings.TrimFunc(address, func(r rune) bool { return r <= ' ' })
	scheme, id, _ := strings.Cut(addressBreaks.Replace(address), ":")
	if !strings.EqualFold(scheme, "cid") {
		return ""
	}
	id, _, _ = strings.Cut(id, "#")
	return percentEscape.ReplaceAllStringFunc(id, func(escape string) string {
		octet, _ := hex.DecodeString(escape[1:])
		return string(octet)
	})
}

// pictureSource returns the Content-ID that the src of an img names, or "".
func pictureSource(img *html.Node) string {
	for _, attr := range img.Attr {
		if attr.Key == "src" {
			return contentID(attr.Val)
		}
	}
	return ""
}

// parseHTML parses source as parse does, without following its links.
func parseHTML(ctx context.Context, source string) (*html.Node, error) {
	return (&parseReader{ctx: ctx, source: source}).parse()
}

// parse parses all sender HTML, offline. Source that takes more than
// maxParseWork returns CodeBoundsExceeded, and source the parser refuses
// CodeUnsupported. Parsing stops when ctx ends, with that end's own code.
func (reader *parseReader) parse(options ...html.ParseOption) (*html.Node, error) {
	document, err := html.ParseWithOptions(reader, append(options, reader.option())...)
	if reader.err != nil {
		return nil, reader.err
	}
	if err != nil {
		return nil, errorCode(CodeUnsupported)
	}
	return document, nil
}

// maxParseWork limits the elements and attributes that the parser may copy and
// the open elements that followLinks may go through. Ordinary mail leaves few
// elements open and stays far below it.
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
	offset int
	parser reflect.Value
	work   int
	err    error
	// links is nil without keepLinks. It holds the anchors that followLinks
	// lets linkAddress see, and link the one whose end tag may still come.
	// depth is how many elements were open after the last tag, and controls
	// counts the controls in every href of an anchor.
	links    map[*html.Node]bool
	link     *html.Node
	depth    int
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
	if reader.links != nil {
		reader.followLinks()
	}
	// The last read adds work too, and no later one would refuse it.
	if reader.work > maxParseWork {
		reader.err = errorCode(CodeBoundsExceeded)
		return 0, reader.err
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

// tagAttribute matches the name and value of an attribute as html.Tokenizer
// reads them, which drops a repeated one.
var tagAttribute = regexp.MustCompile(`(=?[^\s/>=]+|=)\s*(?:=\s*("[^"]*"|'[^']*'|[^\s>"'][^\s>]*)?)?`)

// followLinks records each anchor with exactly one href whose own end tag comes
// before any content outside it, and with only bold and italic inside. The tree
// shows none of this: a block, a table cell or another link can close the
// anchor and leave the rest of its link to copies or to nothing.
func (reader *parseReader) followLinks() {
	tokenizer, token := reader.parser.FieldByName("tokenizer").Elem(), reader.parser.FieldByName("tok")
	if tokenizer.FieldByName("raw").FieldByName("end").Int() != 0 {
		return // The source given so far ends inside a token.
	}
	kind := html.TokenType(token.FieldByName("Type").Uint())
	started := kind == html.StartTagToken
	anchorTag := (started || kind == html.EndTagToken) && token.FieldByName("Data").String() == "a"
	open := reader.parser.FieldByName("oe")
	// The parser inserts an empty paragraph for an end tag that closes none.
	inserted := kind == html.EndTagToken && token.FieldByName("Data").String() == "p" && open.Len() >= reader.depth
	reader.depth = open.Len()

	if reader.link != nil && anchorTag && !started {
		reader.links[reader.link] = true
		reader.link = nil
	} else if reader.link != nil {
		i, around := open.Len()-1, false
		for ; i >= 0 && openNode(open, i) != reader.link; i-- {
			reader.work++
			around = around || !boldOrItalic(openNode(open, i))
		}
		if closed := i < 0; closed && (started || inserted || reader.contentNext()) || !closed && around {
			reader.link = nil
		}
	}

	attrs := tokenizer.FieldByName("attr")
	if !started || !anchorTag || attrs.Len() == 0 {
		return
	}
	// Between tokens, the spans of the last tag's attributes count back from
	// offset.
	start := reader.offset + int(attrs.Index(0).Index(0).FieldByName("start").Int())
	hrefs := 0
	for _, attr := range tagAttribute.FindAllStringSubmatch(reader.source[start:reader.offset], -1) {
		if strings.EqualFold(attr[1], "href") {
			hrefs++
			reader.controls += countControls(attr[2])
		}
	}
	if anchor := openNode(open, open.Len()-1); hrefs == 1 && isAnchor(anchor) {
		reader.link = anchor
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
	// pictures counts each img written for one that names pictureID.
	pictureID, draftID string
	pictures           int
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
		case "img":
			if out.pictureID != "" && pictureSource(node) == out.pictureID {
				out.WriteString(`<img src="cid:` + out.draftID + `" alt="Image">`)
				out.pictures++
				out.visible = true
			}
			return
		case "a":
			if !out.links[node] {
				break
			}
			if address := linkAddress(node); address != "" {
				escaped := html.EscapeString(address)
				out.WriteString(`<a href="` + escaped + `">`)
				for child := range node.ChildNodes() {
					formatNode(out, child, pre)
				}
				// Right-to-left text would move a final slash or the like, and a
				// bracket that pairs with one outside, unless isolated.
				if last := rune(address[len(address)-1]); !unicode.IsLetter(last) && !unicode.IsDigit(last) || strings.ContainsAny(address, "()[]{}") {
					escaped = "\u2066" + escaped + "\u2069"
				}
				out.WriteString("</a> [" + escaped + "]")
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
// may hide a slash, backslash, percent sign or control, be it in UTF-8 or a
// single byte.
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
		if len(escape) < 2 || err != nil || strings.ContainsRune(`/\%`, rune(octet)) {
			return false
		}
	}
	decoded, err := url.PathUnescape(address)
	for err == nil && decoded != "" {
		r, size := utf8.DecodeRuneInString(decoded)
		if size == 1 {
			r = rune(decoded[0])
		}
		if unicode.IsControl(r) {
			return false
		}
		decoded = decoded[size:]
	}
	return err == nil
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
	images  bool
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
		case "img":
			if out.images {
				out.write("[Image]", pre)
			}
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
