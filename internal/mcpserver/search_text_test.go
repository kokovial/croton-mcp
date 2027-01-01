package mcpserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/internal/testkit"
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

// participantMailbox holds UIDs 1 to 6, which name dana in From, To, Cc, all
// three, Bcc alone and the body alone. UID 2 is read and UID 3 starred.
func participantMailbox(name string, uidValidity uint32) testkit.MailboxSeed {
	seed := testkit.MailboxSeed{Name: name, UIDValidity: uidValidity}
	for index, message := range []struct {
		from, to, cc, extra, body string
		flags                     []string
	}{
		{from: "dana", to: "bob", cc: "carol"},
		{from: "alice", to: "dana", cc: "carol", flags: []string{`\Seen`}},
		{from: "alice", to: "bob", cc: "dana", flags: []string{`\Flagged`}},
		{from: "dana", to: "dana", cc: "dana"},
		{from: "alice", to: "bob", cc: "carol", extra: "Bcc: dana@croton.test\r\n"},
		{from: "alice", to: "bob", cc: "carol", body: "Synthetic note for dana@croton.test."},
	} {
		seed.Messages = append(seed.Messages, testkit.MessageSeed{UID: uint32(index + 1), Flags: message.flags, Body: fmt.Sprintf("From: %s@croton.test\r\nTo: %s@croton.test\r\nCc: %s@croton.test\r\n%sSubject: Synthetic\r\n\r\n%s\r\n", message.from, message.to, message.cc, message.extra, message.body)})
	}
	return seed
}

