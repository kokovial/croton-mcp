package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

type wireFolderRow struct {
	Mailbox                   string     `json:"mailbox"`
	Status                    string     `json:"status"`
	Results                   []wireItem `json:"results"`
	Truncated                 bool       `json:"truncated"`
	NextCursor                string     `json:"nextCursor"`
	AttachmentNamesIncomplete bool       `json:"attachmentNamesIncomplete"`
}

type wireFolderSearch struct {
	Folders    []wireFolderRow `json:"folders"`
	Incomplete bool            `json:"incomplete"`
}

// folderSearchMailboxes holds INBOX UIDs 1 to 5, whose UID 4 carries
// invoice.pdf; Folders/Work UIDs 1 to 3, whose UID 2 carries invoice.pdf
// third, past a two-attachment bound; three messages each in Folders/Old
// and Folders/Slow; one in Folders/Gone; and Folders/Other, which no call
// names, below the \Noselect root Folders.
func folderSearchMailboxes() []testkit.MailboxSeed {
	seeds := func(prefix string, count int, files map[uint32][]string) []testkit.MessageSeed {
		messages := make([]testkit.MessageSeed, 0, count)
		for uid := uint32(1); uid <= uint32(count); uid++ {
			subject := fmt.Sprintf("%s %d", prefix, uid)
			messages = append(messages, testkit.MessageSeed{UID: uid, Body: selectedBody(subject, "Synthetic "+strings.ToLower(subject)+" body", files[uid]...)})
		}
		return messages
	}
	return []testkit.MailboxSeed{
		{Name: "INBOX", UIDValidity: 8301, Messages: seeds("Inbox", 5, map[uint32][]string{4: {"invoice.pdf"}})},
		{Name: "Folders", Attributes: []string{`\Noselect`}},
		{Name: "Folders/Work", UIDValidity: 8302, Messages: seeds("Work", 3, map[uint32][]string{2: {"a.bin", "b.bin", "invoice.pdf"}})},
		{Name: "Folders/Old", UIDValidity: 8303, Messages: seeds("Old", 3, nil)},
		{Name: "Folders/Slow", UIDValidity: 8304, Messages: seeds("Slow", 3, nil)},
		{Name: "Folders/Gone", UIDValidity: 8305, Messages: seeds("Gone", 1, nil)},
		{Name: "Folders/Other", UIDValidity: 8306, Messages: seeds("Other", 2, nil)},
	}
}

// searchFolders calls search_folders and requires a bounded result, free of
// attachment bytes, that always carries incomplete and keeps one row per
// requested mailbox in order, with results only on a searched row.
func searchFolders(t *testing.T, session *mcp.ClientSession, arguments map[string]any) wireFolderSearch {
	t.Helper()
	called := callTool(t, session, searchFoldersTool, arguments)
	text := resultText(t, called)
	if len(text) > maxToolResultBytes || !strings.Contains(text, `"incomplete":`) || strings.Contains(text, selectedSentinel) {
		t.Fatalf("search_folders result of %d bytes: %.300s", len(text), text)
	}
	var result wireFolderSearch
	decodeResult(t, called, &result)
	mailboxes := arguments["mailboxes"].([]string)
	if len(result.Folders) != len(mailboxes) {
		t.Fatalf("search_folders returned %d rows for %d mailboxes", len(result.Folders), len(mailboxes))
	}
	for index, row := range result.Folders {
		if row.Mailbox != mailboxes[index] || row.Results == nil || row.Status != threadFolderSearched && (len(row.Results) != 0 || row.Truncated || row.AttachmentNamesIncomplete) {
			t.Fatalf("row %d = %+v, want mailbox %q", index, row, mailboxes[index])
		}
		if !slices.IsSortedFunc(row.Results, func(left, right wireItem) int { return int(right.UID) - int(left.UID) }) {
			t.Fatalf("row %d UIDs %v are not descending", index, folderUIDs(row))
		}
	}
	return result
}

// countRow is the exact JSON of a countsOnly row. A negative count is a row
// that was not counted, and a cursor is present only when it is not empty.
func countRow(mailbox, status string, count int, truncated bool, cursor string, namesIncomplete bool) string {
	row := fmt.Sprintf(`{"mailbox":%q,"status":%q`, mailbox, status)
	if count >= 0 {
		row += fmt.Sprintf(`,"pageCount":%d`, count)
	}
	if truncated {
		row += `,"truncated":true`
	}
	if cursor != "" {
		row += fmt.Sprintf(`,"nextCursor":%q`, cursor)
	}
	if namesIncomplete {
		row += `,"attachmentNamesIncomplete":true`
	}
	return row + "}"
}

// requireFolderCounts calls search_folders with countsOnly and requires
// exactly these rows and incomplete, so no result or message field.
func requireFolderCounts(t *testing.T, session *mcp.ClientSession, arguments map[string]any, incomplete bool, rows ...string) {
	t.Helper()
	arguments = maps.Clone(arguments)
	arguments["countsOnly"] = true
	want := fmt.Sprintf(`{"folders":[%s],"incomplete":%t}`, strings.Join(rows, ","), incomplete)
	if called := callTool(t, session, searchFoldersTool, arguments); called.IsError || resultText(t, called) != want {
		t.Fatalf("counts = %.2000s, want %s", resultText(t, called), want)
	}
}

// commandWords returns the sorted words of each command since before, without
// its tag: the client sends FETCH items in no fixed order.
func commandWords(server *testkit.Server, before int) []string {
	var commands []string
	for _, command := range server.Commands()[before:] {
		words := strings.FieldsFunc(command.Raw, func(char rune) bool { return strings.ContainsRune(" ()\r\n", char) })[1:]
		slices.Sort(words)
		commands = append(commands, strings.Join(words, " "))
	}
	return commands
}

func folderUIDs(row wireFolderRow) []uint32 {
	uids := []uint32{}
	for _, item := range row.Results {
		uids = append(uids, item.UID)
	}
	return uids
}

func folderStatuses(result wireFolderSearch) string {
	var statuses []string
	for _, row := range result.Folders {
		statuses = append(statuses, row.Status)
	}
	return strings.Join(statuses, " ")
}

func folderCursor(mailbox, cursor string) map[string]string {
	return map[string]string{"mailbox": mailbox, "cursor": cursor}
}

// searchPage returns one search_mail page.
func searchPage(t *testing.T, session *mcp.ClientSession, arguments map[string]any) wireSearch {
	t.Helper()
	var page wireSearch
	callJSON(t, session, "search_mail", arguments, &page)
	return page
}

// holdStructures holds, while armed, every UID FETCH of a structure in
// Folders/Slow after its first, until the returned release runs.
func holdStructures(options *testkit.StatefulOptions, server **testkit.Server, armed *atomic.Bool) func() {
	gate := make(chan struct{})
	var once sync.Once
	var structures atomic.Int32
	options.BeforeUIDFetch = func() {
		commands := (*server).Commands()
		if armed.Load() && lastExamined(*server) == "Folders/Slow" && strings.Contains(strings.ToUpper(commands[len(commands)-1].Raw), "BODYSTRUCTURE") && structures.Add(1) > 1 {
			<-gate
		}
	}
	return func() { once.Do(func() { close(gate) }) }
}

// searchRanges returns the UID range of each UID SEARCH since before, in
// order, by the mailbox it ran in.
func searchRanges(server *testkit.Server, before int) map[string][]string {
	selected := map[int]string{}
	ranges := map[string][]string{}
	for _, command := range server.Commands()[before:] {
		if command.Name == "EXAMINE" {
			selected[command.ConnectionID] = examinedMailbox(command)
		}
		for _, fields := range uidSearches([]testkit.Command{command}) {
			mailbox := selected[command.ConnectionID]
			ranges[mailbox] = append(ranges[mailbox], fields[4])
		}
	}
	return ranges
}

