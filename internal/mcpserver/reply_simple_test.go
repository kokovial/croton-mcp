//go:build linux || darwin

package mcpserver

import (
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// simpleReplyText holds Unicode, a list, standalone bold, unmatched markers,
// blanks, literal markup and both line ends, and nothing of the parent.
// simpleReplyHTML is its fixed markup.
const (
	simpleReplyText = "**Zoë's list ✓**\n- Café <b>déjà vu</b>\r\n- Milk & eggs\n\n\n" +
		"<img src=\"https://remote.test/x.png\" onerror=alert(1)>\n[Markdown](https://remote.test/m)\n**a** and **b**\n- 東京\n**Done**\n"
	simpleReplyHTML = "<strong>Zoë&#39;s list ✓</strong><br>\r\n<ul>\r\n<li>Café &lt;b&gt;déjà vu&lt;/b&gt;</li>\r\n<li>Milk &amp; eggs</li>\r\n</ul>\r\n<br>\r\n<br>\r\n" +
		"&lt;img src=&#34;https://remote.test/x.png&#34; onerror=alert(1)&gt;<br>\r\n[Markdown](https://remote.test/m)<br>\r\n**a** and **b**<br>\r\n" +
		"<ul>\r\n<li>東京</li>\r\n</ul>\r\n<strong>Done</strong><br>\r\n"
)

// simpleParentSubject and simpleParentBody are the subject and HTML body of
// the parent, each with links, tags and list markers.
const (
	simpleParentSubject = "- <b>Parent subject</b> https://parent.test/subject"
	simpleParentBody    = "<h1>Parent heading</h1>\r\n<ul><li>Parent item</li></ul>\r\n- Parent dash\r\n**Parent bold**\r\n" +
		"<a href=\"https://parent.test/body\">Parent link</a>\r\n<script>alert('parent')</script>"
)

// simpleTag matches anything a client could read as a tag.
var simpleTag = regexp.MustCompile(`<[^>]*>?`)

// requireSimpleText requires plain to be text with CRLF line ends and html to
// be want, whose only tags are lists, items, bold and breaks without
// attributes.
func requireSimpleText(t *testing.T, label, plain, html, text, want string) {
	t.Helper()
	if normalized := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n"); plain != normalized || html != want {
		t.Fatalf("%s sent %q and %q, want %q and %q", label, plain, html, normalized, want)
	}
	for _, tag := range simpleTag.FindAllString(html, -1) {
		if !slices.Contains([]string{"<ul>", "</ul>", "<li>", "</li>", "<strong>", "</strong>", "<br>"}, tag) {
			t.Fatalf("%s HTML has the tag %q", label, tag)
		}
	}
}

