//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/html"
)

const (
	richNotice     = "[Formatted from HTML. Styling, images and link addresses were left out; hidden text may be shown.]"
	richHTMLHeader = "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n"
)

// richMixed decodes one multipart/mixed draft of an alternative, returned as
// its plain and HTML parts, and then one file.
func richMixed(t *testing.T, literal string) (string, string, []byte) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(literal))
	requireForwardSetup(t, err)
	kind, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || kind != "multipart/mixed" {
		t.Fatalf("Content-Type = %q, want multipart/mixed", msg.Header.Get("Content-Type"))
	}
	reader := multipart.NewReader(msg.Body, params["boundary"])
	first, err := reader.NextRawPart()
	requireForwardSetup(t, err)
	body, err := io.ReadAll(first)
	requireForwardSetup(t, err)
	plain, formatted := alternative(t, "Content-Type: "+first.Header.Get("Content-Type")+"\r\n\r\n"+string(body))
	file, err := reader.NextRawPart()
	requireForwardSetup(t, err)
	if file.Header.Get("Content-Disposition") != `attachment; filename="attachment-1.bin"` || file.Header.Get("Content-Transfer-Encoding") != "base64" {
		t.Fatalf("file header = %v", file.Header)
	}
	content, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, file))
	requireForwardSetup(t, err)
	if _, err := reader.NextRawPart(); err != io.EOF {
		t.Fatal("the draft has more than two parts")
	}
	return plain, formatted, content
}

// richNodes parses formatted again and returns its elements, without the
// html, head and body the parser adds.
func richNodes(t *testing.T, formatted string) []*html.Node {
	t.Helper()
	document, err := html.Parse(strings.NewReader(formatted))
	requireForwardSetup(t, err)
	var nodes []*html.Node
	for node := range document.Descendants() {
		if node.Type == html.ElementNode && !slices.Contains([]string{"html", "head", "body"}, node.Data) {
			nodes = append(nodes, node)
		}
	}
	return nodes
}

func richText(node *html.Node) string {
	var text strings.Builder
	for child := range node.Descendants() {
		if child.Type == html.TextNode {
			text.WriteString(child.Data)
		}
	}
	return strings.TrimSpace(text.String())
}