func TestSearchFolders(t *testing.T) {
	t.Parallel()

	// A sender or subject lookup covers each of two folders ending at UID
	// 7550 in one wide window, whether nothing matches or only UID 1 does.
	t.Run("Wide", func(t *testing.T) {
		t.Parallel()

		messages := []testkit.MessageSeed{
			{UID: 1, Body: "From: Rare <rare@shop.test>\r\nSubject: Oldest\r\n\r\nSynthetic body.\r\n"},
			{UID: 7550, Body: selectedBody("Newest", "Synthetic")},
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8701, Messages: messages}, {Name: "Archive", UIDValidity: 8702, Messages: messages},
		}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		snapshot := f.server.Snapshot()

		for _, test := range []struct {
			field string
			value any
			want  string
		}{
			{"subject", "absent", "[]"},
			{"sender", "rare@shop.test", "[1]"},
			{"senderAny", []string{"rare@shop.test", "absent.test"}, "[1]"},
		} {
			before := len(f.server.Commands())
			result := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Archive"}, test.field: test.value})
			commands := requireWire(t, f.server, before, false)
			for _, row := range result.Folders {
				if row.Status != threadFolderSearched || fmt.Sprint(folderUIDs(row)) != test.want || row.Truncated || row.NextCursor != "" {
					t.Fatalf("%s row = %+v, want UIDs %s and no cursor", test.field, row, test.want)
				}
			}
			if got := fmt.Sprint(searchRanges(f.server, before)); got != "map[Archive:[1:7550] INBOX:[1:7550]]" {
				t.Fatalf("%s searched %s, want one window per folder", test.field, got)
			}
			if test.want == "[]" && slices.ContainsFunc(commands, func(command testkit.Command) bool { return strings.Contains(strings.ToUpper(command.Raw), "FETCH") }) {
				t.Fatalf("%s sent a FETCH with no match", test.field)
			}
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("search_folders changed mailbox state")
		}
	})

	// In one call a resumed folder searches narrow windows and a fresh one
	// wide, in either order, and paging both from dense into sparse matches
	// under changing limits returns exactly what one uninterrupted page does.
	t.Run("ResumeWidths", func(t *testing.T) {
		t.Parallel()

		// Each folder holds a dense run of receipts from oldest to UID 7550,
		// sparse ones below it and two other messages. An even UID carries
		// invoice.pdf.
		mailbox := func(name string, uidValidity, oldest uint32) testkit.MailboxSeed {
			seed := testkit.MailboxSeed{Name: name, UIDValidity: uidValidity}
			add := func(uid uint32, subject string) {
				var files []string
				if uid%2 == 0 {
					files = []string{"invoice.pdf"}
				}
				seed.Messages = append(seed.Messages, testkit.MessageSeed{UID: uid, Body: selectedBody(subject, "Synthetic", files...)})
			}
			add(2, "Notice")
			for _, uid := range []uint32{40, 1901, 2600, 5200} {
				add(uid, "Receipt")
			}
			add(7000, "Notice")
			for uid := oldest; uid <= 7550; uid++ {
				add(uid, "Receipt")
			}
			return seed
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{mailbox("Resumed", 8801, 7521), mailbox("Fresh", 8802, 7541)}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		// mixed is the wire of the call that resumes Resumed beside Fresh. An
		// attachment filter runs after SEARCH, so its page takes more windows.
		for _, test := range []struct {
			filters   map[string]any
			mailboxes []string
			resumed   string
			fresh     string
			mixed     string
		}{
			{map[string]any{"subject": "receipt"}, []string{"Resumed", "Fresh"},
				"[7550 7549 7548 7547 7546 7545 7544 7543 7542 7541 7540 7539 7538 7537 7536 7535 7534 7533 7532 7531 7530 7529 7528 7527 7526 7525 7524 7523 7522 7521 5200 2600 1901 40]",
				"[7550 7549 7548 7547 7546 7545 7544 7543 7542 7541 5200 2600 1901 40]",
				"map[Fresh:[1:7550] Resumed:[6929:7540]]"},
			{map[string]any{"subject": "receipt", "attachmentName": "invoice"}, []string{"Fresh", "Resumed"},
				"[7550 7548 7546 7544 7542 7540 7538 7536 7534 7532 7530 7528 7526 7524 7522 5200 2600 40]",
				"[7550 7548 7546 7544 7542 5200 2600 40]",
				"map[Fresh:[1:7550 1:7543 1:7540] Resumed:[6920:7531 6913:7524 6301:6912 5689:6300 5077:5688 4465:5076 3853:4464 3241:3852]]"},
		} {
			arguments := maps.Clone(test.filters)
			arguments["mailboxes"], arguments["limitPerFolder"] = []string{"Resumed", "Fresh"}, 50
			whole := searchFolders(t, session, arguments)
			if fmt.Sprint(folderUIDs(whole.Folders[0])) != test.resumed || fmt.Sprint(folderUIDs(whole.Folders[1])) != test.fresh || whole.Folders[0].Truncated || whole.Folders[1].Truncated {
				t.Fatalf("%v uninterrupted = %+v", test.filters, whole)
			}

			// reached is the start of each folder's latest window.
			paged, reached := map[string][]uint32{}, map[string]uint32{"Resumed": 7551, "Fresh": 7551}
			mailboxes, limits := []string{"Resumed"}, []int{10, 7, 3, 12, 1}
			for call := 0; len(mailboxes) > 0; call++ {
				if call == 40 {
					t.Fatalf("%v pages did not finish: %v", test.filters, paged)
				}
				arguments["mailboxes"], arguments["limitPerFolder"] = mailboxes, limits[call%len(limits)]
				before := len(f.server.Commands())
				page := searchFolders(t, session, arguments)
				ranges := searchRanges(f.server, before)
				if got := fmt.Sprint(ranges); call == 1 && got != test.mixed {
					t.Fatalf("%v mixed call searched %s, want %s", test.filters, got, test.mixed)
				}
				var cursors []map[string]string
				mailboxes = nil
				for _, row := range page.Folders {
					for _, window := range ranges[row.Mailbox] {
						var start, end uint32
						if _, err := fmt.Sscanf(window, "%d:%d", &start, &end); err != nil || end+1 < reached[row.Mailbox] {
							t.Fatalf("%v call %d searched %s %v, leaving a gap below UID %d", test.filters, call, row.Mailbox, ranges[row.Mailbox], reached[row.Mailbox])
						}
						reached[row.Mailbox] = start
					}
					// Only a row searched down to UID 1 is exhausted, and only
					// an exhausted row ends without a cursor.
					if row.Status != threadFolderSearched || row.Truncated != (row.NextCursor != "") || row.NextCursor == "" && reached[row.Mailbox] != 1 {
						t.Fatalf("%v call %d searched down to UID %d, row = %+v", test.filters, call, reached[row.Mailbox], row)
					}
					paged[row.Mailbox] = append(paged[row.Mailbox], folderUIDs(row)...)
					if row.NextCursor != "" {
						mailboxes, cursors = append(mailboxes, row.Mailbox), append(cursors, folderCursor(row.Mailbox, row.NextCursor))
					}
				}
				if call == 0 {
					mailboxes = test.mailboxes
				}
				if arguments["cursors"] = cursors; cursors == nil {
					delete(arguments, "cursors")
				}
			}
			if fmt.Sprint(paged["Resumed"]) != test.resumed || fmt.Sprint(paged["Fresh"]) != test.fresh {
				t.Fatalf("%v paged = %v, want the uninterrupted UIDs", test.filters, paged)
			}
		}
	})

	// Either phrase, a date range and a file name return only the messages that
	// meet all three, in the requested folder order. The first page covers each
	// sparse folder in one wide window; a continuation, and text, stay narrow.
	t.Run("SubjectAny", func(t *testing.T) {
		t.Parallel()

		arrived := time.Date(2026, time.January, 10, 12, 0, 0, 0, time.UTC)
		mailbox := func(name string, uidValidity, middle uint32) testkit.MailboxSeed {
			return testkit.MailboxSeed{Name: name, UIDValidity: uidValidity, Messages: []testkit.MessageSeed{
				{UID: 1, InternalDate: arrived, Body: selectedBody("Receipt", "Synthetic", "order.pdf")},
				{UID: middle, InternalDate: arrived, Body: selectedBody("Invoice", "Synthetic", "order.pdf")},
				{UID: 7000, InternalDate: arrived, Body: selectedBody("Receipt", "Synthetic", "photo.png")},
				{UID: 7100, InternalDate: arrived, Body: selectedBody("Invoice", "Synthetic")},
				{UID: 7200, InternalDate: arrived, Body: selectedBody("Notice", "Synthetic", "order.pdf")},
				{UID: 7300, InternalDate: arrived.AddDate(0, -1, 0), Body: selectedBody("Invoice", "Synthetic", "order.pdf")},
				{UID: 7400, InternalDate: arrived.AddDate(0, 1, 0), Body: selectedBody("Receipt", "Synthetic", "order.pdf")},
				{UID: 7550, InternalDate: arrived, Body: selectedBody("Invoice and receipt", "Synthetic", "order.pdf")},
			}}
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{mailbox("Archive", 8903, 5200), mailbox("INBOX", 8904, 6000)}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		// search requires each row searched, in the order of its two mailboxes.
		search := func(changes map[string]any) (wireFolderSearch, map[string][]string) {
			arguments := map[string]any{"mailboxes": []string{"INBOX", "Archive"}, "subjectAny": []string{"invoice", "receipt"}, "since": "2026-01-01T00:00:00Z", "before": "2026-02-01T00:00:00Z", "attachmentName": "ORDER"}
			maps.Copy(arguments, changes)
			before := len(f.server.Commands())
			result := searchFolders(t, session, arguments)
			requireAlternativeSearches(t, requireWire(t, f.server, before, false), 0, 2, false)
			if folderStatuses(result) != "searched searched" || result.Incomplete {
				t.Fatalf("%v = %+v", changes, result)
			}
			return result, searchRanges(f.server, before)
		}

		whole, ranges := search(nil)
		if got := fmt.Sprint(folderUIDs(whole.Folders[0]), folderUIDs(whole.Folders[1])); got != "[7550 6000 1] [7550 5200 1]" || whole.Folders[0].Truncated || whole.Folders[1].Truncated {
			t.Fatalf("whole = %+v", whole)
		}
		if got := fmt.Sprint(ranges); got != "map[Archive:[1:7550] INBOX:[1:7550]]" {
			t.Fatalf("searched %s, want one wide window per folder", got)
		}

		first, ranges := search(map[string]any{"limitPerFolder": 1})
		if got := fmt.Sprint(folderUIDs(first.Folders[0]), folderUIDs(first.Folders[1]), ranges); got != "[7550] [7550] map[Archive:[1:7550] INBOX:[1:7550]]" {
			t.Fatalf("first page = %s", got)
		}
		next, ranges := search(map[string]any{"limitPerFolder": 1, "cursors": []map[string]string{folderCursor("INBOX", first.Folders[0].NextCursor), folderCursor("Archive", first.Folders[1].NextCursor)}})
		if got := fmt.Sprint(folderUIDs(next.Folders[0]), folderUIDs(next.Folders[1]), ranges); got != "[6000] [5200] map[Archive:[6938:7549 6488:7099 5876:6487 5264:5875 4652:5263] INBOX:[6938:7549 6488:7099 5876:6487]]" {
			t.Fatalf("continuation = %s", got)
		}

		text, ranges := search(map[string]any{"text": "synthetic"})
		if got := fmt.Sprint(folderUIDs(text.Folders[0]), folderUIDs(text.Folders[1])); got != "[7550 6000] [7550 5200]" || !text.Folders[0].Truncated || !text.Folders[1].Truncated {
			t.Fatalf("text = %+v", text)
		}
		for _, mailbox := range []string{"INBOX", "Archive"} {
			if windows := ranges[mailbox]; len(windows) != 8 || windows[0] != "6939:7550" || windows[7] != "2655:3266" {
				t.Fatalf("text searched %s %v, want eight 612-UID windows", mailbox, windows)
			}
		}
	})

	// Both tools publish one subjectAny schema, take four 255-byte phrases and
	// refuse any other shape before Bridge.
	t.Run("SubjectInput", func(t *testing.T) {
		t.Parallel()

		phrase := func(last string) string { return strings.Repeat("p", 255-len(last)) + last }
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8905, Messages: []testkit.MessageSeed{
			{UID: 1, Body: selectedBody(phrase("d"), "Synthetic")}, {UID: 2, Body: selectedBody("Notice", "Synthetic")},
		}}}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		longest, err := json.Marshal([]string{phrase("a"), phrase("b"), phrase("c"), phrase("d")})
		if err != nil {
			t.Fatal(err)
		}
		for tool, selection := range map[string]string{"search_mail": `"mailbox":"INBOX"`, searchFoldersTool: `"mailboxes":["INBOX"]`} {
			properties := listedTool(t, session, tool).InputSchema.(map[string]any)["properties"].(map[string]any)
			schema, err := json.Marshal(properties["subjectAny"])
			if want := `{"items":{"maxLength":255,"minLength":1,"type":"string","x-maxBytes":255},"maxItems":4,"minItems":2,"type":"array"}`; err != nil || string(schema) != want {
				t.Fatalf("%s subjectAny schema = %s (%v), want %s", tool, schema, err, want)
			}

			accepted := callTool(t, session, tool, json.RawMessage(`{`+selection+`,"subjectAny":`+string(longest)+`}`))
			if text := resultText(t, accepted); accepted.IsError || !strings.Contains(text, `"uid":1,`) || strings.Contains(text, `"uid":2,`) {
				t.Fatalf("%s with four 255-byte phrases = %s", tool, text)
			}

			before := len(f.server.Commands())
			for _, filters := range []string{
				`"subjectAny":null`, `"subjectAny":[]`, `"subjectAny":["invoice"]`, `"subjectAny":["a","b","c","d","e"]`,
				`"subjectAny":["invoice",""]`, `"subjectAny":["invoice"," \t"]`, `"subjectAny":["invoice",null]`, `"subjectAny":["invoice",1]`,
				`"subjectAny":"invoice"`, `"subjectAny":["invoice",["receipt"]]`,
				`"subjectAny":["invoice","` + strings.Repeat("x", 256) + `"]`, `"subjectAny":["invoice","` + strings.Repeat("é", 128) + `"]`,
				`"SubjectAny":["invoice","receipt"]`, `"subjectany":["invoice","receipt"]`,
				`"subject":"invoice","subjectAny":["invoice","receipt"]`, `"subject":"","subjectAny":["invoice","receipt"]`,
			} {
				requireToolError(t, callTool(t, session, tool, json.RawMessage(`{`+selection+`,`+filters+`}`)), errInvalidArgument)
			}
			if commands := f.server.Commands()[before:]; len(commands) != 0 {
				t.Fatalf("%s sent %+v for refused phrases", tool, commands)
			}
		}
	})

	// A recipient in To, Cc or both is found once in each folder. A cursor
	// resumes under another limit without a gap, and is bound to the term on
	// both tools, in a later folder too.
	t.Run("RecipientCursor", func(t *testing.T) {
		t.Parallel()

		mailbox := func(name string, uidValidity uint32) testkit.MailboxSeed {
			seed := testkit.MailboxSeed{Name: name, UIDValidity: uidValidity}
			for index, recipients := range []string{"To: dana@croton.test\r\nCc: bob@croton.test", "To: bob@croton.test\r\nCc: dana@croton.test", "To: dana@croton.test\r\nCc: dana@croton.test"} {
				seed.Messages = append(seed.Messages, testkit.MessageSeed{UID: uint32(index + 1), Body: "From: alice@croton.test\r\n" + recipients + "\r\nSubject: Synthetic\r\n\r\nSynthetic body.\r\n"})
			}
			return seed
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{mailbox("INBOX", 8906), mailbox("Archive", 8907)}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		mailboxes := []string{"INBOX", "Archive"}

		// Each cursor list holds INBOX's cursor, then Archive's; plain ones were
		// issued without the term.
		var cursors, plain []map[string]string
		for _, mailbox := range mailboxes {
			first := searchPage(t, session, map[string]any{"mailbox": mailbox, "toOrCc": "dana", "limit": 1})
			rest := searchPage(t, session, map[string]any{"mailbox": mailbox, "toOrCc": "dana", "limit": 2, "cursor": first.NextCursor})
			if got := fmt.Sprint(resultUIDs(first), resultUIDs(rest)); got != "[3] [2 1]" || rest.NextCursor != "" {
				t.Fatalf("search_mail %s pages = %s, cursor %q", mailbox, got, rest.NextCursor)
			}
			plain = append(plain, folderCursor(mailbox, searchPage(t, session, map[string]any{"mailbox": mailbox, "limit": 1}).NextCursor))
		}
		started := searchFolders(t, session, map[string]any{"mailboxes": mailboxes, "toOrCc": "dana", "limitPerFolder": 1})
		for _, row := range started.Folders {
			cursors = append(cursors, folderCursor(row.Mailbox, row.NextCursor))
		}
		resumed := searchFolders(t, session, map[string]any{"mailboxes": mailboxes, "toOrCc": "dana", "limitPerFolder": 2, "cursors": cursors})
		for index, row := range resumed.Folders {
			if got := fmt.Sprint(folderUIDs(started.Folders[index]), folderUIDs(row)); got != "[3] [2 1]" || row.NextCursor != "" {
				t.Fatalf("search_folders %s pages = %s, cursor %q", row.Mailbox, got, row.NextCursor)
			}
		}

		before := len(f.server.Commands())
		for _, test := range []struct {
			filters map[string]any
			cursors []map[string]string
		}{
			{map[string]any{"toOrCc": "dana@"}, cursors},
			{map[string]any{}, cursors},
			{map[string]any{"to": "dana"}, cursors},
			{map[string]any{"toOrCc": "dana"}, plain},
		} {
			mail := maps.Clone(test.filters)
			mail["mailbox"], mail["cursor"] = "INBOX", test.cursors[0]["cursor"]
			requireToolError(t, callTool(t, session, "search_mail", mail), errInvalidArgument)
			// The second list has a cursor for only the later folder.
			for _, entries := range [][]map[string]string{test.cursors, test.cursors[1:]} {
				folders := maps.Clone(test.filters)
				folders["mailboxes"], folders["cursors"] = mailboxes, entries
				requireToolError(t, callTool(t, session, searchFoldersTool, folders), errInvalidArgument)
			}
		}
		if commands := f.server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a mismatched cursor reached the wire: %+v", commands)
		}
	})

	// Both tools publish one toOrCc schema, take a 1024-byte term and refuse
	// any other shape, or to or cc beside it, before Bridge.
	t.Run("RecipientInput", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("d", 1024-len("@croton.test")) + "@croton.test"
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8908, Messages: []testkit.MessageSeed{
			{UID: 1, Body: "From: alice@croton.test\r\nTo: " + longest + "\r\nSubject: Synthetic\r\n\r\nSynthetic body.\r\n"}, {UID: 2, Body: selectedBody("Notice", "Synthetic")},
		}}}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		for tool, selection := range map[string]string{"search_mail": `"mailbox":"INBOX"`, searchFoldersTool: `"mailboxes":["INBOX"]`} {
			properties := listedTool(t, session, tool).InputSchema.(map[string]any)["properties"].(map[string]any)
			schema, err := json.Marshal(properties["toOrCc"])
			if want := `{"maxLength":1024,"minLength":1,"type":"string","x-maxBytes":1024}`; err != nil || string(schema) != want {
				t.Fatalf("%s toOrCc schema = %s (%v), want %s", tool, schema, err, want)
			}

			accepted := callTool(t, session, tool, json.RawMessage(`{`+selection+`,"toOrCc":"`+longest+`"}`))
			if text := resultText(t, accepted); accepted.IsError || !strings.Contains(text, `"uid":1,`) || strings.Contains(text, `"uid":2,`) {
				t.Fatalf("%s with a 1024-byte term = %s", tool, text)
			}

			before := len(f.server.Commands())
			for _, filters := range []string{
				`"toOrCc":null`, `"toOrCc":""`, `"toOrCc":" \t"`, `"toOrCc":7`, `"toOrCc":["dana"]`,
				`"toOrCc":"d` + longest + `"`, `"toOrCc":"` + strings.Repeat("é", 513) + `"`,
				`"ToOrCc":"dana"`, `"toorcc":"dana"`,
				`"toOrCc":"dana","to":"dana"`, `"toOrCc":"dana","cc":"dana"`, `"toOrCc":"dana","to":"dana","cc":"dana"`,
			} {
				requireToolError(t, callTool(t, session, tool, json.RawMessage(`{`+selection+`,`+filters+`}`)), errInvalidArgument)
			}
			if commands := f.server.Commands()[before:]; len(commands) != 0 {
				t.Fatalf("%s sent %+v for a refused term", tool, commands)
			}
		}
	})

	// text, even beside a subject, and a filter that names no sender or subject
	// keep a first page to eight narrow windows, which stop short of UID 1.
	t.Run("Narrow", func(t *testing.T) {
		t.Parallel()

		messages := []testkit.MessageSeed{{UID: 1, Body: selectedBody("Receipt", "Synthetic")}, {UID: 7550, Body: selectedBody("Receipt", "Synthetic")}}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8901, Messages: messages}}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		for _, arguments := range []map[string]any{{}, {"to": "owner"}, {"toOrCc": "owner"}, {"text": "synthetic"}, {"text": "synthetic", "subject": "receipt"}} {
			arguments["mailboxes"] = []string{"INBOX"}
			before := len(f.server.Commands())
			row := searchFolders(t, session, arguments).Folders[0]
			if ranges := searchRanges(f.server, before)["INBOX"]; len(ranges) != 8 || ranges[0] != "6939:7550" || ranges[7] != "2655:3266" {
				t.Fatalf("%v searched %v, want eight 612-UID windows", arguments, ranges)
			}
			if fmt.Sprint(folderUIDs(row)) != "[7550]" || !row.Truncated || row.NextCursor == "" {
				t.Fatalf("%v row = %+v", arguments, row)
			}
		}
	})

	// Two named folders come back in request order, each its own
	// descending search_mail page; only they are examined, and each
	// continues on its own.
	t.Run("Paged", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{MaxAttachmentCount: bridge.Int(2)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		snapshot := f.server.Snapshot()

		before := len(f.server.Commands())
		first := searchFolders(t, session, map[string]any{"mailboxes": []string{"Folders/Work", "INBOX"}, "limitPerFolder": 2})
		requireWire(t, f.server, before, false)
		if got := fmt.Sprint(examined(f.server, before)); got != "[Folders/Work INBOX]" {
			t.Fatalf("examined %s, want only the named folders in order", got)
		}
		work, inbox := first.Folders[0], first.Folders[1]
		if folderStatuses(first) != "searched searched" || first.Incomplete || !work.Truncated || !inbox.Truncated || work.NextCursor == "" || inbox.NextCursor == "" ||
			fmt.Sprint(folderUIDs(work), folderUIDs(inbox)) != "[3 2] [5 4]" {
			t.Fatalf("first page = %+v", first)
		}
		// Each row is the search_mail page of its folder.
		for _, row := range first.Folders {
			page := searchPage(t, session, map[string]any{"mailbox": row.Mailbox, "limit": 2})
			if !reflect.DeepEqual(page.Results, row.Results) || page.NextCursor != row.NextCursor {
				t.Fatalf("%s row = %+v, search_mail = %+v", row.Mailbox, row, page)
			}
		}

		// Naming INBOX alone continues it and leaves Folders/Work untouched.
		before = len(f.server.Commands())
		next := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX"}, "limitPerFolder": 2, "cursors": []map[string]string{folderCursor("INBOX", inbox.NextCursor)}})
		if fmt.Sprint(folderUIDs(next.Folders[0])) != "[3 2]" || !next.Folders[0].Truncated || fmt.Sprint(examined(f.server, before)) != "[INBOX]" {
			t.Fatalf("INBOX continuation = %+v, examined %v", next, examined(f.server, before))
		}
		// Folders/Work still continues from its own first page, and INBOX
		// from its second, in one call.
		last := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "limitPerFolder": 2,
			"cursors": []map[string]string{folderCursor("Folders/Work", work.NextCursor), folderCursor("INBOX", next.Folders[0].NextCursor)}})
		if fmt.Sprint(folderUIDs(last.Folders[0]), folderUIDs(last.Folders[1])) != "[1] [1]" || last.Folders[0].Truncated || last.Folders[1].Truncated ||
			last.Folders[0].NextCursor != "" || last.Folders[1].NextCursor != "" || last.Incomplete {
			t.Fatalf("last pages = %+v", last)
		}

		// attachmentNamesIncomplete belongs to the folder whose names were
		// cut, and an absent limit takes 10 per folder.
		named := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "attachmentName": "invoice"})
		if fmt.Sprint(folderUIDs(named.Folders[0]), folderUIDs(named.Folders[1])) != "[4] []" || named.Folders[0].AttachmentNamesIncomplete || !named.Folders[1].AttachmentNamesIncomplete {
			t.Fatalf("named = %+v", named)
		}
		every := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX"}})
		if fmt.Sprint(folderUIDs(every.Folders[0])) != "[5 4 3 2 1]" || every.Folders[0].Truncated {
			t.Fatalf("default limit = %+v", every)
		}
		if slices.Contains(examined(f.server, 0), "Folders/Other") {
			t.Fatal("an unnamed folder was examined")
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("search_folders changed mailbox state")
		}
	})

	// Counting returns each folder's page size and continuation in request
	// order, and a cursor from either mode resumes in the other.
	t.Run("Counts", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		arguments := map[string]any{"mailboxes": []string{"Folders/Work", "INBOX"}, "limitPerFolder": 2}

		// The ordinary page's cursors are the ones the counts carry.
		first := searchFolders(t, session, arguments)
		work, inbox := first.Folders[0].NextCursor, first.Folders[1].NextCursor
		if work == "" || inbox == "" {
			t.Fatalf("first page = %+v", first)
		}
		before := len(f.server.Commands())
		requireFolderCounts(t, session, arguments, false,
			countRow("Folders/Work", "searched", 2, true, work, false), countRow("INBOX", "searched", 2, true, inbox, false))
		requireWire(t, f.server, before, false)

		arguments["limitPerFolder"] = 5
		arguments["cursors"] = []map[string]string{folderCursor("Folders/Work", work), folderCursor("INBOX", inbox)}
		rest := searchFolders(t, session, arguments)
		if fmt.Sprint(folderUIDs(rest.Folders[0]), folderUIDs(rest.Folders[1])) != "[1] [3 2 1]" || rest.Folders[0].Truncated || rest.Folders[1].Truncated {
			t.Fatalf("rest = %+v", rest)
		}
		requireFolderCounts(t, session, arguments, false,
			countRow("Folders/Work", "searched", 1, false, "", false), countRow("INBOX", "searched", 3, false, "", false))
	})

	// A file name past the attachment bound counts zero and says a match may
	// be missing, and a missing mailbox is not counted at all.
	t.Run("CountCoverage", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{MaxAttachmentCount: bridge.Int(2)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		requireFolderCounts(t, session, map[string]any{"mailboxes": []string{"Folders/Work", "Folders/Missing"}, "attachmentName": "invoice"}, true,
			countRow("Folders/Work", "searched", 0, false, "", true), countRow("Folders/Missing", "unavailable", -1, false, "", false))
	})

	// Counting covers all of each adapter page where output shrinking cuts the
	// ordinary one, with that page's cursor and the same Bridge commands.
	t.Run("CountSize", func(t *testing.T) {
		t.Parallel()

		mailbox := func(name string, uidValidity uint32, count int) testkit.MailboxSeed {
			messages := make([]testkit.MessageSeed, count)
			for index := range messages {
				messages[index] = testkit.MessageSeed{UID: uint32(index + 1), Body: selectedBody(fmt.Sprintf("%d %s", index+1, strings.Repeat("s", 9000)), "Synthetic")}
			}
			return testkit.MailboxSeed{Name: name, UIDValidity: uidValidity, Messages: messages}
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{mailbox("INBOX", 8411, 8), mailbox("Archive", 8412, 9)}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		snapshot := f.server.Snapshot()

		// One search_mail page of seven fits the output limit, so its cursor is
		// the adapter's own.
		cursors := map[string]string{}
		for _, name := range []string{"Archive", "INBOX"} {
			page := searchPage(t, session, map[string]any{"mailbox": name, "limit": 7})
			if len(page.Results) != 7 || page.NextCursor == "" {
				t.Fatalf("%s page = %d results, cursor %q", name, len(page.Results), page.NextCursor)
			}
			cursors[name] = page.NextCursor
		}

		arguments := map[string]any{"mailboxes": []string{"Archive", "INBOX"}, "limitPerFolder": 7}
		before := len(f.server.Commands())
		shrunk := searchFolders(t, session, arguments)
		ordinary := commandWords(f.server, before)
		if len(shrunk.Folders[0].Results)+len(shrunk.Folders[1].Results) >= 14 {
			t.Fatal("the ordinary page was not shrunk")
		}
		before = len(f.server.Commands())
		requireFolderCounts(t, session, arguments, false,
			countRow("Archive", "searched", 7, true, cursors["Archive"], false), countRow("INBOX", "searched", 7, true, cursors["INBOX"], false))
		if counted := commandWords(f.server, before); !slices.Equal(counted, ordinary) {
			t.Fatalf("counting sent %q, want %q", counted, ordinary)
		}

		rest := searchFolders(t, session, map[string]any{"mailboxes": []string{"Archive", "INBOX"}, "limitPerFolder": 7,
			"cursors": []map[string]string{folderCursor("Archive", cursors["Archive"]), folderCursor("INBOX", cursors["INBOX"])}})
		if got := fmt.Sprint(folderUIDs(rest.Folders[0]), folderUIDs(rest.Folders[1])); got != "[2 1] [1]" {
			t.Fatalf("rest = %s", got)
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("counting changed mailbox state")
		}
	})

	// Any countsOnly but an exact boolean is refused before Bridge, false
	// answers with the bytes an omitted one does, and search_mail takes none.
	t.Run("CountInput", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		for _, field := range []string{`"countsOnly":null`, `"countsOnly":1`, `"countsOnly":"true"`, `"CountsOnly":true`, `"countsonly":true`} {
			requireToolError(t, callTool(t, session, searchFoldersTool, json.RawMessage(`{"mailboxes":["INBOX"],`+field+`}`)), errInvalidArgument)
		}
		for _, field := range []string{`"countsOnly":true`, `"countsOnly":false`} {
			requireToolError(t, callTool(t, session, "search_mail", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)), errInvalidArgument)
		}
		if commands := f.server.Commands(); len(commands) != 0 {
			t.Fatalf("a refused countsOnly reached Bridge: %+v", commands)
		}

		arguments := map[string]any{"mailboxes": []string{"INBOX", "Folders/Missing"}, "limitPerFolder": 2}
		if omitted := searchFolders(t, session, arguments); fmt.Sprint(folderUIDs(omitted.Folders[0])) != "[5 4]" {
			t.Fatalf("omitted = %+v", omitted)
		}
		want := resultText(t, callTool(t, session, searchFoldersTool, arguments))
		arguments["countsOnly"] = false
		if got := resultText(t, callTool(t, session, searchFoldersTool, arguments)); got != want {
			t.Fatalf("countsOnly false = %s, want %s", got, want)
		}
	})

	// A stale, out-of-bounds, timed-out or skipped row is not counted and
	// keeps the cursor the ordinary mode returns for it.
	t.Run("CountStatuses", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		// A refused EXAMINE whose LIST passes two folders is out of bounds.
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{MaxFolderResults: bridge.Int(2)}, 0)
		server = f.server
		t.Cleanup(release)
		// Only the call's deadline ends the held folder, so the last is skipped.
		session := connectTestClient(t, Options{Mail: f.adapter, folderSearchTimeout: 20 * time.Second, foldersDeadline: 3 * time.Second})

		mailboxes := []string{"INBOX", "Folders/Old", "Folders/Other", "Folders/Slow", "Folders/Work"}
		given := map[string]string{}
		var cursors []map[string]string
		for _, mailbox := range mailboxes {
			given[mailbox] = searchPage(t, session, map[string]any{"mailbox": mailbox, "limit": 1}).NextCursor
			if given[mailbox] == "" {
				t.Fatalf("%s page has no cursor", mailbox)
			}
			cursors = append(cursors, folderCursor(mailbox, given[mailbox]))
		}
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9303); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMailbox("Folders/Other"); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)

		arguments := map[string]any{"mailboxes": mailboxes, "cursors": cursors}
		ordinary := searchFolders(t, session, arguments)
		if got := folderStatuses(ordinary); got != "searched stale_id bounds_exceeded timed_out skipped" || !ordinary.Incomplete {
			t.Fatalf("statuses = %s, incomplete %v", got, ordinary.Incomplete)
		}
		if ordinary.Folders[1].NextCursor != "" || ordinary.Folders[2].NextCursor != given["Folders/Other"] || ordinary.Folders[3].NextCursor != given["Folders/Slow"] || ordinary.Folders[4].NextCursor != given["Folders/Work"] {
			t.Fatalf("rows = %+v", ordinary.Folders)
		}
		rows := []string{countRow("INBOX", "searched", 4, false, "", false)}
		for _, row := range ordinary.Folders[1:] {
			rows = append(rows, countRow(row.Mailbox, row.Status, -1, false, row.NextCursor, false))
		}
		requireFolderCounts(t, session, arguments, true, rows...)
	})

	// Shrinking keeps every row and resumes a shrunk folder just below its
	// last retained result, so following its cursor misses and repeats
	// nothing.
	t.Run("Shrink", func(t *testing.T) {
		t.Parallel()

		mailbox := func(name string, uidValidity uint32, count int) testkit.MailboxSeed {
			messages := make([]testkit.MessageSeed, count)
			for index := range messages {
				messages[index] = testkit.MessageSeed{UID: uint32(index + 1), Body: selectedBody(fmt.Sprintf("%d %s", index+1, strings.Repeat("s", 7000)), "Synthetic")}
			}
			return testkit.MailboxSeed{Name: name, UIDValidity: uidValidity, Messages: messages}
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{mailbox("INBOX", 8401, 8), mailbox("Archive", 8402, 8), mailbox("Large", 8403, 15)}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		shrunk := searchFolders(t, session, map[string]any{"mailboxes": []string{"Archive", "INBOX"}, "limitPerFolder": 8})
		archive, inbox := shrunk.Folders[0], shrunk.Folders[1]
		if folderStatuses(shrunk) != "searched searched" || fmt.Sprint(folderUIDs(archive)) != "[8 7 6 5]" || !archive.Truncated || archive.NextCursor == "" ||
			fmt.Sprint(folderUIDs(inbox)) != "[8 7 6 5 4 3 2 1]" || inbox.Truncated || inbox.NextCursor != "" {
			t.Fatalf("shrunk = %+v", shrunk)
		}
		rest := searchFolders(t, session, map[string]any{"mailboxes": []string{"Archive"}, "limitPerFolder": 8, "cursors": []map[string]string{folderCursor("Archive", archive.NextCursor)}})
		if fmt.Sprint(folderUIDs(rest.Folders[0])) != "[4 3 2 1]" || rest.Folders[0].Truncated {
			t.Fatalf("rest = %+v", rest)
		}

		// Fifteen such results pass the Bridge output budget: search_mail
		// still refuses the page, while a named folder keeps the prefix that
		// fits, and its cursors reach every message once, in order.
		requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "Large", "limit": 15}), errBoundsExceeded)
		large := searchFolders(t, session, map[string]any{"mailboxes": []string{"Large", "INBOX"}, "limitPerFolder": 15})
		if row := large.Folders[0]; folderStatuses(large) != "searched searched" || large.Incomplete || len(row.Results) == 0 || len(row.Results) >= 15 || !row.Truncated || row.NextCursor == "" ||
			len(large.Folders[1].Results) == 0 {
			t.Fatalf("large = %+v", large)
		}
		seen := folderUIDs(large.Folders[0])
		for cursor := large.Folders[0].NextCursor; cursor != ""; {
			if len(seen) > 15 {
				t.Fatalf("Large UIDs %v repeat", seen)
			}
			page := searchFolders(t, session, map[string]any{"mailboxes": []string{"Large"}, "limitPerFolder": 15, "cursors": []map[string]string{folderCursor("Large", cursor)}})
			seen = append(seen, folderUIDs(page.Folders[0])...)
			cursor = page.Folders[0].NextCursor
		}
		if fmt.Sprint(seen) != "[15 14 13 12 11 10 9 8 7 6 5 4 3 2 1]" {
			t.Fatalf("Large UIDs = %v, want each once, newest first", seen)
		}
	})

	// Under a 4096-byte Bridge output bound, a result whose subject alone
	// passes it keeps its identity with its subject halved, so every folder
	// row survives and the folder's cursors still reach each message once.
	t.Run("Oversized", func(t *testing.T) {
		t.Parallel()

		subject := "Oversized " + strings.Repeat("s", 7000)
		messages := []testkit.MessageSeed{
			{UID: 1, Body: selectedBody("Small one", "Synthetic")},
			{UID: 2, Body: selectedBody(subject, "Synthetic")},
			{UID: 3, Body: selectedBody("Small three", "Synthetic")},
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8501, Messages: messages},
			{Name: "Archive", UIDValidity: 8502, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Archived", "Synthetic")}}},
		}}, bridge.BoundsPatch{MaxOutputBytes: bridge.Int(4096)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		// search_mail still refuses the page the large subject cannot fit.
		requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "cursor": searchPage(t, session, map[string]any{"mailbox": "INBOX", "limit": 1}).NextCursor}), errBoundsExceeded)

		var seen []uint32
		arguments := map[string]any{"mailboxes": []string{"Archive", "INBOX"}, "limitPerFolder": 3}
		for range 4 {
			page := searchFolders(t, session, arguments)
			archive, inbox := page.Folders[0], page.Folders[1]
			if folderStatuses(page) != "searched searched" || fmt.Sprint(folderUIDs(archive)) != "[1]" || len(inbox.Results) == 0 {
				t.Fatalf("page = %+v", page)
			}
			for _, item := range inbox.Results {
				if item.UID == 2 && (!item.MetadataTruncated || len(item.Subject) >= len(subject) || !strings.HasPrefix(subject, item.Subject)) {
					t.Fatalf("oversized result = %d-byte subject, metadataTruncated %v", len(item.Subject), item.MetadataTruncated)
				}
			}
			seen = append(seen, folderUIDs(inbox)...)
			if inbox.NextCursor == "" {
				break
			}
			arguments["cursors"] = []map[string]string{folderCursor("INBOX", inbox.NextCursor)}
		}
		if fmt.Sprint(seen) != "[3 2 1]" {
			t.Fatalf("INBOX UIDs = %v, want each once, newest first", seen)
		}
	})

	// Under a 1024-byte Bridge output bound, a result in a folder whose
	// 402-byte name, carried by its ID too, passes the bound even with no
	// subject or sender fails that folder's row alone, keeping its cursor,
	// beside the folders searched before and after it.
	t.Run("Identity", func(t *testing.T) {
		t.Parallel()

		long := "Folders/" + strings.Repeat("n", 394)
		small := func(uid uint32) testkit.MessageSeed {
			return testkit.MessageSeed{UID: uid, Body: selectedBody("Small", "Synthetic")}
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8601, Messages: []testkit.MessageSeed{small(1)}},
			{Name: "Folders", Attributes: []string{`\Noselect`}},
			{Name: long, UIDValidity: 8602, Messages: []testkit.MessageSeed{small(1000), small(90000)}},
			{Name: "Archive", UIDValidity: 8603, Messages: []testkit.MessageSeed{small(1)}},
		}}, bridge.BoundsPatch{MaxOutputBytes: bridge.Int(1024)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		// With UID 90000 gone, the first page walks only empty windows and
		// returns a cursor above UID 1000.
		if err := f.server.RemoveMessage(long, 90000); err != nil {
			t.Fatal(err)
		}
		empty := searchPage(t, session, map[string]any{"mailbox": long})
		if len(empty.Results) != 0 || empty.NextCursor == "" {
			t.Fatalf("empty page = %+v", empty)
		}

		result := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", long, "Archive"}, "cursors": []map[string]string{folderCursor(long, empty.NextCursor)}})
		if got := folderStatuses(result); got != "searched bounds_exceeded searched" || !result.Incomplete {
			t.Fatalf("statuses = %s, incomplete %v", got, result.Incomplete)
		}
		if fmt.Sprint(folderUIDs(result.Folders[0]), folderUIDs(result.Folders[2])) != "[1] [1]" || result.Folders[1].NextCursor != empty.NextCursor {
			t.Fatalf("rows = %+v", result.Folders)
		}
	})

	// A folder whose time runs out after it found a result keeps that
	// result, and its cursor resumes just below it.
	t.Run("Partial", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		release := holdStructures(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter, folderSearchTimeout: time.Second})

		armed.Store(true)
		started := time.Now()
		partial := searchFolders(t, session, map[string]any{"mailboxes": []string{"Folders/Slow", "INBOX"}, "limitPerFolder": 3})
		if elapsed := time.Since(started); elapsed > 4*time.Second {
			t.Fatalf("search_folders took %v; the 1s folder cap did not end the held search", elapsed)
		}
		slow := partial.Folders[0]
		if folderStatuses(partial) != "searched searched" || partial.Incomplete || fmt.Sprint(folderUIDs(slow)) != "[3]" || !slow.Truncated || slow.NextCursor == "" ||
			fmt.Sprint(folderUIDs(partial.Folders[1])) != "[5 4 3]" {
			t.Fatalf("partial = %+v", partial)
		}
		armed.Store(false)
		rest := searchFolders(t, session, map[string]any{"mailboxes": []string{"Folders/Slow"}, "limitPerFolder": 3, "cursors": []map[string]string{folderCursor("Folders/Slow", slow.NextCursor)}})
		if fmt.Sprint(folderUIDs(rest.Folders[0])) != "[2 1]" || rest.Folders[0].Truncated {
			t.Fatalf("rest = %+v", rest)
		}
	})

	// A missing folder, a nonselectable one, a cursor from an older
	// generation and a folder held past its cap each fail their own row,
	// and the searched folder keeps its results.
	t.Run("Statuses", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter, folderSearchTimeout: 300 * time.Millisecond})
		old := searchPage(t, session, map[string]any{"mailbox": "Folders/Old", "limit": 1}).NextCursor
		slow := searchPage(t, session, map[string]any{"mailbox": "Folders/Slow", "limit": 1}).NextCursor

		if err := f.server.ReplaceUIDValidity("Folders/Old", 9303); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMailbox("Folders/Gone"); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)

		before := len(f.server.Commands())
		result := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Gone", "Folders", "Folders/Old", "Folders/Slow"}, "limitPerFolder": 2,
			"cursors": []map[string]string{folderCursor("Folders/Old", old), folderCursor("Folders/Slow", slow)}})
		requireWire(t, f.server, before, false)
		if got := folderStatuses(result); got != "searched unavailable unavailable stale_id timed_out" || !result.Incomplete {
			t.Fatalf("statuses = %s, incomplete %v", got, result.Incomplete)
		}
		if fmt.Sprint(folderUIDs(result.Folders[0])) != "[5 4]" || result.Folders[0].NextCursor == "" {
			t.Fatalf("INBOX row = %+v", result.Folders[0])
		}
		// The held folder keeps its place for a retry; the others have none.
		if result.Folders[4].NextCursor != slow || result.Folders[1].NextCursor != "" || result.Folders[2].NextCursor != "" || result.Folders[3].NextCursor != "" {
			t.Fatalf("rows = %+v", result.Folders)
		}
		// One unavailable folder alone marks the call incomplete.
		missing := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders"}, "limitPerFolder": 1})
		if got := folderStatuses(missing); got != "searched unavailable" || !missing.Incomplete {
			t.Fatalf("statuses = %s, incomplete %v", got, missing.Incomplete)
		}

		// A folder that stops being selectable keeps its cursor, so once it
		// is restored under the same generation it resumes below what was
		// already returned.
		work := searchPage(t, session, map[string]any{"mailbox": "Folders/Work", "limit": 1}).NextCursor
		if err := f.server.SetMailboxAttributes("Folders/Work", `\Noselect`); err != nil {
			t.Fatal(err)
		}
		hidden := searchFolders(t, session, map[string]any{"mailboxes": []string{"Folders/Work"}, "cursors": []map[string]string{folderCursor("Folders/Work", work)}})
		if folderStatuses(hidden) != "unavailable" || !hidden.Incomplete || hidden.Folders[0].NextCursor != work {
			t.Fatalf("hidden = %+v", hidden)
		}
		if err := f.server.SetMailboxAttributes("Folders/Work"); err != nil {
			t.Fatal(err)
		}
		restored := searchFolders(t, session, map[string]any{"mailboxes": []string{"Folders/Work"}, "cursors": []map[string]string{folderCursor("Folders/Work", hidden.Folders[0].NextCursor)}})
		if folderStatuses(restored) != "searched" || fmt.Sprint(folderUIDs(restored.Folders[0])) != "[2 1]" || restored.Incomplete {
			t.Fatalf("restored = %+v", restored)
		}
	})

	// Over a public listener, the call's read budget running out while a
	// folder is held times it out and skips every later folder, unread,
	// keeping its cursor.
	t.Run("Budget", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		t.Cleanup(release)
		// Under the 4s folder cap, so only the budget ends the held search.
		budget := 2500
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{ReadTimeoutMs: &budget}, nil, 0, threadReadAccess)
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")
		old := searchPage(t, session, map[string]any{"mailbox": "Folders/Old", "limit": 1}).NextCursor
		armed.Store(true)

		before := len(server.Commands())
		result := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Slow", "Folders/Old"}, "limitPerFolder": 1,
			"cursors": []map[string]string{folderCursor("Folders/Old", old)}})
		if got := folderStatuses(result); got != "searched timed_out skipped" || !result.Incomplete || result.Folders[2].NextCursor != old || result.Folders[1].NextCursor != "" {
			t.Fatalf("result = %+v", result)
		}
		if got := fmt.Sprint(examined(server, before)); got != "[INBOX Folders/Slow]" {
			t.Fatalf("examined %s; a skipped folder was searched", got)
		}
	})

	// Over stdio, which sets no deadline, the call's own read deadline ends
	// a held folder and skips the rest.
	t.Run("Deadline", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter, folderSearchTimeout: 3 * time.Second, foldersDeadline: 800 * time.Millisecond})
		armed.Store(true)

		before := len(f.server.Commands())
		started := time.Now()
		result := searchFolders(t, session, map[string]any{"mailboxes": []string{"Folders/Slow", "INBOX"}})
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("search_folders took %v past its 800ms deadline", elapsed)
		}
		if got := folderStatuses(result); got != "timed_out skipped" || !result.Incomplete {
			t.Fatalf("statuses = %s, incomplete %v", got, result.Incomplete)
		}
		if slices.Contains(examined(f.server, before), "INBOX") {
			t.Fatal("a folder after the deadline was searched")
		}
	})

	// Every malformed selection, filter or cursor is refused before any
	// Bridge command.
	t.Run("Arguments", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		inbox := searchPage(t, session, map[string]any{"mailbox": "INBOX", "limit": 1}).NextCursor
		unread := searchPage(t, session, map[string]any{"mailbox": "INBOX", "limit": 1, "unreadOnly": true}).NextCursor
		work := searchPage(t, session, map[string]any{"mailbox": "Folders/Work", "limit": 1}).NextCursor
		forged := []byte(work)
		forged[len(forged)/2] ^= 1
		six := []string{"INBOX", "Folders/Work", "Folders/Old", "Folders/Slow", "Folders/Gone", "Folders/Other"}

		cursors := func(entries ...map[string]string) map[string]any {
			return map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "cursors": entries}
		}
		for _, arguments := range []any{
			`{}`, `{"mailboxes":null}`, `{"mailboxes":[]}`, `{"mailboxes":"INBOX"}`, `{"Mailboxes":["INBOX"]}`, `{"mailboxes":["INBOX"],"mailbox":"INBOX"}`,
			`{"mailboxes":["INBOX"],"limit":1}`, `{"mailboxes":["INBOX"],"cursor":"` + inbox + `"}`, `{"mailboxes":["INBOX"],"limitPerFolder":0}`,
			map[string]any{"mailboxes": six}, map[string]any{"mailboxes": []string{"INBOX", "INBOX"}}, map[string]any{"mailboxes": []string{"INBOX", "inbox"}},
			map[string]any{"mailboxes": []string{"Inbox", "Folders/Work", "INBOX"}}, map[string]any{"mailboxes": []string{""}}, map[string]any{"mailboxes": []string{" "}},
			map[string]any{"mailboxes": []string{"Folders/\tWork"}}, map[string]any{"mailboxes": []string{strings.Repeat("m", maxMailboxArgumentBytes+1)}},
			map[string]any{"mailboxes": []string{"INBOX"}, "subject": strings.Repeat("s", maxSearchTermBytes+1)}, map[string]any{"mailboxes": []string{"INBOX"}, "since": "yesterday"},
			map[string]any{"mailboxes": []string{"INBOX"}, "sender": "a", "senderAny": []string{"b", "c"}}, map[string]any{"mailboxes": []string{"INBOX"}, "text": ""},
			map[string]any{"mailboxes": []string{"INBOX"}, "attachmentName": "a", "hasAttachments": false},
			cursors(), cursors(folderCursor("Folders/Work", work), folderCursor("Folders/Work", work)), cursors(folderCursor("Folders/Old", work)),
			cursors(folderCursor("inbox", inbox)), cursors(folderCursor("INBOX", "")), cursors(map[string]string{"mailbox": "INBOX"}),
			cursors(map[string]string{"mailbox": "INBOX", "cursor": inbox, "limit": "1"}), cursors(map[string]string{"Mailbox": "INBOX", "cursor": inbox}),
			cursors(folderCursor("INBOX", strings.Repeat("c", maxMessageIDArgumentBytes+1))),
			// A wrong-folder, a forged and a filter-mismatched cursor, each
			// after a valid one.
			cursors(folderCursor("INBOX", inbox), folderCursor("Folders/Work", inbox)),
			cursors(folderCursor("INBOX", inbox), folderCursor("Folders/Work", string(forged))),
			map[string]any{"mailboxes": []string{"Folders/Work", "INBOX"}, "unreadOnly": true, "cursors": []map[string]string{folderCursor("Folders/Work", work), folderCursor("INBOX", inbox)}},
			map[string]any{"mailboxes": []string{"Folders/Work", "INBOX"}, "cursors": []map[string]string{folderCursor("Folders/Work", work), folderCursor("INBOX", unread)}},
		} {
			raw, ok := arguments.(string)
			if !ok {
				encoded, err := json.Marshal(arguments)
				if err != nil {
					t.Fatal(err)
				}
				raw = string(encoded)
			}
			before := len(f.server.Commands())
			if _, code := runSearchFolders(t.Context(), Options{Mail: f.adapter}, json.RawMessage(raw)); code != errInvalidArgument {
				t.Fatalf("%.200s returned %q, want %q", raw, code, errInvalidArgument)
			}
			if len(f.server.Commands()) != before {
				t.Fatalf("%.200s reached Bridge", raw)
			}
		}

		// The same cursors are accepted for their own folder and filters.
		result := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "limitPerFolder": 1,
			"cursors": []map[string]string{folderCursor("Folders/Work", work), folderCursor("INBOX", inbox)}})
		if fmt.Sprint(folderUIDs(result.Folders[0]), folderUIDs(result.Folders[1])) != "[4] [2]" {
			t.Fatalf("result = %+v", result)
		}
	})

	// Over HTTP, a bearer without mail.read cannot call it, a grant
	// revoked between two folders fails the call before the second is
	// examined, and one revoked during the last folder, with no later lease
	// to recheck it, fails the call without its rows.
	t.Run("Grants", func(t *testing.T) {
		t.Parallel()

		var revoked, armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		options.BeforeUIDFetch = func() {
			if armed.Load() {
				revoked.Store(true)
			}
		}
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, func(token string) (owneroauth.BearerAccess, bool) {
			access, ok := authorizeGroupToken(token)
			return access, ok && !revoked.Load()
		})
		reader := seenClient(t, endpoint, "reader.test", "2026-07-28")
		organizer := seenClient(t, endpoint, "organize.test", "2026-07-28")

		before := len(server.Commands())
		requireToolError(t, callTool(t, organizer, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX"}}), errAccessDenied)
		if len(server.Commands()) != before {
			t.Fatal("an ungranted call reached Bridge")
		}

		armed.Store(true)
		requireToolError(t, callTool(t, reader, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}}), errAccessDenied)
		if got := fmt.Sprint(examined(server, before)); got != "[INBOX]" {
			t.Fatalf("examined %s after the grant was revoked", got)
		}

		revoked.Store(false)
		requireToolError(t, callTool(t, reader, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX"}}), errAccessDenied)
	})

	// A session that reopens as another login between two folders fails
	// the call before any command runs under that login, so no result
	// combines two accounts.
	t.Run("Login", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		options.BeforeUIDFetch = func() {
			if armed.CompareAndSwap(true, false) {
				if err := f.login("other@croton.test"); err != nil {
					panic(err)
				}
				if _, err := f.server.InjectFault(testkit.MutationFault{Command: "EXAMINE"}); err != nil {
					panic(err)
				}
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		// The session logs in before the call.
		searchPage(t, session, map[string]any{"mailbox": "INBOX", "limit": 1})

		before := len(f.server.Commands())
		armed.Store(true)
		requireToolError(t, callTool(t, session, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work", "Folders/Old"}}), errStaleID)
		commands := f.server.Commands()[before:]
		last := slices.IndexFunc(commands, func(command testkit.Command) bool { return command.Name == "LOGIN" })
		if last < 0 || slices.ContainsFunc(commands[last:], func(command testkit.Command) bool { return command.Name == "EXAMINE" || command.Name == "UID" }) {
			t.Fatalf("a command ran under the other login: %v", examined(f.server, before))
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work]" {
			t.Fatalf("examined %s, want the first folder, then the dropped EXAMINE", got)
		}
	})

	// Another Bridge connection that logs in as another login during the last
	// folder's search, with no later session to refuse, fails the call without
	// its rows or cursors.
	t.Run("OtherLogin", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		options.BeforeUIDFetch = func() {
			if lastExamined(f.server) == "Folders/Work" && armed.CompareAndSwap(true, false) {
				if err := f.login("other@croton.test"); err != nil {
					panic(err)
				}
				if _, err := f.adapter.ListFolders(context.Background()); err != nil {
					panic(err)
				}
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		before := len(f.server.Commands())
		armed.Store(true)
		requireToolError(t, callTool(t, session, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "limitPerFolder": 1}), errStaleID)
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work]" {
			t.Fatalf("examined %s, want both folders", got)
		}
	})

	// A structure batch that fails reconnects within the page. A folder
	// removed by then is unavailable and keeps its cursor beside the rows
	// searched before it; a login changed by then fails the whole call.
	t.Run("Reconnect", func(t *testing.T) {
		t.Parallel()

		// Removing Folders/Work before its first structure FETCH of more
		// than one UID answers that FETCH NO.
		start := func(change func(*threadSentFixture) error) (*threadSentFixture, *atomic.Bool) {
			var armed atomic.Bool
			var f *threadSentFixture
			options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
			options.BeforeUIDFetch = func() {
				commands := f.server.Commands()
				raw := strings.ToUpper(commands[len(commands)-1].Raw)
				if lastExamined(f.server) == "Folders/Work" && strings.Contains(raw, "BODYSTRUCTURE") && strings.Contains(raw, ":") && armed.CompareAndSwap(true, false) {
					if err := change(f); err != nil {
						panic(err)
					}
					if err := f.server.RemoveMailbox("Folders/Work"); err != nil {
						panic(err)
					}
				}
			}
			f = newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
			return f, &armed
		}

		f, armed := start(func(*threadSentFixture) error { return nil })
		session := connectTestClient(t, Options{Mail: f.adapter})
		for range 2 {
			if _, err := f.server.InsertMessage("Folders/Work", testkit.MessageSeed{Body: selectedBody("Work more", "Synthetic work more body")}); err != nil {
				t.Fatal(err)
			}
		}
		work := searchPage(t, session, map[string]any{"mailbox": "Folders/Work", "limit": 1}).NextCursor
		before := len(f.server.Commands())
		armed.Store(true)
		removed := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "cursors": []map[string]string{folderCursor("Folders/Work", work)}})
		if folderStatuses(removed) != "searched unavailable" || !removed.Incomplete || fmt.Sprint(folderUIDs(removed.Folders[0])) != "[5 4 3 2 1]" || removed.Folders[1].NextCursor != work {
			t.Fatalf("removed = %+v", removed)
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work Folders/Work]" {
			t.Fatalf("examined %s, want the first folder, then the second and its reopening", got)
		}

		f, armed = start(func(f *threadSentFixture) error { return f.login("other@croton.test") })
		session = connectTestClient(t, Options{Mail: f.adapter})
		searchPage(t, session, map[string]any{"mailbox": "INBOX", "limit": 1})
		before = len(f.server.Commands())
		armed.Store(true)
		requireToolError(t, callTool(t, session, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}}), errStaleID)
		commands := f.server.Commands()[before:]
		last := slices.IndexFunc(commands, func(command testkit.Command) bool { return command.Name == "LOGIN" })
		if last < 0 || slices.ContainsFunc(commands[last:], func(command testkit.Command) bool { return command.Name == "EXAMINE" || command.Name == "LIST" }) {
			t.Fatalf("a command ran under the other login: %v", commands)
		}
	})

	// A refused EXAMINE whose LIST passes its two-folder bound establishes
	// neither that the folder is missing nor that it is selectable, at the
	// page's first EXAMINE or at its reopening, so that folder alone is
	// bounds_exceeded, keeping its cursor beside the folders searched around
	// it.
	t.Run("ListBounds", func(t *testing.T) {
		t.Parallel()

		// Removing Folders/Work before its first structure FETCH of more
		// than one UID answers that FETCH NO.
		var armed atomic.Bool
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		options.BeforeUIDFetch = func() {
			commands := f.server.Commands()
			raw := strings.ToUpper(commands[len(commands)-1].Raw)
			if lastExamined(f.server) == "Folders/Work" && strings.Contains(raw, "BODYSTRUCTURE") && strings.Contains(raw, ":") && armed.CompareAndSwap(true, false) {
				if err := f.server.RemoveMailbox("Folders/Work"); err != nil {
					panic(err)
				}
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{MaxFolderResults: bridge.Int(2)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		gone := searchPage(t, session, map[string]any{"mailbox": "Folders/Other", "limit": 1}).NextCursor
		if err := f.server.RemoveMailbox("Folders/Other"); err != nil {
			t.Fatal(err)
		}

		before := len(f.server.Commands())
		result := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Other", "Folders/Old"}, "cursors": []map[string]string{folderCursor("Folders/Other", gone)}})
		if got := folderStatuses(result); got != "searched bounds_exceeded searched" || !result.Incomplete || result.Folders[1].NextCursor != gone {
			t.Fatalf("result = %+v", result)
		}
		if fmt.Sprint(folderUIDs(result.Folders[0]), folderUIDs(result.Folders[2])) != "[5 4 3 2 1] [3 2 1]" || !listed(f.server, before) {
			t.Fatalf("rows = %+v", result.Folders)
		}

		for range 2 {
			if _, err := f.server.InsertMessage("Folders/Work", testkit.MessageSeed{Body: selectedBody("Work more", "Synthetic work more body")}); err != nil {
				t.Fatal(err)
			}
		}
		work := searchPage(t, session, map[string]any{"mailbox": "Folders/Work", "limit": 1}).NextCursor
		before = len(f.server.Commands())
		armed.Store(true)
		reopened := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}, "cursors": []map[string]string{folderCursor("Folders/Work", work)}})
		if folderStatuses(reopened) != "searched bounds_exceeded" || !reopened.Incomplete || fmt.Sprint(folderUIDs(reopened.Folders[0])) != "[5 4 3 2 1]" || reopened.Folders[1].NextCursor != work {
			t.Fatalf("reopened = %+v", reopened)
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work Folders/Work]" {
			t.Fatalf("examined %s, want the first folder, then the second and its reopening", got)
		}
	})

	// The caller's cancellation, during a search or the last grant check, and a
	// Bridge failure that a replay does not cure each fail the whole call,
	// keeping no folder searched before it.
	t.Run("Failure", func(t *testing.T) {
		t.Parallel()

		var armed, drop atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		// Once a structure is read, the next EXAMINE and its replay drop.
		slow := options.BeforeUIDFetch
		options.BeforeUIDFetch = func() {
			commands := server.Commands()
			if strings.Contains(strings.ToUpper(commands[len(commands)-1].Raw), "BODYSTRUCTURE") && drop.CompareAndSwap(true, false) {
				for range 2 {
					if _, err := server.InjectFault(testkit.MutationFault{Command: "EXAMINE"}); err != nil {
						panic(err)
					}
				}
			}
			slow()
		}
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter})
		armed.Store(true)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		before := len(f.server.Commands())
		go func() {
			for !slices.Contains(examined(f.server, before), "Folders/Slow") {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		arguments, err := json.Marshal(map[string]any{"mailboxes": []string{"INBOX", "Folders/Slow", "Folders/Work"}})
		if err != nil {
			t.Fatal(err)
		}
		if result, code := runSearchFolders(ctx, Options{Mail: f.adapter}, arguments); code != errCanceled || result != nil {
			t.Fatalf("a canceled call returned %v, %q", result, code)
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Slow]" {
			t.Fatalf("examined %s after cancellation", got)
		}

		// Each folder's lease checks the grant, then the call checks it once
		// more.
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		checks := 0
		ctx = bridge.WithReadAdmission(ctx, func() bool {
			if checks++; checks == 3 {
				cancel()
			}
			return true
		})
		if result, code := runSearchFolders(ctx, Options{Mail: f.adapter}, json.RawMessage(`{"mailboxes":["INBOX","Folders/Work"]}`)); code != errCanceled || result != nil || checks != 3 {
			t.Fatalf("a call canceled in its last grant check returned %v, %q after %d checks", result, code, checks)
		}

		before = len(f.server.Commands())
		drop.Store(true)
		requireToolError(t, callTool(t, session, searchFoldersTool, map[string]any{"mailboxes": []string{"INBOX", "Folders/Work"}}), errUnavailable)
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work Folders/Work]" {
			t.Fatalf("examined %s, want the first folder, then the second's dropped EXAMINE and replay", got)
		}
	})
}