// TestSimpleReplies sends format simple from every immediate reply over
// framed stdio and HTTPS, which both offer it: the approved text and its
// fixed lists and bold lines, alone or before the selected files, under the
// parent's subject and thread links and with nothing of its body. It refuses
// a reply that only its HTML pushes over the encoded limit.
func TestSimpleReplies(t *testing.T) {
	report, chart := append([]byte("%PDF-1.4\n"), exportPayload(3000)...), append([]byte("\x89PNG\r\n\x1a\n"), exportPayload(900)...)
	// fixture serves simpleParentBody as the inline HTML section 1 of the
	// parent, which a read of it would return, before the PDF and the PNG.
	fixture := func(t *testing.T, messageID string) (*forwardFixture, []string, []string) {
		f := plainForwardFixture(t)
		encoded, ids := f.setForwardFiles(t, namedFile("application/pdf", "report.pdf", report), namedFile("image/png", "chart.png", chart))
		f.locked(func() {
			f.structure = strings.Replace(f.structure, plainStructure(forwardText), textStructure("html", "8bit", utf8Params, len(simpleParentBody)), 1)
			f.body, f.mimeFields["1.MIME"] = simpleParentBody, "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n"
		})
		f.setHeader(strings.NewReplacer("Subject: Status", "Subject: "+simpleParentSubject, replyParent, messageID).Replace(replyAllHeader))
		return f, encoded, ids
	}
	// sessions connects a framed stdio client and, through the owner's proxy,
	// an HTTPS one.
	sessions := func(t *testing.T, f *forwardFixture, p *smtpPeer) (*mcp.ClientSession, *mcp.ClientSession) {
		send := bridge.WriteGroups{bridge.WriteGroupSend}
		store := NewForwardPreviews(f.store.adapter)
		store.Submission = p.config
		target, err := url.Parse(forwardEndpoint(t, f, p.config, nil, authorizeGroupToken).URL)
		requireForwardSetup(t, err)
		proxy := httptest.NewTLSServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }})
		t.Cleanup(proxy.Close)
		return framedClient(t, Options{Mail: store.adapter, Forward: store, Writes: true, WriteGroups: &send}),
			seenClient(t, proxy, "send.test", "2026-07-28")
	}

	// An ordinary parent is linked, and one whose Message-ID Bridge would take
	// for an internal reference is not.
	for _, parent := range []struct{ name, id, link, result string }{
		{"Ordinary", replyParent, replyParent, `{"outcome":"accepted"}`},
		{"Internal", internalParent, "", `{"outcome":"accepted","threaded":false}`},
	} {
		t.Run(parent.name, func(t *testing.T) {
			f, encoded, ids := fixture(t, parent.id)
			p := newSMTPPeer(t, "", "")
			stdio, remote := sessions(t, f, p)
			f.takeLog()

			// The PNG is selected before the PDF. Both are named, or only the
			// PDF, so the PNG keeps its positional default and its MIME
			// header is not read.
			pdf, png := partName(ids[0], "report.pdf", "application/pdf"), partName(ids[1], "chart.png", "image/png")
			pdfRead := filesRead(mimeRead("2"), sectionPeek("2", len(encoded[0])))
			pdfFile := savedFile{"application/pdf", "report.pdf", report}

			sent := int32(0)
			for index, reply := range normalReplies {
				for _, tc := range []struct {
					session  *mcp.ClientSession
					metadata []map[string]any
					pngRead  []string
					png      savedFile
				}{
					{stdio, []map[string]any{pdf, png}, filesRead(mimeRead("3"), sectionPeek("3", len(encoded[1]))), savedFile{"image/png", "chart.png", chart}},
					{remote, []map[string]any{pdf}, filesRead(sectionPeek("3", len(encoded[1]))), savedFile{"application/octet-stream", "attachment-1.bin", chart}},
				} {
					properties := listedTool(t, tc.session, reply.tool).InputSchema.(map[string]any)["properties"].(map[string]any)
					if formats := properties["format"].(map[string]any)["enum"]; !reflect.DeepEqual(formats, []any{"normal", "plain", "simple"}) {
						t.Fatalf("%s offers formats %v", reply.tool, formats)
					}
					args, reads := reply.args(f.id, ids[1], ids[0]), parentRead
					args["text"], args["format"] = simpleReplyText, "simple"
					files := index >= 2
					if files {
						args["partMetadata"] = tc.metadata
						reads = slices.Concat(parentRead, tc.pngRead, pdfRead)
					}
					if text := resultText(t, callTool(t, tc.session, reply.tool, args)); text != parent.result {
						t.Fatalf("%s result = %s, want %s", reply.tool, text, parent.result)
					}
					f.requireReads(t, reply.tool, reads)
					f.locked(func() {
						if f.seen {
							t.Fatal("reading the parent or files set \\Seen")
						}
					})
					sent++
					got := <-p.deliveries
					if p.connections.Load() != sent || p.mail.Load() != sent || p.data.Load() != sent {
						t.Fatalf("%s did not send one SMTP transaction", reply.tool)
					}

					msg := reply.requireReplyHeader(t, got, "Re: "+simpleParentSubject, parent.link)
					var plain, html string
					if files {
						plain, html = leadingAlternative(t, msg)
						requireNamedDelivery(t, got, tc.png, pdfFile)
					} else {
						plain, html = alternative(t, got.message)
					}
					requireSimpleText(t, reply.tool, plain, html, simpleReplyText, simpleReplyHTML)
				}
			}
		})
	}

	// Parent content that the caller's own text repeats, quoted or not, is
	// rendered as any other caller text.
	t.Run("Repeated", func(t *testing.T) {
		f, _, ids := fixture(t, replyParent)
		p := newSMTPPeer(t, "", "")
		stdio, remote := sessions(t, f, p)
		repeated := simpleParentSubject + "\r\n" + simpleParentBody
		text := repeated + "\r\n> " + strings.ReplaceAll(repeated, "\r\n", "\r\n> ")
		const want = "<ul>\r\n<li>&lt;b&gt;Parent subject&lt;/b&gt; https://parent.test/subject</li>\r\n</ul>\r\n" +
			"&lt;h1&gt;Parent heading&lt;/h1&gt;<br>\r\n&lt;ul&gt;&lt;li&gt;Parent item&lt;/li&gt;&lt;/ul&gt;<br>\r\n" +
			"<ul>\r\n<li>Parent dash</li>\r\n</ul>\r\n<strong>Parent bold</strong><br>\r\n" +
			"&lt;a href=&#34;https://parent.test/body&#34;&gt;Parent link&lt;/a&gt;<br>\r\n&lt;script&gt;alert(&#39;parent&#39;)&lt;/script&gt;<br>\r\n" +
			"&gt; - &lt;b&gt;Parent subject&lt;/b&gt; https://parent.test/subject<br>\r\n" +
			"&gt; &lt;h1&gt;Parent heading&lt;/h1&gt;<br>\r\n&gt; &lt;ul&gt;&lt;li&gt;Parent item&lt;/li&gt;&lt;/ul&gt;<br>\r\n" +
			"&gt; - Parent dash<br>\r\n&gt; **Parent bold**<br>\r\n" +
			"&gt; &lt;a href=&#34;https://parent.test/body&#34;&gt;Parent link&lt;/a&gt;<br>\r\n&gt; &lt;script&gt;alert(&#39;parent&#39;)&lt;/script&gt;"
		for index, reply := range normalReplies {
			for _, session := range []*mcp.ClientSession{stdio, remote} {
				args := reply.args(f.id, ids[0])
				args["text"], args["format"] = text, "simple"
				requireRemoteOutcome(t, callTool(t, session, reply.tool, args), "accepted")
				got := <-p.deliveries
				msg := reply.requireReplyHeader(t, got, "Re: "+simpleParentSubject, replyParent)
				var plain, html string
				if index >= 2 {
					plain, html = leadingAlternative(t, msg)
				} else {
					plain, html = alternative(t, got.message)
				}
				requireSimpleText(t, reply.tool, plain, html, text, want)
			}
		}
	})

	// A reply to all whose roles differ from the parent's is refused after
	// the parent's header, before any file or SMTP.
	t.Run("Roles", func(t *testing.T) {
		f, _, ids := fixture(t, replyParent)
		p := newSMTPPeer(t, "", "")
		stdio, remote := sessions(t, f, p)
		f.takeLog()
		reordered := slices.Clone(replyAllCc)
		reordered[0], reordered[1] = reordered[1], reordered[0]
		swapped := slices.Clone(replyAllCc)
		swapped[0] = replyAllTo
		for _, reply := range normalReplies {
			if reply.tool != replyAllMailTool {
				continue
			}
			for _, session := range []*mcp.ClientSession{stdio, remote} {
				for _, roles := range []struct {
					to string
					cc []string
				}{
					{"source@sender.test", replyAllCc},
					{replyAllCc[0], swapped},
					{replyAllTo, reordered},
					{replyAllTo, replyAllCc[1:]},
				} {
					args := reply.args(f.id, ids[0])
					args["to"], args["cc"], args["format"] = roles.to, roles.cc, "simple"
					requireToolError(t, callTool(t, session, reply.tool, args), errInvalidArgument)
					f.requireReads(t, "mismatched roles", parentRead)
				}
			}
		}
		requireNoSMTP(t, p, "a reply to all with mismatched roles")
	})

	t.Run("Encoded", func(t *testing.T) {
		requireHTMLOversize(t, replyAttachmentsTool, "simple", replyAttachArgs)
		requireHTMLOversize(t, replyAllMailTool, "simple", replyAllPartsArgs)
	})
}
