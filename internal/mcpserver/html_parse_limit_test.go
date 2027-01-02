//go:build linux || darwin

package mcpserver

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/testkit"
)

func TestHTMLParseLimit(t *testing.T) {
	var source strings.Builder
	source.WriteString("From: source@sender.test\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nSubject: Heavy\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 7bit\r\n\r\n")
	header := source.Len()
	source.WriteString(`<p><a href="https://sender.test/">Pay</a></p><p>`)
	for i := range 200 {
		fmt.Fprintf(&source, "<font size=\"%d\">\r\n", i)
	}
	source.WriteString("</p>" + strings.Repeat(strings.Repeat("<p>x", 100)+"\r\n", 300))
	size := source.Len() - header
	if size > 128<<10 {
		t.Fatalf("setup: %d bytes of HTML", size)
	}

	bounded := func(t *testing.T, call func()) {
		t.Helper()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		call()
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 256<<20 {
			t.Errorf("allocated %d bytes", allocated)
		}
	}
	// read checks the message as get_message and get_messages return it.
	read := func(t *testing.T, bounds bridge.BoundsPatch, statuses ...string) {
		t.Helper()
		_, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", Messages: []testkit.MessageSeed{{Body: source.String()}}},
		}}}, bounds)
		session := connectTestClient(t, Options{Mail: adapter})
		var found wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &found)
		if len(found.Results) != 1 {
			t.Fatal("expected the one synthetic source")
		}
		id := found.Results[0].ID

		var message getMessageResult
		var selected getMessagesResult
		bounded(t, func() {
			callJSON(t, session, "get_message", map[string]any{"messageId": id, "includeLinks": true}, &message)
		})
		bounded(t, func() {
			callJSON(t, session, getMessagesTool, map[string]any{"messageIds": []string{id}, "includeLinks": true}, &selected)
		})
		if len(selected.Results) != 1 || selected.Results[0].Message == nil {
			t.Fatalf("get_messages = %+v, want the message", selected)
		}
		for _, got := range []getMessageResult{message, *selected.Results[0].Message} {
			if got.Headers.Subject != "Heavy" || got.Headers.From != "source@sender.test" || got.TextSource != "html" || got.Text != "" ||
				!got.Truncated || got.Truncation != (messageTruncation{Text: true}) || len(got.Links) != 0 || !slices.Contains(statuses, got.LinkStatus) {
				t.Errorf("message = %+v, %d bytes of text", got.Headers, len(got.Text))
				t.Errorf("truncation = %+v, links = %v %s", got.Truncation, got.Links, got.LinkStatus)
			}
		}
	}

	t.Run("Read", func(t *testing.T) {
		read(t, bridge.BoundsPatch{}, "unavailable")
	})

	t.Run("CutLinks", func(t *testing.T) {
		read(t, bridge.BoundsPatch{MaxBodyBytes: bridge.Int(size / 2)}, "unavailable", "partial")
	})

	t.Run("Convert", func(t *testing.T) {
		server, _, session, id := forwardMailbox(t, source.String())
		bounded(t, func() {
			requireToolError(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": id, "convertHtml": true}), errBoundsExceeded)
		})
		for _, recorded := range server.Commands() {
			if testkit.ParseTranscriptCommand(recorded).Verb == "APPEND" {
				t.Fatal("a refused conversion reached APPEND")
			}
		}
	})
}
