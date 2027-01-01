package mcpserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/wevial/croton-mcp/internal/testkit"
)

func TestSearchTextAndRecipients(t *testing.T) {
	t.Parallel()

	// An invoice or receipt addressed or copied to Dana comes back once,
	// newest first, through one SEARCH in each of two windows, whose two
	// disjunctions are separate top-level keys. A mention in the body alone
	// does not match, and to with cc still needs both headers.
	t.Run("VisibleRecipient", func(t *testing.T) {
		t.Parallel()

		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7202}
		for _, seed := range []struct {
			uid                   uint32
			to, cc, subject, body string
		}{
			{10, "dana@croton.test", "carol@croton.test", "Receipt 10", "Synthetic body."},
			{20, "bob@croton.test", "Dana <dana@croton.test>", "Invoice 20", "Synthetic body."},
			{30, "bob@croton.test", "carol@croton.test", "Invoice 30", "Synthetic note for dana@croton.test."},
			{20030, "dana@croton.test", "carol@croton.test", "Shipping notice", "Synthetic invoice."},
			{20040, "dana@croton.test", "bob@croton.test, dana@croton.test", "Invoice and receipt", "Synthetic body."},
		} {
			inbox.Messages = append(inbox.Messages, testkit.MessageSeed{UID: seed.uid, Body: fmt.Sprintf("From: alice@croton.test\r\nTo: %s\r\nCc: %s\r\nSubject: %s\r\n\r\n%s\r\n", seed.to, seed.cc, seed.subject, seed.body)})
		}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
		session := connectTestClient(t, Options{Mail: adapter})

		for _, test := range []struct {
			filters map[string]any
			keys    string
			want    []uint32
		}{
			{map[string]any{"subjectAny": []string{"invoice", "receipt"}, "toOrCc": "dana@"}, ` OR (SUBJECT "INVOICE") (SUBJECT "RECEIPT") OR (TO "DANA@") (CC "DANA@")`, []uint32{20040, 20, 10}},
			{map[string]any{"to": "dana@", "cc": "dana@"}, ` TO "DANA@" CC "DANA@"`, []uint32{20040}},
		} {
			test.filters["mailbox"] = "INBOX"
			before := len(server.Commands())
			page := searchPage(t, session, test.filters)
			if got := resultUIDs(page); !slices.Equal(got, test.want) || page.Truncated {
				t.Fatalf("%v = UIDs %v (truncated %v), want %v", test.filters, got, page.Truncated, test.want)
			}
			var searches []string
			for _, fields := range uidSearches(requireWire(t, server, before, false)) {
				searches = append(searches, strings.Join(fields[3:], " "))
			}
			if want := []string{"UID 9291:20040" + test.keys, "UID 1:9290" + test.keys}; !slices.Equal(searches, want) {
				t.Fatalf("searched %q, want %q", searches, want)
			}
		}
	})

	// Both tools drop UID 2 though sender matches it, so it takes no place on a
	// page, and a cursor is bound to the exclusion.
	t.Run("ExcludeSender", func(t *testing.T) {
		t.Parallel()

		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7203}
		for index, from := range []string{"orders@shop.test", "Noise <orders@shop.test>", "orders@shop.test"} {
			inbox.Messages = append(inbox.Messages, testkit.MessageSeed{UID: uint32(index + 1), Body: "From: " + from + "\r\nTo: noise@croton.test\r\nSubject: Receipt\r\n\r\nSynthetic body.\r\n"})
		}
		sparse := testkit.MailboxSeed{Name: "Sparse", UIDValidity: 7204, Messages: []testkit.MessageSeed{{UID: 7550, Body: selectedBody("Receipt", "Synthetic")}}}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox, sparse}}})
		session := connectTestClient(t, Options{Mail: adapter})
		mailboxes := []string{"INBOX"}

		first := searchPage(t, session, map[string]any{"mailbox": "INBOX", "sender": "shop", "excludeSender": "noise", "limit": 1})
		rest := searchPage(t, session, map[string]any{"mailbox": "INBOX", "sender": "shop", "excludeSender": "noise", "limit": 2, "cursor": first.NextCursor})
		started := searchFolders(t, session, map[string]any{"mailboxes": mailboxes, "sender": "shop", "excludeSender": "noise", "limitPerFolder": 1}).Folders[0]
		cursors := []map[string]string{folderCursor("INBOX", started.NextCursor)}
		resumed := searchFolders(t, session, map[string]any{"mailboxes": mailboxes, "sender": "shop", "excludeSender": "noise", "limitPerFolder": 2, "cursors": cursors}).Folders[0]
		if got := fmt.Sprint(resultUIDs(first), resultUIDs(rest), folderUIDs(started), folderUIDs(resumed)); got != "[3] [1] [3] [1]" || rest.NextCursor != "" || resumed.NextCursor != "" {
			t.Fatalf("pages = %s, last cursors %q and %q", got, rest.NextCursor, resumed.NextCursor)
		}

		for _, filters := range []map[string]any{{}, {"excludeSender": "bob"}, {"toOrCc": "noise"}} {
			filters["sender"] = "shop"
			mail, folders := maps.Clone(filters), maps.Clone(filters)
			mail["mailbox"], mail["cursor"] = "INBOX", first.NextCursor
			folders["mailboxes"], folders["cursors"] = mailboxes, cursors
			requireToolError(t, callTool(t, session, "search_mail", mail), errInvalidArgument)
			requireToolError(t, callTool(t, session, searchFoldersTool, folders), errInvalidArgument)
		}

		// The exclusion alone keeps a folder search to eight narrow windows.
		before := len(server.Commands())
		searchFolders(t, session, map[string]any{"mailboxes": []string{"Sparse"}, "excludeSender": "noise"})
		if ranges := searchRanges(server, before)["Sparse"]; len(ranges) != 8 || ranges[0] != "6939:7550" {
			t.Fatalf("the exclusion alone searched %v, want eight 612-UID windows", ranges)
		}
	})

	// Both tools publish one excludeSender schema, take a 255-byte term and
	// refuse any other shape or spelling before Bridge.
	t.Run("ExcludeInput", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("n", 255-len("@croton.test")) + "@croton.test"
		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7205, Messages: []testkit.MessageSeed{
			{UID: 1, Body: "From: " + longest + "\r\nSubject: Receipt\r\n\r\nSynthetic body.\r\n"}, {UID: 2, Body: selectedBody("Receipt", "Synthetic")},
		}}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
		session := connectTestClient(t, Options{Mail: adapter})
		for tool, selection := range map[string]string{"search_mail": `"mailbox":"INBOX"`, searchFoldersTool: `"mailboxes":["INBOX"]`} {
			properties := listedTool(t, session, tool).InputSchema.(map[string]any)["properties"].(map[string]any)
			schema, err := json.Marshal(properties["excludeSender"])
			if want := `{"maxLength":255,"minLength":1,"type":"string","x-maxBytes":255}`; err != nil || string(schema) != want {
				t.Fatalf("%s excludeSender schema = %s (%v), want %s", tool, schema, err, want)
			}

			accepted := callTool(t, session, tool, json.RawMessage(`{`+selection+`,"excludeSender":"`+longest+`"}`))
			if text := resultText(t, accepted); accepted.IsError || strings.Contains(text, `"uid":1,`) || !strings.Contains(text, `"uid":2,`) {
				t.Fatalf("%s with a 255-byte term = %s", tool, text)
			}

			before := len(server.Commands())
			for _, filters := range []string{
				`"excludeSender":null`, `"excludeSender":" \t"`, `"excludeSender":7`, `"excludeSender":"n` + longest + `"`,
				`"ExcludeSender":"noise"`, `"excludeSender":"noise","UnreadOnly":true`,
			} {
				requireToolError(t, callTool(t, session, tool, json.RawMessage(`{`+selection+`,`+filters+`}`)), errInvalidArgument)
			}
			if commands := server.Commands()[before:]; len(commands) != 0 {
				t.Fatalf("%s sent %+v for a refused excludeSender", tool, commands)
			}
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
	for _, field := range []string{"text", "to", "cc"} {
		for _, value := range []any{"", strings.Repeat("s", 1025), strings.Repeat("é", 513), 7, true, []string{"budget"}, map[string]any{}} {
			requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", field: value}), errInvalidArgument)
		}
	}
	if commands := server.Commands()[before:]; len(commands) != 0 {
		t.Fatalf("rejected terms reached the wire: %+v", commands)
	}

	// A term of exactly 1024 bytes is searched.
	for _, field := range []string{"text", "to", "cc"} {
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
