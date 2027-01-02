package mcpserver

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type wireSearchIDs struct {
	MessageIDs []string `json:"messageIds"`
	NextCursor string   `json:"nextCursor"`
}

// searchIDs calls search_mail as given, then with idsOnly, and requires the
// second to return exactly the IDs and page markers of the first. It returns
// both decoded responses.
func searchIDs(t *testing.T, session *mcp.ClientSession, arguments map[string]any) (wireNameSearch, wireSearchIDs) {
	t.Helper()
	ordinary := callTool(t, session, "search_mail", arguments)
	var page wireNameSearch
	decodeResult(t, ordinary, &page)
	ids := make([]string, 0, len(page.Results))
	for _, item := range page.Results {
		ids = append(ids, item.ID)
	}
	encoded, _ := json.Marshal(ids)
	// The page markers follow the results array.
	text := resultText(t, ordinary)
	want := `{"messageIds":` + string(encoded) + text[strings.LastIndex(text, "]")+1:]

	arguments = maps.Clone(arguments)
	arguments["idsOnly"] = true
	called := callTool(t, session, "search_mail", arguments)
	if got := resultText(t, called); called.IsError || got != want {
		t.Fatalf("idsOnly = %.2000s, want %.2000s", got, want)
	}
	var projected wireSearchIDs
	decodeResult(t, called, &projected)
	return page, projected
}

