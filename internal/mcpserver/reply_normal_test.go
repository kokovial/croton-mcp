//go:build linux || darwin

package mcpserver

import (
	"mime"
	"net/http/httptest"
	"net/http/httputil"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// normalReplyText holds Unicode, Markdown markers, a quote marker, active
// HTML and both line ends. normalReplyHTML is its escaped literal HTML.
const (
	normalReplyText = "Grüße, Zoë ✓\n\nSecond line with **stars** and <img src=\"https://remote.test/x.png\" onerror=alert(1)>\r\n" +
		"> quoted & <a href=\"https://remote.test/\">link</a><script>alert(1)</script>\n- Last"
	normalReplyHTML = "Grüße, Zoë ✓<br>\r\n<br>\r\nSecond line with **stars** and &lt;img src=&#34;https://remote.test/x.png&#34; onerror=alert(1)&gt;<br>\r\n" +
		"&gt; quoted &amp; &lt;a href=&#34;https://remote.test/&#34;&gt;link&lt;/a&gt;&lt;script&gt;alert(1)&lt;/script&gt;<br>\r\n- Last"
)

// normalReply is one immediate reply tool with the approved recipients it
// sends to and shows.
type normalReply struct {
	tool string
	// args returns the approved arguments for the parent id and parts.
	args    func(id string, partIDs ...string) map[string]any
	to      string
	cc, bcc []string
}

var (
	replyCc, replyBcc = []string{"second@copy.test"}, []string{"one@blind.test"}
	normalReplies     = []normalReply{
		{replyMailTool, func(id string, _ ...string) map[string]any {
			return map[string]any{"messageId": id, "to": forwardTo, "cc": replyCc, "bcc": replyBcc, "text": normalReplyText}
		}, forwardTo, replyCc, replyBcc},
		{replyAllMailTool, func(id string, _ ...string) map[string]any {
			return map[string]any{"messageId": id, "to": replyAllTo, "cc": replyAllCc, "text": normalReplyText}
		}, replyAllTo, replyAllCc, nil},
		{replyAttachmentsTool, func(id string, partIDs ...string) map[string]any {
			return map[string]any{"messageId": id, "to": forwardTo, "cc": replyCc, "bcc": replyBcc, "text": normalReplyText, "partIds": partIDs}
		}, forwardTo, replyCc, replyBcc},
		{replyAllMailTool, func(id string, partIDs ...string) map[string]any {
			return map[string]any{"messageId": id, "to": replyAllTo, "cc": replyAllCc, "text": normalReplyText, "partIds": partIDs}
		}, replyAllTo, replyAllCc, nil},
	}
)

// requireReplyHeader requires got to be sent from the login to exactly the
// reply's To, Cc then Bcc, with a header of the login, To, Cc, the reply
// subject wantSubject, link as the one thread link in each header, or neither
// header when link is empty, and no Bcc or Reply-To. It returns the message
// with its body unread.
func (reply normalReply) requireReplyHeader(t *testing.T, got smtpDelivery, wantSubject, link string) *mail.Message {
	t.Helper()
	if got.from != "MAIL FROM:<"+forwardLogin+">\r\n" || got.to != rcptLines(slices.Concat([]string{reply.to}, reply.cc, reply.bcc)...) {
		t.Fatalf("%s SMTP envelope = %q, %q, want the login and To, Cc then Bcc in order", reply.tool, got.from, got.to)
	}
	msg, err := mail.ReadMessage(strings.NewReader(got.message))
	requireForwardSetup(t, err)
	visible, err := msg.Header.AddressList("Cc")
	requireForwardSetup(t, err)
	var cc []string
	for _, address := range visible {
		cc = append(cc, address.Address)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	requireForwardSetup(t, err)
	var links []string
	if link != "" {
		links = []string{link}
	}
	_, bcc := msg.Header["Bcc"]
	if msg.Header.Get("From") != forwardLogin || msg.Header.Get("To") != reply.to || !slices.Equal(cc, reply.cc) || subject != wantSubject ||
		!slices.Equal(msg.Header["In-Reply-To"], links) || !slices.Equal(msg.Header["References"], links) ||
		bcc || msg.Header.Get("Reply-To") != "" || strings.Contains(got.message, "blind.test") || strings.Contains(got.message, "hidden@") {
		t.Fatalf("%s MIME header differs from the approved sender, recipients, subject and thread links, or reveals a Bcc", reply.tool)
	}
	return msg
}

// requireReplyText requires plain to be text with CRLF line ends and html to
// be exactly wantHTML.
func requireReplyText(t *testing.T, label, plain, html, text, wantHTML string) {
	t.Helper()
	if want := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n"); plain != want || html != wantHTML {
		t.Fatalf("%s sent %q and %q, want %q and %q", label, plain, html, want, wantHTML)
	}
}

// replySessions connects a framed stdio client and, through the owner's
// proxy, an HTTPS one, each granted mail.send.
func replySessions(t *testing.T, f *forwardFixture, p *smtpPeer) (stdio, remote *mcp.ClientSession) {
	t.Helper()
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

// replySelection is the approved names of a selection, its reads after the
// parent's and the files it sends.
type replySelection struct {
	metadata []map[string]any
	reads    []string
	files    []savedFile
}

// setReplyFiles serves a PDF then a PNG as the parent's files and returns
// their part IDs, PNG first. Both are named, or only the PDF, so the PNG
// keeps its positional default and its MIME header is not read.
func (f *forwardFixture) setReplyFiles(t *testing.T) (ids []string, named, positional replySelection) {
	t.Helper()
	report, chart := append([]byte("%PDF-1.4\n"), exportPayload(3000)...), append([]byte("\x89PNG\r\n\x1a\n"), exportPayload(900)...)
	encoded, ids := f.setForwardFiles(t, namedFile("application/pdf", "report.pdf", report), namedFile("image/png", "chart.png", chart))
	pdf, png := partName(ids[0], "report.pdf", "application/pdf"), partName(ids[1], "chart.png", "image/png")
	pdfRead, pngPeek := filesRead(mimeRead("2"), sectionPeek("2", len(encoded[0]))), sectionPeek("3", len(encoded[1]))
	pdfFile := savedFile{"application/pdf", "report.pdf", report}
	return []string{ids[1], ids[0]},
		replySelection{[]map[string]any{pdf, png}, slices.Concat(filesRead(mimeRead("3"), pngPeek), pdfRead), []savedFile{{"image/png", "chart.png", chart}, pdfFile}},
		replySelection{[]map[string]any{pdf}, slices.Concat(filesRead(pngPeek), pdfRead), []savedFile{{"application/octet-stream", "attachment-1.bin", chart}, pdfFile}}
}

// TestNormalReplies sends an omitted or normal format from every immediate
// reply over both transports: the parent supplies only the subject and
// thread links, and the approved text goes with its escaped literal HTML
// alternative, alone or before the selected files under their approved
// names or positional defaults. Any format but normal, plain or simple, and
// any selection error, is refused before Bridge.
func TestNormalReplies(t *testing.T) {
	// Without files, the reply is one multipart/alternative, and only the
	// parent's root header is read, so nothing of its body can be quoted.
	t.Run("Text", func(t *testing.T) {
		f := plainForwardFixture(t)
		f.setHeader(replyAllHeader)
		p := newSMTPPeer(t, "", "")
		stdio, remote := replySessions(t, f, p)
		f.takeLog()

		sent := int32(0)
		for _, reply := range normalReplies[:2] {
			for _, session := range []*mcp.ClientSession{stdio, remote} {
				for _, format := range []any{nil, "normal"} {
					args := reply.args(f.id)
					if format != nil {
						args["format"] = format
					}
					requireRemoteOutcome(t, callTool(t, session, reply.tool, args), "accepted")
					f.requireReads(t, reply.tool, parentRead)
					sent++
					got := <-p.deliveries
					if p.connections.Load() != sent || p.mail.Load() != sent || p.data.Load() != sent {
						t.Fatalf("%s format %v did not send one SMTP transaction", reply.tool, format)
					}
					reply.requireReplyHeader(t, got, "Re: Status", replyParent)
					plain, html := alternative(t, got.message)
					requireReplyText(t, reply.tool, plain, html, normalReplyText, normalReplyHTML)
				}
			}
		}
	})

	// With files, the alternative is the first part of the mixed message,
	// under its own boundary, followed by the PNG then the PDF selected in
	// that order, each read by PEEK after the parent, a named one checked
	// first.
	t.Run("Files", func(t *testing.T) {
		f := plainForwardFixture(t)
		ids, named, positional := f.setReplyFiles(t)
		f.setHeader(replyAllHeader)
		p := newSMTPPeer(t, "", "")
		stdio, remote := replySessions(t, f, p)
		f.takeLog()

		sent := int32(0)
		for _, reply := range normalReplies[2:] {
			for _, tc := range []struct {
				session *mcp.ClientSession
				format  any
				files   replySelection
			}{
				{stdio, nil, named},
				{stdio, "normal", positional},
				{remote, nil, positional},
				{remote, "normal", named},
			} {
				args := reply.args(f.id, ids...)
				args["partMetadata"] = tc.files.metadata
				if tc.format != nil {
					args["format"] = tc.format
				}
				requireRemoteOutcome(t, callTool(t, tc.session, reply.tool, args), "accepted")
				f.requireReads(t, reply.tool, slices.Concat(parentRead, tc.files.reads))
				f.locked(func() {
					if f.seen {
						t.Fatal("reading the parent or files set \\Seen")
					}
				})
				sent++
				got := <-p.deliveries
				if p.connections.Load() != sent || p.mail.Load() != sent || p.data.Load() != sent {
					t.Fatalf("%s format %v did not send one SMTP transaction", reply.tool, tc.format)
				}
				msg := reply.requireReplyHeader(t, got, "Re: Status", replyParent)
				plain, html := leadingAlternative(t, msg)
				requireReplyText(t, reply.tool, plain, html, normalReplyText, normalReplyHTML)
				requireNamedDelivery(t, got, tc.files.files...)
			}
		}
	})

	// Any format but normal, plain or simple, a field under another case, an
	// empty selection and names without a selection, a Bcc on a reply to
	// all, and an envelope the parent does not project are refused before
	// SMTP; all but the envelope before Bridge.
	t.Run("Refuse", func(t *testing.T) {
		f := plainForwardFixture(t)
		f.setParts(exportPayload(100))
		ids := f.partIDs(t)
		f.setHeader(replyAllHeader)
		p := newSMTPPeer(t, "", "")
		_, session := replySessions(t, f, p)
		f.takeLog()

		for _, reply := range normalReplies {
			with := func(change func(map[string]any)) map[string]any {
				args := reply.args(f.id, ids[0])
				change(args)
				return args
			}
			cases := []map[string]any{
				with(func(args map[string]any) { args["Format"] = "plain" }),
				with(func(args map[string]any) { args["Text"] = args["text"]; delete(args, "text") }),
				with(func(args map[string]any) { args["partIds"] = []string{} }),
				with(func(args map[string]any) {
					args["partMetadata"] = []map[string]any{partName(ids[0], "report.pdf", "application/pdf")}
					delete(args, "partIds")
				}),
			}
			for _, format := range []any{"Plain", "Simple", nil, "html", "", "NORMAL", 1, true, []string{"normal"}} {
				cases = append(cases, with(func(args map[string]any) { args["format"] = format }))
			}
			if reply.tool == replyAllMailTool {
				cases = append(cases, with(func(args map[string]any) { args["bcc"] = []string{"hidden@blind.test"} }))
			}
			for _, args := range cases {
				requireToolError(t, callTool(t, session, reply.tool, args), errInvalidArgument)
			}
			f.requireNoBridgeCommands(t, reply.tool+" refused input")

			if reply.tool == replyAllMailTool {
				for _, format := range []any{nil, "normal"} {
					args := with(func(args map[string]any) { args["to"] = "source@sender.test" })
					if format != nil {
						args["format"] = format
					}
					requireToolError(t, callTool(t, session, reply.tool, args), errInvalidArgument)
					f.requireReads(t, "a mismatched envelope", parentRead)
				}
			}
		}
		requireNoSMTP(t, p, "a refused reply")
	})
}