func TestRichReceipt(t *testing.T) {
	// serve replaces f's source with body as one whole HTML message.
	serve := func(f *forwardFixture, body string) {
		f.set(textStructure("html", "8bit", utf8Params, len(body)), "1", body)
		f.setMIME(map[string]string{"HEADER": richHTMLHeader})
		f.takeLog()
	}
	wholeRead := func(body string) []string {
		return slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])", sectionPeek("1", len(body))})
	}
	local := func(t *testing.T) (*forwardFixture, *mcp.ClientSession) {
		t.Helper()
		f := draftFixture(t)
		return f, connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true})
	}
	save := func(t *testing.T, f *forwardFixture, session *mcp.ClientSession, extra map[string]any) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{"messageId": f.id, "preserveHtml": true}
		maps.Copy(args, extra)
		return callTool(t, session, createForwardDraftTool, args)
	}

	// A receipt with a PDF is saved once over TLS. Its HTML keeps each amount
	// in its item's row, both parts show the same text, and the PDF is intact.
	t.Run("Save", func(t *testing.T) {
		pdf := []byte("%PDF-1.7 synthetic receipt\n%%EOF\n")
		source := "From: source@sender.test\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nSubject: Receipt\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=mixed\r\n\r\n" +
			"--mixed\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
			"<html><body><h1>Your receipt</h1>\r\n<table width=3D\"600\">\r\n<tr><th>Item</th><th>Qty</th><th>Price</th></tr>\r\n" +
			"<tr><td>Widget</td><td>1</td><td>=E2=82=AC 5.00</td></tr>\r\n<tr><td>Bolt</td><td>2</td><td>=E2=82=AC 0.50</td></tr>\r\n" +
			"<tr><td colspan=3D\"2\" style=3D\"color:red\">Shipping</td>=\r\n<td>=E2=82=AC 3.25</td></tr></table>\r\n" +
			"<p>Total <b>=E2=82=AC 8.75</b></p></body></html>\r\n" +
			"--mixed\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=receipt.pdf\r\n\r\n" +
			base64.StdEncoding.EncodeToString(pdf) + "\r\n--mixed--\r\n"
		server, peer, session, sourceID := forwardMailbox(t, source)
		parts := listParts(t, session, sourceID)
		if len(parts) != 1 {
			t.Fatalf("source attachments = %+v, want one", parts)
		}
		requireForwardReceipt(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": sourceID, "to": forwardTo,
			"text": "My note", "preserveHtml": true, "partIds": []string{parts[0].PartID}, "returnId": true}), 0)
		appended := server.Appended()
		if len(appended) != 1 {
			t.Fatalf("%d complete APPENDs, want one", len(appended))
		}

		plain, formatted, file := richMixed(t, appended[0])
		if !bytes.Equal(file, pdf) {
			t.Fatal("the saved PDF differs from the source's bytes")
		}
		const header = "My note\n\n" + richNotice + "\n---------- Forwarded message ----------\nFrom: source@sender.test\nDate: Thu, 01 Jan 2026 00:00:00 +0000\nSubject: Receipt\n\n"
		want := header + "Your receipt\nItem\tQty\tPrice\nWidget\t1\t€ 5.00\nBolt\t2\t€ 0.50\nShipping\t€ 3.25\nTotal € 8.75"
		if plain != strings.ReplaceAll(want, "\n", "\r\n") {
			t.Fatalf("plain part = %q, want %q", plain, want)
		}
		if !strings.HasPrefix(formatted, strings.ReplaceAll(header, "\n", "<br>\r\n")+"<h1>Your receipt</h1>") {
			t.Fatalf("HTML part = %q, want the note, notice and forwarded header first", formatted)
		}
		var rows []string
		for _, node := range richNodes(t, formatted) {
			switch node.Data {
			case "tr":
				var cells []string
				for cell := range node.ChildNodes() {
					span := ""
					for _, attr := range cell.Attr {
						span += " " + attr.Key + "=" + attr.Val
					}
					cells = append(cells, cell.Data+span+":"+richText(cell))
				}
				rows = append(rows, strings.Join(cells, "|"))
			case "b":
				rows = append(rows, "b:"+richText(node))
			}
		}
		if want := []string{"th:Item|th:Qty|th:Price", "td:Widget|td:1|td:€ 5.00", "td:Bolt|td:2|td:€ 0.50", "td colspan=2:Shipping|td:€ 3.25", "b:€ 8.75"}; !slices.Equal(rows, want) {
			t.Fatalf("rows and bold text = %q, want %q", rows, want)
		}
		if peer.connections.Load() != 0 {
			t.Fatal("saving a formatted draft reached SMTP")
		}
	})

	// Hostile HTML leaves only the listed elements and spans, and its link
	// captions without any address, in both parts.
	t.Run("Elements", func(t *testing.T) {
		const body = `<!DOCTYPE html><html><head><title>No title</title><style>p{background:url(https://style.test/x)}</style></head><body onload="run()" background="https://image.test/b">` +
			`<h2 onclick="run()" id="x">Order</h2><script src="https://script.test/x">run()</script><style>td{}</style>` +
			`<form action="https://form.test/x"><label>Code</label><input value="No value"><textarea>No area</textarea><select><option>No option</option></select><button>Pay</button></form>` +
			`<iframe src="https://frame.test/x">No frame</iframe><svg onload="run()"><a href="https://svg.test/x"><text>No svg</text></a></svg>` +
			`<img src="https://image.test/y" alt="No alt"><img src="data:image/png;base64,AAAA">` +
			`<p style="color:red">See <a href="https://link.test/x">your order</a> or <a href="javascript:run()">call</a></p>` +
			`<table border="1"><thead><tr><th scope="col" colspan="21">Item</th></tr></thead><tfoot><tr><td rowspan="2" onclick="run()">Sum</td></tr></tfoot></table>` +
			`<span style="display:none">Hidden</span></body></html>`
		f, session := local(t)
		serve(f, body)
		requireForwardOutcome(t, save(t, f, session, nil), "accepted", 0, 0)
		literal, _ := f.requirePartsAppend(t, wholeRead(body))
		plain, formatted := alternative(t, literal)

		want := strings.ReplaceAll(richNotice+"\n"+forwardQuote("Order\nCodePay\nSee your order or call\nItem\nSum\nHidden"), "\n", "\r\n")
		if plain != want {
			t.Fatalf("plain part = %q, want %q", plain, want)
		}
		listed := strings.Fields("table thead tbody tfoot tr td th h1 h2 h3 h4 h5 h6 p div br ul ol li pre strong b em i")
		var spans []string
		for _, node := range richNodes(t, formatted) {
			if !slices.Contains(listed, node.Data) {
				t.Errorf("the HTML part holds a %s element", node.Data)
			}
			for _, attr := range node.Attr {
				spans = append(spans, fmt.Sprintf("%s %s=%s", node.Data, attr.Key, attr.Val))
			}
		}
		if !slices.Equal(spans, []string{"td rowspan=2"}) {
			t.Errorf("attributes = %q, want only the valid span", spans)
		}
		for _, part := range []string{plain, formatted} {
			if !strings.Contains(part, "See your order or call") {
				t.Errorf("a part lost a link caption: %q", part)
			}
			for _, trap := range []string{"href", "src", "http", "data:", "javascript", "run()", "No "} {
				if strings.Contains(part, trap) {
					t.Errorf("a part holds %q: %q", trap, part)
				}
			}
		}
	})

	// Markup in the caller's text, the source's subject or its escaped text
	// is literal text in the HTML part.
	t.Run("Escape", func(t *testing.T) {
		const body = "<p>1 &lt;u&gt;2&lt;/u&gt;</p>"
		f, session := local(t)
		serve(f, body)
		f.setHeader(strings.Replace(forwardHeader, "Original  subject", `<img src="x"> & <script>s</script>`, 1))
		requireForwardOutcome(t, save(t, f, session, map[string]any{"text": "<b>note</b>\n</p><a href='y'>&amp;"}), "accepted", 0, 0)
		literal, _ := f.requirePartsAppend(t, wholeRead(body))
		_, formatted := alternative(t, literal)
		for _, want := range []string{
			"&lt;b&gt;note&lt;/b&gt;<br>\r\n&lt;/p&gt;&lt;a href=&#39;y&#39;&gt;&amp;amp;<br>\r\n<br>\r\n" + richNotice,
			"Subject: &lt;img src=&#34;x&#34;&gt; &amp; &lt;script&gt;s&lt;/script&gt;<br>\r\n",
			"<p>1 &lt;u&gt;2&lt;/u&gt;</p>",
		} {
			if !strings.Contains(formatted, want) {
				t.Errorf("HTML part = %q, want %q", formatted, want)
			}
		}
		for _, node := range richNodes(t, formatted) {
			if node.Data != "br" && node.Data != "p" {
				t.Errorf("literal markup became a %s element", node.Data)
			}
		}
	})

	// Anything but a supported, consistent HTML layout is refused, and never
	// saved as plain text instead.
	t.Run("Refuse", func(t *testing.T) {
		f, session := local(t)
		const body, empty = "<p>Receipt</p>", `<img src="x" alt="a"><textarea>1</textarea><p> &nbsp;</p>`
		structure := func(body string) string { return textStructure("html", "8bit", utf8Params, len(body)) }
		const image = `("image" "png" NIL "<logo@sender.test>" NIL "base64" 420 NIL ("inline" NIL) NIL NIL)`
		const pdf = `("application" "pdf" ("name" "a.pdf") NIL NIL "base64" 8 NIL ("attachment" ("filename" "a.pdf")) NIL NIL)`
		header := wholeRead("")[:len(structureRead)+1]
		for _, tc := range []struct {
			name, structure, header, body string
			reads                         []string
		}{
			{"plain", plainStructure("Hello"), plainMIME, "Hello", structureRead},
			{"plain before a file", multiStructure("mixed", plainStructure("Hello"), pdf), "", "Hello", structureRead},
			{"plain and HTML alternative", multiStructure("alternative", plainStructure("Hello"), structure(body)), "", "Hello", structureRead},
			{"HTML-only alternative", multiStructure("alternative", structure(body)), "", body, structureRead},
			{"HTML then plain", multiStructure("mixed", structure(body), plainStructure("Hello")), "", body, structureRead},
			{"related", fmt.Sprintf(`(%s %s "related" ("type" "text/html" "boundary" "r") NIL NIL NIL)`, structure(body), image), "", body, structureRead},
			{"no text", structure(empty), richHTMLHeader, empty, wholeRead(empty)},
			{"control reference", structure("<p>a&#27;b</p>"), richHTMLHeader, "<p>a&#27;b</p>", wholeRead("<p>a&#27;b</p>")},
			{"charset mismatch", structure(body), strings.Replace(richHTMLHeader, "utf-8", "iso-8859-1", 1), body, header},
			{"transfer mismatch", structure(body), strings.Replace(richHTMLHeader, "8bit", "base64", 1), body, header},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.set(tc.structure, "1", tc.body)
				f.setMIME(map[string]string{"HEADER": tc.header})
				f.takeLog()
				requireToolError(t, save(t, f, session, map[string]any{"omitUnselected": true}), errUnsupported)
				f.requireNoAppend(t, tc.reads)
			})
		}
	})

	// The plain part keeps its 16,384-byte limit, with each line end as LF,
	// and the whole HTML part may be at most 262,144 bytes.
	t.Run("Bounds", func(t *testing.T) {
		f, session := local(t)
		prefix := richNotice + "\n" + forwardQuote("")
		room := maxSendTextBytes - len(prefix)
		markup := bridge.MaxForwardMIMEBytes - len(normalHTML(strings.ReplaceAll(prefix, "\n", "\r\n"))) - len("a\r\n")
		// Lines stay short. Each unclosed <p> of the source is rebuilt as 7
		// bytes, so a full line is 702 bytes of HTML, and a space is one.
		line := strings.Repeat("<p>", 100) + "\r\n"
		filled := func(size int) string {
			return "a" + strings.Repeat(" ", size%702) + "\r\n" + strings.Repeat(line, size/702)
		}
		lines := func(size int) string {
			return strings.Repeat(strings.Repeat("a", 499)+"\r\n", size/500) + strings.Repeat("a", size%500)
		}
		for _, tc := range []struct{ name, body, want string }{
			{"largest plain part", lines(room), ""},
			{"plain part over", lines(room + 1), errBoundsExceeded},
			{"largest HTML", filled(markup), ""},
			{"HTML over with its header", filled(markup + 1), errBoundsExceeded},
			{"HTML over alone", "a" + strings.Repeat(line, 400), errBoundsExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				serve(f, tc.body)
				result := save(t, f, session, nil)
				if tc.want != "" {
					requireToolError(t, result, tc.want)
					f.requireNoAppend(t, wholeRead(tc.body))
					return
				}
				requireForwardOutcome(t, result, "accepted", 0, 0)
				f.requirePartsAppend(t, wholeRead(tc.body))
			})
		}
	})

	t.Run("Input", func(t *testing.T) {
		f, session := local(t)
		serve(f, "<p>Receipt</p>")
		for _, args := range []map[string]any{
			{"preserveHtml": nil},
			{"preserveHtml": "true"},
			{"preserveHtml": 1},
			{"PreserveHtml": true},
			{"preserveHTML": true},
			{"preserveHtml": true, "convertHtml": true},
		} {
			args["messageId"] = f.id
			requireToolError(t, callTool(t, session, createForwardDraftTool, args), errInvalidArgument)
		}
		f.requireNoBridge(t, "an invalid preserveHtml")
	})

	// False changes nothing, and true changes neither the consent to omit a
	// file nor the grants that returnId needs.
	t.Run("Access", func(t *testing.T) {
		f, session := local(t)
		const body = "<p>Receipt</p>"
		serve(f, body)
		requireToolError(t, save(t, f, session, map[string]any{"preserveHtml": false}), errHTMLOnly)
		f.requireNoAppend(t, structureRead)
		requireForwardOutcome(t, save(t, f, session, map[string]any{"preserveHtml": false, "convertHtml": true}), "accepted", 0, 0)
		literal, _ := f.requirePartsAppend(t, wholeRead(body))
		if text := plainDraftText(t, literal); text != strings.ReplaceAll(convertedNotice+forwardQuote("Receipt"), "\n", "\r\n") {
			t.Fatalf("text = %q, want the converted quote alone", text)
		}
		requireForwardOutcome(t, save(t, f, session, map[string]any{"convertHtml": false}), "accepted", 0, 0)
		literal, _ = f.requirePartsAppend(t, wholeRead(body))
		alternative(t, literal)

		f.setHTMLForward(t, body, exportPayload(600))
		f.takeLog()
		requireToolError(t, save(t, f, session, nil), errUnsupported)
		f.requireNoAppend(t, structureRead)
		requireForwardOutcome(t, save(t, f, session, map[string]any{"omitUnselected": true}), "accepted", 1, 0)
		reads := slices.Insert(wholeRead(body), len(structureRead)+1, "UID FETCH 1 (UID BODY.PEEK[1.MIME])")
		f.requirePartsAppend(t, reads)

		const forwards, both = "mail.organize.forward_drafts", "mail.read,mail.organize.forward_drafts"
		settings := owneroauth.Settings{RemoteWrites: true}
		server := httpEndpoint(t, f.store.adapter, settings, nil, "", nil, nil, grantAccess(settings), 10*time.Second)
		receipt := map[string]any{"omitUnselected": true, "returnId": true}
		requireToolError(t, save(t, f, seenClient(t, server, forwards, "2026-07-28"), receipt), errAccessDenied)
		f.requireNoBridge(t, "returnId without mail.read")
		requireForwardReceipt(t, save(t, f, seenClient(t, server, both, "2026-07-28"), receipt), 1)
		f.requirePartsAppend(t, reads)
	})
}
