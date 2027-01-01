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

// searchIDs calls search_mail as given, then with idsOnly, and requires the
// second to return exactly the IDs and page markers of the first. It returns
// that page and its IDs.
func searchIDs(t *testing.T, session *mcp.ClientSession, arguments map[string]any) (wireNameSearch, []string) {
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
	return page, ids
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
		page, ids := searchIDs(t, session, arguments)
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

		if rows, truncated := findSelected(t, session, "order 1042", ids...); rows != "ok:found ok:not_found" || truncated {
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

		arguments := map[string]any{"mailbox": "INBOX", "subject": "sss", "limit": 50}
		page, _ := searchIDs(t, session, arguments)
		if len(page.Results) >= 50 || page.NextCursor == "" {
			t.Fatalf("page holds %d results with cursor %q, want a shrunk page", len(page.Results), page.NextCursor)
		}
		arguments["cursor"] = page.NextCursor
		searchIDs(t, session, arguments)

		arguments["subject"], arguments["idsOnly"] = "ss", true
		before := len(f.server.Commands())
		requireToolError(t, callTool(t, session, "search_mail", arguments), errInvalidArgument)
		if commands := f.server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a changed filter reached Bridge: %+v", commands)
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
	// with the bytes an omitted one does, and search_folders does not take it.
	t.Run("Input", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		for tool, want := range map[string]any{"search_mail": map[string]any{"type": "boolean"}, searchFoldersTool: nil} {
			properties := listedTool(t, session, tool).InputSchema.(map[string]any)["properties"].(map[string]any)
			if got := properties["idsOnly"]; !reflect.DeepEqual(got, want) {
				t.Fatalf("%s advertises idsOnly as %v, want %v", tool, got, want)
			}
		}

		for _, field := range []string{`"idsOnly":null`, `"idsOnly":"true"`, `"idsonly":false`, `"idsOnly":true,"Limit":2`} {
			requireToolError(t, callTool(t, session, "search_mail", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)), errInvalidArgument)
		}
		requireToolError(t, callTool(t, session, searchFoldersTool, json.RawMessage(`{"mailboxes":["INBOX"],"idsOnly":true}`)), errInvalidArgument)
		if commands := f.server.Commands(); len(commands) != 0 {
			t.Fatalf("a refused idsOnly reached Bridge: %+v", commands)
		}

		arguments := map[string]any{"mailbox": "INBOX", "limit": 2}
		want := resultText(t, callTool(t, session, "search_mail", arguments))
		arguments["idsOnly"] = false
		if got := resultText(t, callTool(t, session, "search_mail", arguments)); got != want || !strings.Contains(got, `"results":[{`) {
			t.Fatalf("idsOnly false = %s, want %s", got, want)
		}
	})
}
