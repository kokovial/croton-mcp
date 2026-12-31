package mcpserver

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wevial/croton-mcp/internal/testkit"
)

func TestSearchTextAndRecipients(t *testing.T) {
	t.Parallel()

	// An invoice or receipt addressed or copied to Dana comes back once,
	// newest first, through one SEARCH whose two disjunctions are separate
	// top-level keys. A mention in the body alone does not match.
	t.Run("VisibleRecipient", func(t *testing.T) {
		t.Parallel()

		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7202}
		for index, seed := range []struct{ to, cc, subject string }{
			{"dana@croton.test", "carol@croton.test", "Receipt"},
			{"bob@croton.test", "Dana <dana@croton.test>", "Invoice"},
			{"bob@croton.test", "carol@croton.test", "Invoice"},
			{"dana@croton.test", "carol@croton.test", "Shipping notice"},
			{"dana@croton.test", "bob@croton.test, dana@croton.test", "Invoice and receipt"},
		} {
			inbox.Messages = append(inbox.Messages, testkit.MessageSeed{UID: uint32(index + 1), Body: fmt.Sprintf("From: alice@croton.test\r\nTo: %s\r\nCc: %s\r\nSubject: %s\r\n\r\nSynthetic invoice for dana@croton.test.\r\n", seed.to, seed.cc, seed.subject)})
		}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
		session := connectTestClient(t, Options{Mail: adapter})

		page := searchPage(t, session, map[string]any{"mailbox": "INBOX", "subjectAny": []string{"invoice", "receipt"}, "toOrCc": "dana@"})
		if got := resultUIDs(page); !slices.Equal(got, []uint32{5, 2, 1}) || page.Truncated {
			t.Fatalf("UIDs %v (truncated %v), want [5 2 1]", got, page.Truncated)
		}
		searches := uidSearches(requireWire(t, server, 0, false))
		if want := `UID 1:5 OR (SUBJECT "INVOICE") (SUBJECT "RECEIPT") OR (TO "DANA@") (CC "DANA@")`; len(searches) != 1 || strings.Join(searches[0][3:], " ") != want {
			t.Fatalf("searched %q, want %q", searches, want)
		}
	})

	inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7201}
	for uid := uint32(101); uid <= 103; uid++ {
		inbox.Messages = append(inbox.Messages, testkit.MessageSeed{UID: uid, Body: fmt.Sprintf("From: alice@croton.test\r\nTo: bob@croton.test\r\nCc: carol@croton.test\r\nSubject: Synthetic %d\r\n\r\nQuarterly budget %d.\r\n", uid, uid)})
	}
	server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
	session := connectTestClient(t, Options{Mail: adapter})

	// Empty, over-long and non-string terms fail before any IMAP command. The
	// bound is 1024 bytes, so 1025 bytes or 513 two-byte runes are over it.
	before := len(server.Commands())
	for _, field := range []string{"text", "to", "cc", "toOrCc"} {
		for _, value := range []any{"", strings.Repeat("s", 1025), strings.Repeat("é", 513), 7, true, []string{"budget"}, map[string]any{}} {
			requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", field: value}), errInvalidArgument)
		}
	}
	// So do a blank or misspelled toOrCc, and one beside to or cc.
	for _, arguments := range []map[string]any{{"toOrCc": " \t"}, {"ToOrCc": "bob"}, {"toOrCc": "bob", "to": "bob"}, {"toOrCc": "bob", "cc": "carol"}} {
		arguments["mailbox"] = "INBOX"
		requireToolError(t, callTool(t, session, "search_mail", arguments), errInvalidArgument)
	}
	if commands := server.Commands()[before:]; len(commands) != 0 {
		t.Fatalf("rejected terms reached the wire: %+v", commands)
	}

	// A term of exactly 1024 bytes is searched.
	for _, field := range []string{"text", "to", "cc", "toOrCc"} {
		var page wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", field: strings.Repeat("s", 1024)}, &page)
		if len(page.Results) != 0 || page.Truncated {
			t.Fatalf("%s 1024-byte term = %+v", field, page)
		}
	}

	// A cursor is bound to each term's presence and value.
	for _, tc := range []struct{ field, value, other string }{
		{"text", "budget", "quarterly"},
		{"to", "bob", "bob@croton"},
		{"cc", "carol", "carol@croton"},
		{"toOrCc", "bob", "bob@croton"},
	} {
		var first wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 1, tc.field: tc.value}, &first)
		if len(first.Results) != 1 || first.Results[0].UID != 103 || first.NextCursor == "" {
			t.Fatalf("%s first page = %+v", tc.field, first)
		}
		var second wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 1, tc.field: tc.value, "cursor": first.NextCursor}, &second)
		if len(second.Results) != 1 || second.Results[0].UID != 102 {
			t.Fatalf("%s second page = %+v", tc.field, second)
		}

		before := len(server.Commands())
		for _, arguments := range []map[string]any{
			{"mailbox": "INBOX", tc.field: tc.other, "cursor": first.NextCursor},
			{"mailbox": "INBOX", "cursor": first.NextCursor},
		} {
			requireToolError(t, callTool(t, session, "search_mail", arguments), errInvalidArgument)
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("%s: rejected cursors reached the wire: %+v", tc.field, commands)
		}
	}
	requireWire(t, server, 0, false)
}
