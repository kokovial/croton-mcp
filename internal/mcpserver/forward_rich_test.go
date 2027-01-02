//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"maps"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/html"
)

const (
	richNotice     = "[Formatted from HTML. Styling, images and link addresses were left out; hidden text may be shown.]"
	richPairNotice = "[Formatted from HTML. Styling, images and link addresses were left out; hidden text may be shown. The separate plain-text version was not used.]"
	richHTMLHeader = "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n"
)

func TestRichReceipt(t *testing.T) {
	// quoteHTML opens the HTML part of a draft without the caller's text.
	quoteHTML := normalHTML(strings.ReplaceAll(richNotice+"\n"+forwardQuote(""), "\n", "\r\n"))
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

		msg, err := mail.ReadMessage(strings.NewReader(appended[0]))
		requireForwardSetup(t, err)
		plain, formatted := leadingAlternative(t, msg)
		if files := savedFiles(t, appended[0]); len(files) != 1 || files[0].name != "attachment-1.bin" || !bytes.Equal(files[0].content, pdf) {
			t.Fatalf("saved files = %+v, want the source's PDF alone", files)
		}
		const header = "My note\n\n" + richNotice + "\n---------- Forwarded message ----------\nFrom: source@sender.test\nDate: Thu, 01 Jan 2026 00:00:00 +0000\nSubject: Receipt\n\n"
		want := header + "Your receipt\nItem\tQty\tPrice\nWidget\t1\t€ 5.00\nBolt\t2\t€ 0.50\nShipping\t€ 3.25\nTotal € 8.75"
		if plain != strings.ReplaceAll(want, "\n", "\r\n") {
			t.Fatalf("plain part = %q, want %q", plain, want)
		}
		want = strings.ReplaceAll(header, "\n", "<br>\r\n") + "<h1>Your receipt</h1>\r\n<table>\r\n<tbody><tr><th>Item</th><th>Qty</th><th>Price</th></tr>\r\n" +
			"<tr><td>Widget</td><td>1</td><td>€ 5.00</td></tr>\r\n<tr><td>Bolt</td><td>2</td><td>€ 0.50</td></tr>\r\n" +
			"<tr><td colspan=\"2\">Shipping</td><td>€ 3.25</td></tr></tbody></table>\r\n<p>Total <b>€ 8.75</b></p>"
		if formatted != want {
			t.Fatalf("HTML part = %q, want %q", formatted, want)
		}
		requireNoSMTP(t, peer, "saving a formatted draft")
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
		want = quoteHTML + `<h2>Order</h2>CodePay<p>See your order or call</p>` +
			`<table><thead><tr><th>Item</th></tr></thead><tfoot><tr><td rowspan="2">Sum</td></tr></tfoot></table>Hidden`
		if formatted != want {
			t.Fatalf("HTML part = %q, want %q", formatted, want)
		}

		// want shares normalHTML with the draft, so check the parsed part too.
		document, err := html.Parse(strings.NewReader(formatted))
		requireForwardSetup(t, err)
		listed := strings.Fields("table thead tbody tfoot tr td th h1 h2 h3 h4 h5 h6 p div br ul ol li pre strong b em i")
		var spans []string
		for node := range document.Descendants() {
			// The parser adds html, head and body itself.
			if node.Type == html.ElementNode && !slices.Contains([]string{"html", "head", "body"}, node.Data) && !slices.Contains(listed, node.Data) {
				t.Errorf("the HTML part holds a %s element", node.Data)
			}
			for _, attr := range node.Attr {
				spans = append(spans, fmt.Sprintf("%s %s=%s", node.Data, attr.Key, attr.Val))
			}
		}
		if !slices.Equal(spans, []string{"td rowspan=2"}) {
			t.Errorf("attributes = %q, want only the valid span", spans)
		}
		for _, trap := range []string{"href", "src", "http", "data:", "javascript", "run()", "No "} {
			if strings.Contains(formatted, trap) || strings.Contains(plain, trap) {
				t.Errorf("a part holds %q: %q, %q", trap, plain, formatted)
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
		want := "&lt;b&gt;note&lt;/b&gt;<br>\r\n&lt;/p&gt;&lt;a href=&#39;y&#39;&gt;&amp;amp;<br>\r\n<br>\r\n" +
			strings.Replace(quoteHTML, "Original  subject", "&lt;img src=&#34;x&#34;&gt; &amp; &lt;script&gt;s&lt;/script&gt;", 1) +
			"<p>1 &lt;u&gt;2&lt;/u&gt;</p>"
		if formatted != want {
			t.Errorf("HTML part = %q, want %q", formatted, want)
		}
	})

	// Anything but a supported, consistent HTML layout is refused, and never
	// saved as plain text instead.
	t.Run("Refuse", func(t *testing.T) {
		f, session := local(t)
		const body, empty = "<p>Receipt</p>", `<img src="x" alt="a"><textarea>1</textarea><p> &nbsp;</p>`
		const padded = `<img src="x"><p>&#8203;</p>`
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
			{"plain before too many files", multiStructure("mixed", append([]string{plainStructure("Hello")}, slices.Repeat([]string{pdf}, 60)...)...), "", "Hello", structureRead},
			{"alternative of too many parts", multiStructure("alternative", fmt.Sprintf(`(%s %s "related" ("type" "text/html" "boundary" "r") NIL NIL NIL)`, structure(body), strings.Repeat(image, 60))), "", body, structureRead},
			{"HTML-only alternative", multiStructure("alternative", structure(body)), "", body, structureRead},
			{"HTML then plain", multiStructure("mixed", structure(body), plainStructure("Hello")), "", body, structureRead},
			{"HTML and too many files then plain", multiStructure("mixed", slices.Concat([]string{structure(body)}, slices.Repeat([]string{pdf}, 60), []string{plainStructure("Hello")})...), "", body, structureRead},
			{"related", fmt.Sprintf(`(%s %s "related" ("type" "text/html" "boundary" "r") NIL NIL NIL)`, structure(body), image), "", body, structureRead},
			{"no text", structure(empty), richHTMLHeader, empty, wholeRead(empty)},
			{"only zero-width text", structure(padded), richHTMLHeader, padded, wholeRead(padded)},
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

		// Each refusal comes before that of a selected file that is too large
		// or of too many MIME parts, and then no selected file is fetched.
		t.Run("OverLimit", func(t *testing.T) {
			grow := func(encoded string) {
				f.locked(func() {
					f.structure = strings.Replace(f.structure, fmt.Sprintf(`"base64" %d `, len(encoded)), fmt.Sprintf(`"base64" %d `, bridge.MaxDraftMIMEBytes+1), 1)
				})
				f.takeLog()
			}
			encoded, ids := f.setForwardFiles(t, namedFile("application/pdf", "report.pdf", exportPayload(600)))
			grow(encoded[0])
			requireToolError(t, save(t, f, session, map[string]any{"partIds": ids}), errUnsupported)
			f.requireNoAppend(t, structureRead)
			requireToolError(t, save(t, f, session, map[string]any{"partIds": ids, "preserveHtml": false}), errBoundsExceeded)
			f.requireNoAppend(t, structureRead)

			headers := slices.Clip(slices.Concat(header, []string{"UID FETCH 1 (UID BODY.PEEK[1.MIME])"}))
			for _, tc := range []struct {
				name, header, body, want string
				reads                    []string
			}{
				{"no text", richHTMLHeader, empty, errUnsupported, append(headers, sectionPeek("1", len(empty)))},
				{"only zero-width text", richHTMLHeader, padded, errUnsupported, append(headers, sectionPeek("1", len(padded)))},
				{"charset mismatch", strings.Replace(richHTMLHeader, "utf-8", "iso-8859-1", 1), body, errUnsupported, headers},
				{"transfer mismatch", strings.Replace(richHTMLHeader, "8bit", "base64", 1), body, errUnsupported, headers},
				{"receipt", richHTMLHeader, body, errBoundsExceeded, append(headers, sectionPeek("1", len(body)))},
			} {
				encoded, ids := f.setForwardFiles(t, namedFile("application/pdf", "small.pdf", exportPayload(57)), namedFile("application/pdf", "report.pdf", exportPayload(600)))
				f.locked(func() {
					f.structure = strings.Replace(f.structure, plainStructure(forwardText), structure(tc.body), 1)
					f.body, f.mimeFields["1.MIME"] = tc.body, tc.header
				})
				within := f.structure
				grow(encoded[1])
				t.Run(tc.name, func(t *testing.T) {
					requireToolError(t, save(t, f, session, map[string]any{"partIds": ids}), tc.want)
					f.requireNoAppend(t, tc.reads)
					f.locked(func() {
						f.structure = strings.Replace(within, ` "mixed"`, strings.Repeat(" "+pdf, 60)+` "mixed"`, 1)
					})
					requireToolError(t, save(t, f, session, map[string]any{"partIds": ids, "omitUnselected": true}), tc.want)
					f.requireNoAppend(t, tc.reads)
				})
			}
		})
	})

	// The plain part keeps its 16,384-byte limit, with each line end as LF,
	// and the whole HTML part may be at most 262,144 bytes.
	t.Run("Bounds", func(t *testing.T) {
		f, session := local(t)
		room := maxSendTextBytes - len(richNotice+"\n"+forwardQuote(""))
		markup := bridge.MaxForwardMIMEBytes - len(quoteHTML) - len("a\r\n")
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
		for _, convert := range []bool{false, true} {
			requireForwardOutcome(t, save(t, f, session, map[string]any{"preserveHtml": false, "convertHtml": convert}), "accepted", 0, 0)
			literal, _ := f.requirePartsAppend(t, plainSourceRead)
			if text := plainDraftText(t, literal); text != strings.ReplaceAll(forwardQuote("Hello"), "\n", "\r\n") {
				t.Fatalf("convertHtml %t: text = %q, want the plain quote alone", convert, text)
			}
		}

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

// TestRichAlternative saves the HTML of a message that also has a plain part,
// and never its plain part instead.
func TestRichAlternative(t *testing.T) {
	const (
		sourceHeader = "From: source@sender.test\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nSubject: Receipt\r\nMIME-Version: 1.0\r\n"
		pair         = "Content-Type: multipart/alternative; boundary=pair\r\n\r\n" +
			"--pair\r\n" + plainMIME + "\r\nTotal 11.11\r\n" +
			"--pair\r\n" + richHTMLHeader + "\r\n<table><tr><td>Total</td><td>22.22</td></tr></table>\r\n--pair--\r\n"
		quote = richPairNotice + "\n---------- Forwarded message ----------\nFrom: source@sender.test\nDate: Thu, 01 Jan 2026 00:00:00 +0000\nSubject: Receipt\n\n"
	)
	// save saves one draft over TLS and returns its literal, its ID and the
	// sections that the call read.
	save := func(t *testing.T, server *testkit.Server, session *mcp.ClientSession, omitted int, args map[string]any) (string, string, []string) {
		t.Helper()
		before := len(server.Commands())
		args["preserveHtml"], args["returnId"] = true, true
		id := requireForwardReceipt(t, callTool(t, session, createForwardDraftTool, args), omitted)
		var sections []string
		for _, command := range server.Commands()[before:] {
			if _, peek, ok := strings.Cut(command.Raw, "BODY.PEEK["); ok {
				section, _, _ := strings.Cut(peek, "]")
				sections = append(sections, section)
			}
		}
		appended := server.Appended()
		if len(appended) != 1 {
			t.Fatalf("%d complete APPENDs, want one", len(appended))
		}
		return appended[0], id, sections
	}
	requireHTMLTotal := func(t *testing.T, plain, formatted string) {
		t.Helper()
		if want := strings.ReplaceAll(quote+"Total\t22.22", "\n", "\r\n"); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		if want := strings.ReplaceAll(quote, "\n", "<br>\r\n") + "<table><tbody><tr><td>Total</td><td>22.22</td></tr></tbody></table>"; formatted != want {
			t.Errorf("HTML part = %q, want %q", formatted, want)
		}
	}

	// The two versions show different totals. Only the HTML one is read,
	// saved and shown when the draft is reopened.
	t.Run("Choice", func(t *testing.T) {
		server, _, session, sourceID := forwardMailbox(t, sourceHeader+pair)
		literal, id, sections := save(t, server, session, 0, map[string]any{"messageId": sourceID})
		if want := []string{"HEADER", "1.MIME", "2.MIME", "2"}; !slices.Equal(sections, want) {
			t.Fatalf("sections read = %q, want %q", sections, want)
		}
		plain, formatted := alternative(t, literal)
		requireHTMLTotal(t, plain, formatted)

		var message getMessageResult
		callJSON(t, session, "get_message", map[string]any{"messageId": id}, &message)
		if message.Mailbox != "Entwürfe" || !strings.Contains(message.Text, "22.22") || strings.Contains(message.Text, "11.11") {
			t.Fatalf("reopened draft in %s = %q, want the HTML total alone", message.Mailbox, message.Text)
		}
	})

	// The pair opens a mixed message. The selected PDF is saved beside the
	// HTML, and nothing of the other file is read.
	t.Run("Files", func(t *testing.T) {
		pdf := []byte("%PDF-1.7 synthetic receipt\n%%EOF\n")
		file := func(kind, name string, content []byte) string {
			return "--mixed\r\n" + fileFields(kind, "filename="+name) + "\r\n" + base64.StdEncoding.EncodeToString(content) + "\r\n"
		}
		server, peer, session, sourceID := forwardMailbox(t, sourceHeader+"Content-Type: multipart/mixed; boundary=mixed\r\n\r\n--mixed\r\n"+pair+
			file("application/pdf", "receipt.pdf", pdf)+file("application/zip", "terms.zip", []byte("not selected"))+"--mixed--\r\n")
		parts := listParts(t, session, sourceID)
		if len(parts) != 2 || parts[0].Filename != "receipt.pdf" {
			t.Fatalf("source attachments = %+v, want the PDF and one more", parts)
		}
		literal, _, sections := save(t, server, session, 1, map[string]any{"messageId": sourceID, "to": forwardTo,
			"partIds": []string{parts[0].PartID}, "omitUnselected": true})
		if want := []string{"HEADER", "1.MIME", "1.1.MIME", "1.2.MIME", "1.2", "2"}; !slices.Equal(sections, want) {
			t.Fatalf("sections read = %q, want %q", sections, want)
		}
		msg, err := mail.ReadMessage(strings.NewReader(literal))
		requireForwardSetup(t, err)
		plain, formatted := leadingAlternative(t, msg)
		requireHTMLTotal(t, plain, formatted)
		if files := savedFiles(t, literal); len(files) != 1 || !bytes.Equal(files[0].content, pdf) {
			t.Fatalf("saved files = %+v, want the source's PDF alone", files)
		}
		requireNoSMTP(t, peer, "saving a formatted draft")
	})

	const body, pairHeader = "<p>22.22</p>", "Content-Type: multipart/alternative; boundary=pair\r\n"
	plain, formatted := plainStructure("11.11"), textStructure("html", "8bit", utf8Params, len(body))
	headerRead := slices.Clip(slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])", mimeRead("1")}))
	local := func(t *testing.T) (*forwardFixture, *mcp.ClientSession) {
		t.Helper()
		f := draftFixture(t)
		return f, connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true})
	}

	// Any other layout is refused from its BODYSTRUCTURE, and a part whose own
	// header disagrees with it before any body is read.
	t.Run("Refuse", func(t *testing.T) {
		f, session := local(t)
		const pdf = `("application" "pdf" ("name" "a.pdf") NIL NIL "base64" 8 NIL ("attachment" ("filename" "a.pdf")) NIL NIL)`
		const calendar = `("text" "calendar" ("charset" "utf-8") NIL NIL "8bit" 9 1 NIL NIL NIL NIL)`
		attached := func(part string) string {
			return strings.Replace(part, "1 NIL NIL NIL NIL)", `1 NIL ("attachment" NIL) NIL NIL)`, 1)
		}
		both := multiStructure("alternative", plain, formatted)
		requireRefused := func(t *testing.T, structure, plainHeader, htmlHeader string, reads []string) {
			t.Helper()
			f.set(structure, "1", "11.11", "2")
			f.setMIME(map[string]string{"HEADER": pairHeader, "1.MIME": plainHeader, "2.MIME": htmlHeader})
			f.takeLog()
			requireToolError(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id, "preserveHtml": true, "omitUnselected": true}), errUnsupported)
			f.requireNoAppend(t, reads)
		}
		for _, tc := range []struct{ name, structure string }{
			{"two HTML parts", multiStructure("alternative", formatted, formatted)},
			{"plain and two HTML parts", multiStructure("alternative", plain, formatted, formatted)},
			{"HTML before plain", multiStructure("alternative", formatted, plain)},
			{"calendar", multiStructure("alternative", plain, formatted, calendar)},
			{"file in the alternative", multiStructure("alternative", plain, formatted, pdf)},
			{"attached HTML", multiStructure("alternative", plain, attached(formatted))},
			{"attached plain", multiStructure("alternative", attached(plain), formatted)},
			{"wrapped plain", multiStructure("alternative", multiStructure("mixed", plain), formatted)},
			{"wrapped pair", multiStructure("alternative", both, pdf)},
			{"pair without a file", multiStructure("mixed", both)},
			{"pair after a file", multiStructure("mixed", pdf, both)},
			{"text after the pair", multiStructure("mixed", both, plain)},
			{"HTML after the pair", multiStructure("mixed", both, pdf, formatted)},
			{"attached message", multiStructure("mixed", both, pdf, nestedMessage)},
		} {
			t.Run(tc.name, func(t *testing.T) { requireRefused(t, tc.structure, plainMIME, richHTMLHeader, structureRead) })
		}
		for _, tc := range []struct{ name, old, new string }{
			{"charset", "utf-8", "iso-8859-1"},
			{"transfer encoding", "8bit", "base64"},
			{"disposition", "Content-Transfer", "Content-Disposition: attachment\r\nContent-Transfer"},
		} {
			t.Run("plain "+tc.name, func(t *testing.T) {
				requireRefused(t, both, strings.Replace(plainMIME, tc.old, tc.new, 1), richHTMLHeader, headerRead)
			})
			t.Run("HTML "+tc.name, func(t *testing.T) {
				requireRefused(t, both, plainMIME, strings.Replace(richHTMLHeader, tc.old, tc.new, 1), append(headerRead, mimeRead("2")))
			})
		}
	})

	// Each part is checked against its own BODYSTRUCTURE declarations.
	t.Run("Declarations", func(t *testing.T) {
		f, session := local(t)
		f.set(multiStructure("alternative", textStructure("plain", "base64", `("charset" "iso-8859-1")`, 8), formatted), "2", body)
		f.setMIME(map[string]string{"HEADER": pairHeader, "1.MIME": "Content-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: base64\r\n", "2.MIME": richHTMLHeader})
		f.takeLog()
		requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id, "preserveHtml": true}), "accepted", 0, 0)
		f.requirePartsAppend(t, append(headerRead, mimeRead("2"), sectionPeek("2", len(body))))
	})

	// Without preserveHtml, the same pair is quoted from its plain part.
	t.Run("Plain", func(t *testing.T) {
		f, session := local(t)
		f.set(multiStructure("alternative", plain, formatted), "1", "11.11")
		f.setMIME(map[string]string{"HEADER": pairHeader, "1.MIME": plainMIME, "2.MIME": richHTMLHeader})
		f.takeLog()
		for _, convert := range []bool{false, true} {
			result := callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id, "convertHtml": convert})
			if text := resultText(t, result); text != `{"outcome":"accepted","omissions":{"htmlAlternatives":1,"files":0,"attachedMessages":0}}` {
				t.Fatalf("convertHtml %t: result = %s, want the omitted HTML alternative", convert, text)
			}
			literal, _ := f.requirePartsAppend(t, append(headerRead, mimeRead("2"), sectionPeek("1", len("11.11"))))
			if text := plainDraftText(t, literal); text != strings.ReplaceAll(forwardQuote("11.11"), "\n", "\r\n") {
				t.Fatalf("convertHtml %t: text = %q, want the plain quote alone", convert, text)
			}
		}
	})
}