func TestSearchMailIDs(t *testing.T) {
	t.Parallel()

	// The returned IDs go to get_messages unchanged; the search reads what
	// the ordinary one does and no call changes a flag.
	t.Run("Handoff", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8401, Messages: []testkit.MessageSeed{
			{UID: 1, Body: selectedBody("Receipt one", "Synthetic order 1040")},
			{UID: 2, Flags: []string{`\Seen`}, Body: selectedBody("Receipt two", "Synthetic order 1041")},
			{UID: 3, Body: selectedBody("Receipt three", "Synthetic order 1042")},
			{UID: 4, Body: selectedBody("Unrelated", "Synthetic order 1042")},
		}}}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		flags := f.server.Snapshot()

		arguments := map[string]any{"mailbox": "INBOX", "subject": "Receipt", "limit": 2}
		page, projected := searchIDs(t, session, arguments)
		requireWire(t, f.server, 0, false)
		if got := nameResultUIDs(page); !slices.Equal(got, []uint32{3, 2}) || !page.Truncated || page.NextCursor == "" {
			t.Fatalf("page = UIDs %v, truncated %v, cursor %q; want [3 2] and a cursor", got, page.Truncated, page.NextCursor)
		}

		// On one open session both modes send the same commands.
		var sent [][]string
		for _, idsOnly := range []bool{false, true} {
			arguments["idsOnly"] = idsOnly
			before := len(f.server.Commands())
			callTool(t, session, "search_mail", arguments)
			sent = append(sent, commandWords(requireWire(t, f.server, before, false)))
		}
		if !slices.Equal(sent[0], sent[1]) {
			t.Fatalf("idsOnly sent %q, want %q", sent[1], sent[0])
		}

		if rows, truncated := findSelected(t, session, "order 1042", projected.MessageIDs...); rows != "ok:found ok:not_found" || truncated {
			t.Fatalf("get_messages = %q, truncated %v; want found then not_found", rows, truncated)
		}
		if got := f.server.Snapshot(); !reflect.DeepEqual(got, flags) {
			t.Fatalf("mailboxes = %+v, want %+v", got, flags)
		}
	})

	// A page the output limit shrinks keeps the same IDs and continuation in
	// both modes, and its cursor resumes either mode.
	t.Run("Resume", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{longSubjectMailbox("INBOX", 8402, 60, 3000)}}, bridge.BoundsPatch{MaxOutputBytes: bridge.Int(400000)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		// Each page follows the cursor of the mode it is in, and the modes
		// alternate, from either one, until no cursor is left.
		for _, idsOnly := range []bool{false, true} {
			arguments := map[string]any{"mailbox": "INBOX", "subject": "sss", "limit": 50}
			var uids []uint32
			cursor := ""
			for pages := 1; ; pages++ {
				page, projected := searchIDs(t, session, arguments)
				if pages == 1 && len(page.Results) >= 50 {
					t.Fatalf("page holds %d results, want a shrunk page", len(page.Results))
				}
				next := page.NextCursor
				if idsOnly {
					next = projected.NextCursor
					byID := map[string]uint32{}
					for _, item := range page.Results {
						byID[item.ID] = item.UID
					}
					for _, id := range projected.MessageIDs {
						uids = append(uids, byID[id])
					}
				} else {
					uids = append(uids, nameResultUIDs(page)...)
				}
				if next == "" {
					if pages < 3 || len(projected.MessageIDs) == 0 {
						t.Fatalf("search ended on page %d with %d IDs, want a nonempty page past the second", pages, len(projected.MessageIDs))
					}
					break
				}
				if pages == 20 {
					t.Fatal("pages did not finish")
				}
				arguments["cursor"], cursor, idsOnly = next, next, !idsOnly
			}
			var want []uint32
			for uid := uint32(60); uid > 0; uid-- {
				want = append(want, uid)
			}
			if !slices.Equal(uids, want) {
				t.Fatalf("pages held UIDs %v, want 60 to 1 once each", uids)
			}

			before := len(f.server.Commands())
			for _, refused := range []bool{false, true} {
				requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "subject": "ss", "limit": 50, "cursor": cursor, "idsOnly": refused}), errInvalidArgument)
			}
			if commands := f.server.Commands()[before:]; len(commands) != 0 {
				t.Fatalf("a changed filter reached Bridge: %+v", commands)
			}
		}

		// A page the ordinary search refuses is refused, though its ID fits.
		wide := identity("wide", 7)
		wide.Mailbox = strings.Repeat("m", maxToolResultBytes)
		session = connectTestClient(t, Options{Mail: &fakeMail{searched: []bridge.MessageMetadata{wide}}})
		for _, idsOnly := range []bool{false, true} {
			requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "idsOnly": idsOnly}), errBoundsExceeded)
		}
	})

	// An empty page is an empty array, and only the page that left a file name
	// unseen says so.
	t.Run("Coverage", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{RefuseEmptyUIDSearch: true, Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8403, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Synthetic", "Synthetic", "a.bin", "b.bin", "receipt.pdf")}}},
			{Name: "Folders/Empty", UIDValidity: 8404},
		}}, bridge.BoundsPatch{MaxAttachmentCount: bridge.Int(2)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		for mailbox, incomplete := range map[string]bool{"Folders/Empty": false, "INBOX": true} {
			page, _ := searchIDs(t, session, map[string]any{"mailbox": mailbox, "attachmentName": "receipt.pdf"})
			if len(page.Results) != 0 || page.AttachmentNamesIncomplete != incomplete {
				t.Fatalf("%s = %+v, want no results and incomplete %v", mailbox, page, incomplete)
			}
		}
	})

	// Any idsOnly but an exact boolean is refused before Bridge, false answers
	// with the bytes an omitted one does, and only get_thread and
	// check_inbox_arrivals also take it.
	t.Run("Input", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
		if err != nil {
			t.Fatal(err)
		}
		advertised := map[string]any{}
		for _, tool := range listed.Tools {
			properties, _ := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			if property, ok := properties["idsOnly"]; ok {
				advertised[tool.Name] = property
			}
		}
		if want := map[string]any{"search_mail": map[string]any{"type": "boolean"}, "get_thread": map[string]any{"type": "boolean"}, checkInboxArrivalsTool: map[string]any{"type": "boolean"}}; !reflect.DeepEqual(advertised, want) {
			t.Fatalf("idsOnly is advertised as %v, want %v", advertised, want)
		}

		for _, field := range []string{`"idsOnly":null`, `"idsOnly":1`, `"idsOnly":0`, `"idsOnly":"true"`, `"IdsOnly":true`, `"idsonly":false`} {
			requireToolError(t, callTool(t, session, "search_mail", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)), errInvalidArgument)
		}
		requireToolError(t, callTool(t, session, searchFoldersTool, json.RawMessage(`{"mailboxes":["INBOX"],"idsOnly":true}`)), errInvalidArgument)
		if commands := f.server.Commands(); len(commands) != 0 {
			t.Fatalf("a refused idsOnly reached Bridge: %+v", commands)
		}

		// A limit spelled in another case is accepted without idsOnly, so it is
		// with it.
		for _, limit := range []string{"limit", "Limit"} {
			arguments := `{"mailbox":"INBOX","` + limit + `":2`
			page, _ := searchIDs(t, session, map[string]any{"mailbox": "INBOX", limit: 2})
			want := resultText(t, callTool(t, session, "search_mail", json.RawMessage(arguments+`}`)))
			if got := resultText(t, callTool(t, session, "search_mail", json.RawMessage(arguments+`,"idsOnly":false}`))); got != want || len(page.Results) != 2 {
				t.Fatalf("idsOnly false with %s = %s, want %s", limit, got, want)
			}
		}
	})
}