// mailboxSearches returns each UID SEARCH among commands, upper-cased, after
// the mailbox its connection had examined.
func mailboxSearches(commands []testkit.Command) []string {
	selected := map[int]string{}
	var searches []string
	for _, command := range commands {
		if command.Name == "EXAMINE" {
			selected[command.ConnectionID] = examinedMailbox(command)
		}
		for _, fields := range uidSearches([]testkit.Command{command}) {
			searches = append(searches, selected[command.ConnectionID]+" "+strings.Join(fields[3:], " "))
		}
	}
	return searches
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
	// SEARCH, in every folder, beside every other filter and over a sender term
	// it overlaps.
	t.Run("ExcludeSender", func(t *testing.T) {
		t.Parallel()

		// Only UID 1 of Mixed passes every filter of its search below; each
		// other message fails exactly one.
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
			{[]string{"INBOX", "Archive"}, map[string]any{"subject": "receipt", "excludeSender": "noise"}, `UID 1:3 SUBJECT "RECEIPT" NOT (FROM "NOISE")`, []uint32{3, 1}},
			{[]string{"INBOX"}, map[string]any{"sender": "noise", "excludeSender": "noise"}, `UID 1:3 FROM "NOISE" NOT (FROM "NOISE")`, nil},
			{
				[]string{"Mixed"},
				map[string]any{"senderAny": []string{"shop.test", "noise"}, "excludeSubject": "newsletter", "excludeSender": "noise", "toOrCc": "noise", "seenOnly": true},
				`UID 1:6 SEEN NOT (SUBJECT "NEWSLETTER") NOT (FROM "NOISE") OR (FROM "SHOP.TEST") (FROM "NOISE") OR (TO "NOISE") (CC "NOISE")`,
				[]uint32{1},
			},
		} {
			// Each mailbox fits one window, so one call searches each mailbox it
			// names once, while that mailbox is selected.
			requireSearches := func(before int, mailboxes ...string) {
				t.Helper()
				var want []string
				for _, mailbox := range mailboxes {
					want = append(want, mailbox+" "+test.search)
				}
				if searches := mailboxSearches(requireWire(t, server, before, false)); !slices.Equal(searches, want) {
					t.Fatalf("searched %q, want %q", searches, want)
				}
			}
			for _, mailbox := range test.mailboxes {
				arguments := maps.Clone(test.filters)
				arguments["mailbox"] = mailbox
				before := len(server.Commands())
				if page := searchPage(t, session, arguments); !slices.Equal(resultUIDs(page), test.want) || page.Truncated {
					t.Fatalf("search_mail %v = UIDs %v (truncated %v), want %v", arguments, resultUIDs(page), page.Truncated, test.want)
				}
				requireSearches(before, mailbox)
			}
			arguments := maps.Clone(test.filters)
			arguments["mailboxes"] = test.mailboxes
			before := len(server.Commands())
			for _, row := range searchFolders(t, session, arguments).Folders {
				if !slices.Equal(folderUIDs(row), test.want) || row.Truncated {
					t.Fatalf("search_folders %v row = %+v, want UIDs %v", arguments, row, test.want)
				}
			}
			requireSearches(before, test.mailboxes...)
		}

		// The exclusion alone keeps a folder search to eight narrow windows.
		before := len(server.Commands())
		searchFolders(t, session, map[string]any{"mailboxes": []string{"Sparse"}, "excludeSender": "noise"})
		if ranges := searchRanges(server, before)["Sparse"]; len(ranges) != 8 || ranges[0] != "6939:7550" {
			t.Fatalf("the exclusion alone searched %v, want eight 612-UID windows", ranges)
		}
	})

	// Each folder resumes past the dropped sender, which sender matches too,
	// under another limit, and a cursor is bound to the exclusion on both tools,
	// in a later folder too.
	t.Run("ExcludeCursor", func(t *testing.T) {
		t.Parallel()

		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{excludeMailbox("INBOX", 7207), excludeMailbox("Archive", 7208)}}})
		session := connectTestClient(t, Options{Mail: adapter})
		mailboxes := []string{"INBOX", "Archive"}
		mail := func(filters map[string]any, limit int, entry map[string]string) map[string]any {
			arguments := maps.Clone(filters)
			arguments["sender"], arguments["limit"], arguments["mailbox"] = "test", limit, entry["mailbox"]
			if entry["cursor"] != "" {
				arguments["cursor"] = entry["cursor"]
			}
			return arguments
		}
		folders := func(filters map[string]any, limit int, cursors []map[string]string) map[string]any {
			arguments := maps.Clone(filters)
			arguments["sender"], arguments["limitPerFolder"], arguments["mailboxes"] = "test", limit, mailboxes
			if cursors != nil {
				arguments["cursors"] = cursors
			}
			return arguments
		}
		// start returns each tool's first-page cursors, INBOX's then
		// Archive's.
		start := func(filters map[string]any) (mailCursors, folderCursors []map[string]string) {
			for _, row := range searchFolders(t, session, folders(filters, 1, nil)).Folders {
				first := searchPage(t, session, mail(filters, 1, folderCursor(row.Mailbox, "")))
				if got := fmt.Sprint(resultUIDs(first), folderUIDs(row)); got != "[3] [3]" {
					t.Fatalf("%v first %s pages = %s", filters, row.Mailbox, got)
				}
				mailCursors = append(mailCursors, folderCursor(row.Mailbox, first.NextCursor))
				folderCursors = append(folderCursors, folderCursor(row.Mailbox, row.NextCursor))
			}
			return mailCursors, folderCursors
		}

		noise := map[string]any{"excludeSender": "noise"}
		noiseMail, noiseFolders := start(noise)
		plainMail, plainFolders := start(map[string]any{})
		for index, row := range searchFolders(t, session, folders(noise, 2, noiseFolders)).Folders {
			rest := searchPage(t, session, mail(noise, 2, noiseMail[index]))
			if got := fmt.Sprint(resultUIDs(rest), folderUIDs(row)); got != "[1] [1]" || rest.NextCursor != "" || row.NextCursor != "" {
				t.Fatalf("resumed %s pages = %s, cursors %q and %q", row.Mailbox, got, rest.NextCursor, row.NextCursor)
			}
		}

		before := len(server.Commands())
		for _, mismatch := range []struct {
			filters       map[string]any
			mail, folders []map[string]string
		}{
			{noise, plainMail, plainFolders},
			{map[string]any{"excludeSender": "bob"}, noiseMail, noiseFolders},
			{map[string]any{}, noiseMail, noiseFolders},
			{map[string]any{"toOrCc": "noise"}, noiseMail, noiseFolders},
		} {
			for _, entry := range mismatch.mail {
				requireToolError(t, callTool(t, session, "search_mail", mail(mismatch.filters, 2, entry)), errInvalidArgument)
			}
			// The second list has a cursor for only the later folder.
			for _, cursors := range [][]map[string]string{mismatch.folders, mismatch.folders[1:]} {
				requireToolError(t, callTool(t, session, searchFoldersTool, folders(mismatch.filters, 2, cursors)), errInvalidArgument)
			}
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a mismatched cursor reached the wire: %+v", commands)
		}
	})

	// Both tools publish one excludeSender schema, take a 255-byte term and
	// refuse any other shape or spelling before Bridge.
	t.Run("ExcludeInput", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("n", 255-len("@croton.test")) + "@croton.test"
		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7209, Messages: []testkit.MessageSeed{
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

	// Both tools find a person in From, To, Cc or all three once per folder,
	// newest first, through one grouped SEARCH per window, and leave every flag
	// as it was. Bcc alone and the body alone do not match.
	t.Run("Participant", func(t *testing.T) {
		t.Parallel()

		sparse := testkit.MailboxSeed{Name: "Sparse", UIDValidity: 7216, Messages: []testkit.MessageSeed{{UID: 7550, Body: selectedBody("Receipt", "Synthetic")}}}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{participantMailbox("INBOX", 7210), participantMailbox("Archive", 7211), sparse}}})
		session := connectTestClient(t, Options{Mail: adapter})
		snapshot := server.Snapshot()
		mailboxes, want := []string{"INBOX", "Archive"}, []uint32{4, 3, 2, 1}

		for _, mailbox := range mailboxes {
			if page := searchPage(t, session, map[string]any{"mailbox": mailbox, "participant": "dana@"}); !slices.Equal(resultUIDs(page), want) || page.Truncated {
				t.Fatalf("search_mail %s = UIDs %v (truncated %v), want %v", mailbox, resultUIDs(page), page.Truncated, want)
			}
		}
		for _, row := range searchFolders(t, session, map[string]any{"mailboxes": mailboxes, "participant": "dana@"}).Folders {
			if !slices.Equal(folderUIDs(row), want) || row.Truncated {
				t.Fatalf("search_folders row = %+v, want UIDs %v", row, want)
			}
		}

		search := ` UID 1:6 OR (FROM "DANA@") (OR (TO "DANA@") (CC "DANA@"))`
		if got, want := mailboxSearches(requireWire(t, server, 0, false)), []string{"INBOX" + search, "Archive" + search, "INBOX" + search, "Archive" + search}; !slices.Equal(got, want) {
			t.Fatalf("searched %q, want %q", got, want)
		}
		if after := server.Snapshot(); !reflect.DeepEqual(after, snapshot) {
			t.Fatalf("mailboxes changed from %+v to %+v", snapshot, after)
		}

		// participant alone keeps a folder search to eight narrow windows.
		before := len(server.Commands())
		searchFolders(t, session, map[string]any{"mailboxes": []string{"Sparse"}, "participant": "dana"})
		if ranges := searchRanges(server, before)["Sparse"]; len(ranges) != 8 || ranges[0] != "6939:7550" {
			t.Fatalf("participant alone searched %v, want eight 612-UID windows", ranges)
		}
	})

	// participant narrows subjectAny and excludeSender without replacing either,
	// and countsOnly counts the same page.
	t.Run("ParticipantFilters", func(t *testing.T) {
		t.Parallel()

		// UIDs 1 and 2 pass every filter; each later message fails exactly one.
		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7212}
		for index, seed := range []struct{ from, to, subject string }{
			{"dana@croton.test", "bob@croton.test", "Invoice"},
			{"orders@shop.test", "dana@croton.test", "Receipt"},
			{"noise@croton.test", "dana@croton.test", "Receipt"},
			{"dana@croton.test", "bob@croton.test", "Newsletter"},
			{"orders@shop.test", "bob@croton.test", "Invoice"},
		} {
			inbox.Messages = append(inbox.Messages, testkit.MessageSeed{UID: uint32(index + 1), Body: fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\n\r\nSynthetic body.\r\n", seed.from, seed.to, seed.subject)})
		}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
		session := connectTestClient(t, Options{Mail: adapter})
		filters := map[string]any{"subjectAny": []string{"invoice", "receipt"}, "excludeSender": "noise", "participant": "dana"}
		mail, folders := maps.Clone(filters), maps.Clone(filters)
		mail["mailbox"], folders["mailboxes"] = "INBOX", []string{"INBOX"}

		if page := searchPage(t, session, mail); !slices.Equal(resultUIDs(page), []uint32{2, 1}) || page.Truncated {
			t.Fatalf("search_mail = UIDs %v (truncated %v), want [2 1]", resultUIDs(page), page.Truncated)
		}
		if row := searchFolders(t, session, folders).Folders[0]; !slices.Equal(folderUIDs(row), []uint32{2, 1}) || row.Truncated {
			t.Fatalf("search_folders row = %+v, want UIDs [2 1]", row)
		}
		requireFolderCounts(t, session, folders, false, `{"mailbox":"INBOX","status":"searched","pageCount":2}`)

		search := `INBOX UID 1:5 NOT (FROM "NOISE") OR (SUBJECT "INVOICE") (SUBJECT "RECEIPT") OR (FROM "DANA") (OR (TO "DANA") (CC "DANA"))`
		if got, want := mailboxSearches(requireWire(t, server, 0, false)), []string{search, search, search}; !slices.Equal(got, want) {
			t.Fatalf("searched %q, want %q", got, want)
		}
	})

	// Each folder resumes under another limit without a gap, and a cursor is
	// bound to participant on both tools, in a later folder too. The same term
	// in toOrCc or excludeSender is another filter.
	t.Run("ParticipantCursor", func(t *testing.T) {
		t.Parallel()

		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{participantMailbox("INBOX", 7213), participantMailbox("Archive", 7214)}}})
		session := connectTestClient(t, Options{Mail: adapter})
		mailboxes := []string{"INBOX", "Archive"}
		mail := func(filters map[string]any, limit int, entry map[string]string) map[string]any {
			arguments := maps.Clone(filters)
			arguments["limit"], arguments["mailbox"] = limit, entry["mailbox"]
			if entry["cursor"] != "" {
				arguments["cursor"] = entry["cursor"]
			}
			return arguments
		}
		folders := func(filters map[string]any, limit int, cursors []map[string]string) map[string]any {
			arguments := maps.Clone(filters)
			arguments["limitPerFolder"], arguments["mailboxes"] = limit, mailboxes
			if cursors != nil {
				arguments["cursors"] = cursors
			}
			return arguments
		}
		// start returns each tool's first-page cursors, INBOX's then
		// Archive's.
		start := func(filters map[string]any, uid uint32) (mailCursors, folderCursors []map[string]string) {
			for _, row := range searchFolders(t, session, folders(filters, 1, nil)).Folders {
				first := searchPage(t, session, mail(filters, 1, folderCursor(row.Mailbox, "")))
				if want := []uint32{uid}; !slices.Equal(resultUIDs(first), want) || !slices.Equal(folderUIDs(row), want) || first.NextCursor == "" || row.NextCursor == "" {
					t.Fatalf("%v first %s pages = %+v and %+v, want UID %d and a cursor", filters, row.Mailbox, first, row, uid)
				}
				mailCursors = append(mailCursors, folderCursor(row.Mailbox, first.NextCursor))
				folderCursors = append(folderCursors, folderCursor(row.Mailbox, row.NextCursor))
			}
			return mailCursors, folderCursors
		}

		dana := map[string]any{"participant": "dana"}
		danaMail, danaFolders := start(dana, 4)
		plainMail, plainFolders := start(map[string]any{}, 6)
		recipientMail, recipientFolders := start(map[string]any{"toOrCc": "dana"}, 4)
		for index, row := range searchFolders(t, session, folders(dana, 3, danaFolders)).Folders {
			rest := searchPage(t, session, mail(dana, 3, danaMail[index]))
			if got := fmt.Sprint(resultUIDs(rest), folderUIDs(row)); got != "[3 2 1] [3 2 1]" || rest.NextCursor != "" || row.NextCursor != "" {
				t.Fatalf("resumed %s pages = %s, cursors %q and %q", row.Mailbox, got, rest.NextCursor, row.NextCursor)
			}
		}

		before := len(server.Commands())
		for _, mismatch := range []struct {
			filters       map[string]any
			mail, folders []map[string]string
		}{
			{dana, plainMail, plainFolders},
			{map[string]any{"participant": "dana@"}, danaMail, danaFolders},
			{map[string]any{}, danaMail, danaFolders},
			{map[string]any{"toOrCc": "dana"}, danaMail, danaFolders},
			{dana, recipientMail, recipientFolders},
			{map[string]any{"excludeSender": "dana"}, danaMail, danaFolders},
		} {
			for _, entry := range mismatch.mail {
				requireToolError(t, callTool(t, session, "search_mail", mail(mismatch.filters, 3, entry)), errInvalidArgument)
			}
			// The second list has a cursor for only the later folder.
			for _, cursors := range [][]map[string]string{mismatch.folders, mismatch.folders[1:]} {
				requireToolError(t, callTool(t, session, searchFoldersTool, folders(mismatch.filters, 3, cursors)), errInvalidArgument)
			}
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a mismatched cursor reached the wire: %+v", commands)
		}
	})

	// Both tools publish one participant schema, take a 1024-byte term and
	// refuse any other shape or spelling, or a sender or recipient term beside
	// it, before Bridge.
	t.Run("ParticipantInput", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("d", 1024-len("@croton.test")) + "@croton.test"
		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7215, Messages: []testkit.MessageSeed{
			{UID: 1, Body: "From: alice@croton.test\r\nTo: " + longest + "\r\nSubject: Synthetic\r\n\r\nSynthetic body.\r\n"}, {UID: 2, Body: selectedBody("Notice", "Synthetic")},
		}}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
		session := connectTestClient(t, Options{Mail: adapter})
		for tool, selection := range map[string]string{"search_mail": `"mailbox":"INBOX"`, searchFoldersTool: `"mailboxes":["INBOX"]`} {
			properties := listedTool(t, session, tool).InputSchema.(map[string]any)["properties"].(map[string]any)
			schema, err := json.Marshal(properties["participant"])
			if want := `{"maxLength":1024,"minLength":1,"type":"string","x-maxBytes":1024}`; err != nil || string(schema) != want {
				t.Fatalf("%s participant schema = %s (%v), want %s", tool, schema, err, want)
			}

			accepted := callTool(t, session, tool, json.RawMessage(`{`+selection+`,"participant":"`+longest+`"}`))
			if text := resultText(t, accepted); accepted.IsError || !strings.Contains(text, `"uid":1,`) || strings.Contains(text, `"uid":2,`) {
				t.Fatalf("%s with a 1024-byte term = %s", tool, text)
			}

			before := len(server.Commands())
			for _, filters := range []string{
				`"participant":null`, `"participant":""`, `"participant":" \t"`, `"participant":7`, `"participant":["dana"]`,
				`"participant":"d` + longest + `"`, `"participant":"` + strings.Repeat("é", 513) + `"`,
				`"Participant":"dana"`, `"participant":"dana","UnreadOnly":true`,
				`"participant":"dana","sender":"dana"`, `"participant":"dana","sender":""`, `"participant":"dana","senderAny":["dana","bob"]`,
				`"participant":"dana","to":"dana"`, `"participant":"dana","cc":"dana"`, `"participant":"dana","toOrCc":"dana"`,
			} {
				requireToolError(t, callTool(t, session, tool, json.RawMessage(`{`+selection+`,`+filters+`}`)), errInvalidArgument)
			}
			if commands := server.Commands()[before:]; len(commands) != 0 {
				t.Fatalf("%s sent %+v for a refused participant", tool, commands)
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
