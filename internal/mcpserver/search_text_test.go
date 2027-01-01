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

// excludeMailbox holds one receipt each from shop, noise and shop at UIDs 1
// to 3. The first names noise in its body alone.
func excludeMailbox(name string, uidValidity uint32) testkit.MailboxSeed {
	seed := testkit.MailboxSeed{Name: name, UIDValidity: uidValidity}
	for index, message := range []struct{ from, body string }{
		{"orders@shop.test", "Synthetic note for noise@croton.test."},
		{"noise@croton.test", "Synthetic body."},
		{"orders@shop.test", "Synthetic body."},
	} {
		seed.Messages = append(seed.Messages, testkit.MessageSeed{UID: uint32(index + 1), Body: fmt.Sprintf("From: %s\r\nTo: bob@croton.test\r\nSubject: Receipt\r\n\r\n%s\r\n", message.from, message.body)})
	}
	return seed
}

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

	// Both tools drop one sender through a NOT FROM key in each window's one
	// SEARCH, beside every other filter and over any sender term it overlaps.
	t.Run("ExcludeSender", func(t *testing.T) {
		t.Parallel()

		// Only UID 1 of Mixed passes every filter of the intersection below.
		mixed := testkit.MailboxSeed{Name: "Mixed", UIDValidity: 7205}
		for index, seed := range []struct {
			from, to, subject string
			flags             []string
		}{
			{"orders@shop.test", "noise@croton.test", "Receipt", []string{`\Seen`}},
			{"Noise <orders@shop.test>", "noise@croton.test", "Receipt", []string{`\Seen`}},
			{"orders@other.test", "noise@croton.test", "Receipt", []string{`\Seen`}},
			{"orders@shop.test", "noise@croton.test", "Newsletter", []string{`\Seen`}},
			{"orders@shop.test", "bob@croton.test", "Receipt", []string{`\Seen`}},
			{"orders@shop.test", "noise@croton.test", "Receipt", nil},
		} {
			mixed.Messages = append(mixed.Messages, testkit.MessageSeed{UID: uint32(index + 1), Flags: seed.flags, Body: fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\n\r\nSynthetic body.\r\n", seed.from, seed.to, seed.subject)})
		}
		sparse := testkit.MailboxSeed{Name: "Sparse", UIDValidity: 7206, Messages: []testkit.MessageSeed{{UID: 7550, Body: selectedBody("Receipt", "Synthetic")}}}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{excludeMailbox("INBOX", 7203), excludeMailbox("Archive", 7204), mixed, sparse}}})
		session := connectTestClient(t, Options{Mail: adapter})

		for _, test := range []struct {
			mailboxes []string
			filters   map[string]any
			search    string
			want      []uint32
		}{
			{[]string{"INBOX", "Archive"}, map[string]any{"excludeSender": "noise"}, `UID 1:3 NOT (FROM "NOISE")`, []uint32{3, 1}},
			{[]string{"INBOX", "Archive"}, map[string]any{"subject": "receipt", "excludeSender": "noise"}, `UID 1:3 SUBJECT "RECEIPT" NOT (FROM "NOISE")`, []uint32{3, 1}},
			{[]string{"INBOX"}, map[string]any{"sender": "test", "excludeSender": "shop.test"}, `UID 1:3 FROM "TEST" NOT (FROM "SHOP.TEST")`, []uint32{2}},
			{[]string{"INBOX"}, map[string]any{"sender": "noise", "excludeSender": "noise"}, `UID 1:3 FROM "NOISE" NOT (FROM "NOISE")`, []uint32{}},
			{
				[]string{"Mixed"},
				map[string]any{"senderAny": []string{"shop.test", "noise"}, "excludeSubject": "newsletter", "excludeSender": "noise", "toOrCc": "noise", "seenOnly": true},
				`UID 1:6 SEEN NOT (SUBJECT "NEWSLETTER") NOT (FROM "NOISE") OR (FROM "SHOP.TEST") (FROM "NOISE") OR (TO "NOISE") (CC "NOISE")`,
				[]uint32{1},
			},
		} {
			requireSearches := func(tool string, before, count int) {
				t.Helper()
				var searches []string
				for _, fields := range uidSearches(requireWire(t, server, before, false)) {
					searches = append(searches, strings.Join(fields[3:], " "))
				}
				if want := slices.Repeat([]string{test.search}, count); !slices.Equal(searches, want) {
					t.Fatalf("%s %v searched %q, want %q", tool, test.filters, searches, want)
				}
			}
			for _, mailbox := range test.mailboxes {
				arguments := maps.Clone(test.filters)
				arguments["mailbox"] = mailbox
				before := len(server.Commands())
				page := searchPage(t, session, arguments)
				if got := resultUIDs(page); !slices.Equal(got, test.want) || page.Truncated {
					t.Fatalf("search_mail %v = UIDs %v (truncated %v), want %v", arguments, got, page.Truncated, test.want)
				}
				requireSearches("search_mail", before, 1)
			}
			arguments := maps.Clone(test.filters)
			arguments["mailboxes"] = test.mailboxes
			before := len(server.Commands())
			for _, row := range searchFolders(t, session, arguments).Folders {
				if got := folderUIDs(row); row.Status != threadFolderSearched || !slices.Equal(got, test.want) || row.Truncated {
					t.Fatalf("search_folders %v row = %+v, want UIDs %v", arguments, row, test.want)
				}
			}
			requireSearches(searchFoldersTool, before, len(test.mailboxes))
		}

		// The exclusion alone keeps a folder search to eight narrow windows.
		before := len(server.Commands())
		row := searchFolders(t, session, map[string]any{"mailboxes": []string{"Sparse"}, "excludeSender": "noise"}).Folders[0]
		if ranges := searchRanges(server, before)["Sparse"]; len(ranges) != 8 || ranges[0] != "6939:7550" || !slices.Equal(folderUIDs(row), []uint32{7550}) {
			t.Fatalf("the exclusion alone searched %v for %+v, want eight 612-UID windows", ranges, row)
		}
	})

	// Each mailbox resumes past the dropped sender under another limit, and a
	// cursor is bound to the exclusion on both tools, in a later folder too.
	t.Run("ExcludeCursor", func(t *testing.T) {
		t.Parallel()

		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{excludeMailbox("INBOX", 7207), excludeMailbox("Archive", 7208)}}})
		session := connectTestClient(t, Options{Mail: adapter})
		mailboxes := []string{"INBOX", "Archive"}
		mail := func(filters map[string]any, mailbox string, limit int, cursor string) map[string]any {
			arguments := maps.Clone(filters)
			arguments["mailbox"], arguments["limit"] = mailbox, limit
			if cursor != "" {
				arguments["cursor"] = cursor
			}
			return arguments
		}
		folders := func(filters map[string]any, limit int, cursors []map[string]string) map[string]any {
			arguments := maps.Clone(filters)
			arguments["mailboxes"], arguments["limitPerFolder"] = mailboxes, limit
			if cursors != nil {
				arguments["cursors"] = cursors
			}
			return arguments
		}
		// start returns each tool's first-page cursors, INBOX's then
		// Archive's.
		start := func(filters map[string]any) (mailCursors, folderCursors []map[string]string) {
			started := searchFolders(t, session, folders(filters, 1, nil))
			for index, mailbox := range mailboxes {
				first := searchPage(t, session, mail(filters, mailbox, 1, ""))
				if got := fmt.Sprint(resultUIDs(first), folderUIDs(started.Folders[index])); got != "[3] [3]" {
					t.Fatalf("%v first %s pages = %s", filters, mailbox, got)
				}
				mailCursors = append(mailCursors, folderCursor(mailbox, first.NextCursor))
				folderCursors = append(folderCursors, folderCursor(mailbox, started.Folders[index].NextCursor))
			}
			return mailCursors, folderCursors
		}

		excluded := map[string]any{"excludeSender": "bob"}
		excludedMail, excludedFolders := start(excluded)
		recipient := map[string]any{"toOrCc": "bob"}
		recipientMail, recipientFolders := start(recipient)
		plainMail, plainFolders := start(map[string]any{})
		noise := map[string]any{"excludeSender": "noise"}
		noiseMail, noiseFolders := start(noise)

		resumed := searchFolders(t, session, folders(noise, 2, noiseFolders))
		for index, mailbox := range mailboxes {
			page := searchPage(t, session, mail(noise, mailbox, 2, noiseMail[index]["cursor"]))
			row := resumed.Folders[index]
			if got := fmt.Sprint(resultUIDs(page), folderUIDs(row)); got != "[1] [1]" || page.NextCursor != "" || row.NextCursor != "" {
				t.Fatalf("resumed %s pages = %s, cursors %q and %q", mailbox, got, page.NextCursor, row.NextCursor)
			}
		}

		before := len(server.Commands())
		for _, mismatch := range []struct {
			filters       map[string]any
			mail, folders []map[string]string
		}{
			{noise, plainMail, plainFolders},
			{excluded, noiseMail, noiseFolders},
			{map[string]any{}, noiseMail, noiseFolders},
			{recipient, excludedMail, excludedFolders},
			{excluded, recipientMail, recipientFolders},
		} {
			for index, mailbox := range mailboxes {
				requireToolError(t, callTool(t, session, "search_mail", mail(mismatch.filters, mailbox, 2, mismatch.mail[index]["cursor"])), errInvalidArgument)
			}
			for _, cursors := range [][]map[string]string{mismatch.folders, mismatch.folders[1:]} {
				requireToolError(t, callTool(t, session, searchFoldersTool, folders(mismatch.filters, 2, cursors)), errInvalidArgument)
			}
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a mismatched cursor reached the wire: %+v", commands)
		}
		requireWire(t, server, 0, false)
	})

	// Both tools publish one excludeSender schema, take a 255-byte term and
	// refuse any other shape or spelling before Bridge.
	t.Run("ExcludeInput", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("n", 255-len("@croton.test")) + "@croton.test"
		inbox := excludeMailbox("INBOX", 7209)
		inbox.Messages = append(inbox.Messages, testkit.MessageSeed{UID: 4, Body: "From: " + longest + "\r\nSubject: Receipt\r\n\r\nSynthetic body.\r\n"})
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
		session := connectTestClient(t, Options{Mail: adapter})
		for tool, selection := range map[string]string{"search_mail": `"mailbox":"INBOX"`, searchFoldersTool: `"mailboxes":["INBOX"]`} {
			properties := listedTool(t, session, tool).InputSchema.(map[string]any)["properties"].(map[string]any)
			schema, err := json.Marshal(properties["excludeSender"])
			if want := `{"maxLength":255,"minLength":1,"type":"string","x-maxBytes":255}`; err != nil || string(schema) != want {
				t.Fatalf("%s excludeSender schema = %s (%v), want %s", tool, schema, err, want)
			}

			accepted := callTool(t, session, tool, json.RawMessage(`{`+selection+`,"excludeSender":"`+longest+`"}`))
			if text := resultText(t, accepted); accepted.IsError || strings.Count(text, `"uid":`) != 3 || strings.Contains(text, `"uid":4,`) {
				t.Fatalf("%s with a 255-byte term = %s", tool, text)
			}

			before := len(server.Commands())
			for _, filters := range []string{
				`"excludeSender":null`, `"excludeSender":""`, `"excludeSender":" \t"`, `"excludeSender":7`, `"excludeSender":["noise"]`,
				`"excludeSender":"n` + longest + `"`, `"excludeSender":"` + strings.Repeat("é", 128) + `"`,
				`"ExcludeSender":"noise"`, `"excludesender":"noise"`, `"excludeSender":"noise","ExcludeSender":"noise"`, `"excludeSender":"noise","UnreadOnly":true`,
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
