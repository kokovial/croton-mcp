//go:build linux || darwin

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kokovial/croton-mcp/bridge"
	"golang.org/x/net/html"
)

const (
	linkNotice     = "[Formatted from HTML. Styling and images were left out; hidden text may be shown. Full link addresses are shown: apps that can read Drafts can see them, and an address can open a private page. Other links keep only their caption.]"
	linkPairNotice = "[Formatted from HTML. Styling and images were left out; hidden text may be shown. Full link addresses are shown: apps that can read Drafts can see them, and an address can open a private page. Other links keep only their caption. The separate plain-text version was not used.]"
)

// TestRichLinks saves drafts whose links stay only when the caller asks. Which
// addresses and captions qualify is tested in the bridge package.
func TestRichLinks(t *testing.T) {
	const (
		sourceHeader = "From: source@sender.test\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nSubject: News\r\nMIME-Version: 1.0\r\n"
		sourceQuote  = "\n---------- Forwarded message ----------\nFrom: source@sender.test\nDate: Thu, 01 Jan 2026 00:00:00 +0000\nSubject: News\n\n"
		address      = "https://other.test/private/a1'b2&c3"
		button       = `<div><a class="button" href="https://other.test/private/a1'b2&amp;c3" target="_blank" onclick="run()"><b>bank.test</b></a></div>`
		kept         = `<div><a href="https://other.test/private/a1&#39;b2&amp;c3"><b>bank.test</b></a> [https://other.test/private/a1&#39;b2&amp;c3]</div>`
	)
	keep := map[string]any{"keepLinks": true}

	// A button that names one site and opens another is saved over TLS with its
	// real address shown in both parts, and nothing looks that address up.
	t.Run("Button", func(t *testing.T) {
		var lookups atomic.Int32
		resolver := net.DefaultResolver
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
			lookups.Add(1)
			return nil, errors.New("no lookup expected")
		}}
		t.Cleanup(func() { net.DefaultResolver = resolver })

		var audit auditLog
		server, peer, session, sourceID := forwardMailbox(t, sourceHeader+richHTMLHeader+"\r\n"+button, audit.Auditor())
		audit.Reset()
		result := callTool(t, session, createForwardDraftTool, map[string]any{"messageId": sourceID, "to": forwardTo,
			"preserveHtml": true, "keepLinks": true, "returnId": true})
		requireForwardReceipt(t, result, 0)
		if encoded, err := json.Marshal(result); err != nil || strings.Contains(string(encoded), "other.test") {
			t.Errorf("result = %s, %v, want no address", encoded, err)
		}
		if want := strings.Replace(forwardDraftAccepted, `,"client_id":"o","client_name":""`, "", 1); audit.String() != want {
			t.Errorf("audit = %s, want %s", audit.String(), want)
		}
		appended := server.Appended()
		if len(appended) != 1 {
			t.Fatalf("%d complete APPENDs, want one", len(appended))
		}

		plain, formatted := alternative(t, appended[0])
		if want := strings.ReplaceAll(linkNotice+sourceQuote+"bank.test ["+address+"]", "\n", "\r\n"); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		if want := strings.ReplaceAll(linkNotice+sourceQuote, "\n", "<br>\r\n") + kept; formatted != want {
			t.Errorf("HTML part = %q, want %q", formatted, want)
		}
		requireNoSMTP(t, peer, "saving a draft with links")
		if lookups.Load() != 0 {
			t.Error("saving a draft with links looked up a host")
		}
	})

	// Every other anchor leaves its caption alone.
	t.Run("Remove", func(t *testing.T) {
		var body, captions, text strings.Builder
		for index, attributes := range []string{
			`href="http://link.test/trap"`,
			`href="mailto:trap@link.test"`,
			`href="javascript:trap()"`,
			`href="/trap"`,
			`href="//link.test/trap"`,
			`href="https://trap@link.test/"`,
			`href="https://link.test:443/trap"`,
			`href="https://link.test/trap?a=1"`,
			`href="https://link.test/trap#a"`,
			`href="https://link.test/trap&#9;a"`,
			"href=\"https://link.test/trap\x1ba\"",
			`href="https://link.test/trap%0Aa"`,
			`href="https://link.test/trap%C2%85a"`,
			`href="https://link.test/trap%2Fa"`,
			`href="https://link.test/trap" href="https://link.test/trap"`,
			"href=\"https://link.test/trap\" href=\"\x1b\"",
			`href="https://link.test/trap` + strings.Repeat("a", 2048) + `"`,
		} {
			fmt.Fprintf(&body, "<p><a %s>Link %d</a></p>", attributes, index)
			fmt.Fprintf(&captions, "<p>Link %d</p>", index)
			fmt.Fprintf(&text, "\r\nLink %d", index)
		}
		// base64 folds the longest address.
		server, _, session, sourceID := forwardMailbox(t, sourceHeader+"Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n"+wrappedBase64([]byte(body.String())), nil)
		requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": sourceID, "preserveHtml": true, "keepLinks": true}), "accepted", 0, 0)
		appended := server.Appended()
		if len(appended) != 1 {
			t.Fatalf("%d complete APPENDs, want one", len(appended))
		}
		plain, formatted := alternative(t, appended[0])
		if want := strings.ReplaceAll(linkNotice+sourceQuote, "\n", "\r\n") + strings.TrimPrefix(text.String(), "\r\n"); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		if want := strings.ReplaceAll(linkNotice+sourceQuote, "\n", "<br>\r\n") + captions.String(); formatted != want {
			t.Errorf("HTML part = %q, want %q", formatted, want)
		}
	})

	// A client that reads Drafts sees the path only in the draft saved with
	// keepLinks. The source also has a plain version, which the notice names.
	t.Run("Readback", func(t *testing.T) {
		_, _, session, sourceID := forwardMailbox(t, sourceHeader+"Content-Type: multipart/alternative; boundary=pair\r\n\r\n"+
			"--pair\r\n"+plainMIME+"\r\nNo plain\r\n--pair\r\n"+richHTMLHeader+"\r\n"+button+"\r\n--pair--\r\n", nil)
		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			{map[string]any{}, richPairNotice + sourceQuote + "bank.test"},
			{map[string]any{"keepLinks": true}, linkPairNotice + sourceQuote + "bank.test [" + address + "]"},
		} {
			tc.args["messageId"], tc.args["preserveHtml"], tc.args["returnId"] = sourceID, true, true
			id := requireForwardReceipt(t, callTool(t, session, createForwardDraftTool, tc.args), 0)
			var message getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": id}, &message)
			if got := strings.TrimSpace(strings.ReplaceAll(message.Text, "\r\n", "\n")); message.Mailbox != "Entwürfe" || got != tc.want {
				t.Errorf("%v: reopened draft in %s = %q, want %q", tc.args, message.Mailbox, got, tc.want)
			}
		}
	})

	// keepLinks needs preserveHtml beside it in the same call, every time.
	t.Run("OptIn", func(t *testing.T) {
		f, session := richFixture(t)
		serveHTML(f, button)
		for _, args := range []map[string]any{
			{"keepLinks": true},
			{"keepLinks": true, "preserveHtml": false},
			{"keepLinks": true, "convertHtml": true},
			{"keepLinks": nil, "preserveHtml": true},
			{"keepLinks": "true", "preserveHtml": true},
			{"keepLinks": 1, "preserveHtml": true},
			{"KeepLinks": true, "preserveHtml": true},
		} {
			args["messageId"] = f.id
			requireToolError(t, callTool(t, session, createForwardDraftTool, args), errInvalidArgument)
		}
		f.requireNoBridge(t, "an invalid keepLinks")

		requireForwardOutcome(t, saveFormatted(t, f, session, keep), "accepted", 0, 0)
		f.requirePartsAppend(t, wholeHTMLRead(button))
		requireForwardOutcome(t, saveFormatted(t, f, session, nil), "accepted", 0, 0)
		literal, _ := f.requirePartsAppend(t, wholeHTMLRead(button))
		plain, formatted := alternative(t, literal)
		if want := strings.ReplaceAll(richNotice+"\n"+forwardQuote("bank.test"), "\n", "\r\n"); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		if want := strings.ReplaceAll(html.EscapeString(richNotice+"\n"+forwardQuote("")), "\n", "<br>\r\n") + "<div><b>bank.test</b></div>"; formatted != want {
			t.Errorf("HTML part = %q, want %q", formatted, want)
		}
	})

	// Each message fits without its address, which alone takes one part over
	// its limit.
	t.Run("Bounds", func(t *testing.T) {
		f, session := richFixture(t)
		link := `<p><a href="https://link.test/` + strings.Repeat("a", 900) + `">Pay</a></p>` + "\r\n"
		quote := len(richNotice + "\n" + forwardQuote(""))
		// A full line of text is 500 bytes, and one of markup is rebuilt as 702.
		text := strings.Repeat(strings.Repeat("a", 498)+"\r\n", (maxSendTextBytes-quote-100)/499)
		markup := strings.Repeat(strings.Repeat("<p>", 100)+"\r\n", (bridge.MaxForwardMIMEBytes-quote-200)/702)
		for name, body := range map[string]string{"plain part": link + text, "HTML": link + markup} {
			t.Run(name, func(t *testing.T) {
				serveHTML(f, body)
				requireForwardOutcome(t, saveFormatted(t, f, session, nil), "accepted", 0, 0)
				f.requirePartsAppend(t, wholeHTMLRead(body))
				requireToolError(t, saveFormatted(t, f, session, keep), errBoundsExceeded)
				f.requireNoAppend(t, wholeHTMLRead(body))
			})
		}
	})
}
