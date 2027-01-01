package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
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
// second to return exactly the IDs and page markers of the first.
func searchIDs(t *testing.T, session *mcp.ClientSession, arguments map[string]any) (wireNameSearch, wireSearchIDs) {
	t.Helper()
	var page wireNameSearch
	callJSON(t, session, "search_mail", arguments, &page)
	ids := make([]string, 0, len(page.Results))
	for _, item := range page.Results {
		ids = append(ids, `"`+item.ID+`"`)
	}
	want := `{"messageIds":[` + strings.Join(ids, ",") + `]`
	if page.Truncated {
		want += `,"truncated":true`
	}
	if page.NextCursor != "" {
		want += `,"nextCursor":"` + page.NextCursor + `"`
	}
	if page.AttachmentNamesIncomplete {
		want += `,"attachmentNamesIncomplete":true`
	}
	want += `}`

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
		if got := nameResultUIDs(page); !slices.Equal(got, []uint32{3, 2}) || !page.Truncated || page.NextCursor == "" {
			t.Fatalf("page = UIDs %v, truncated %v, cursor %q; want [3 2] and a cursor", got, page.Truncated, page.NextCursor)
		}
		requireWire(t, f.server, 0, false)

		// On one open session both modes send the same commands.
		before := len(f.server.Commands())
		callTool(t, session, "search_mail", arguments)
		ordinary := commandWords(f.server.Commands()[before:])
		arguments["idsOnly"] = true
		before = len(f.server.Commands())
		callTool(t, session, "search_mail", arguments)
		if got := commandWords(requireWire(t, f.server, before, false)); !slices.Equal(got, ordinary) {
			t.Fatalf("idsOnly sent %q, want %q", got, ordinary)
		}

		if rows, truncated := findSelected(t, session, "order 1042", projected.MessageIDs...); rows != "ok:found ok:not_found" || truncated {
			t.Fatalf("get_messages = %q, truncated %v; want found then not_found", rows, truncated)
		}
		requireWire(t, f.server, 0, true)
		if got := f.server.Snapshot(); !reflect.DeepEqual(got, flags) {
			t.Fatalf("mailboxes = %+v, want %+v", got, flags)
		}
	})

	// A page the output limit shrinks keeps the same IDs and continuation in
	// both modes, and its cursor resumes either mode.
	t.Run("Resume", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{longSubjectMailbox("INBOX", 8402, 120, 3000)}}, bridge.BoundsPatch{MaxOutputBytes: bridge.Int(400000)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		for _, idsFirst := range []bool{false, true} {
			arguments := map[string]any{"mailbox": "INBOX", "subject": "sss", "limit": 50}
			var got []string
			var want []uint32
			shrunk, cursor := false, ""
			for calls, idsOnly := 0, idsFirst; ; calls, idsOnly = calls+1, !idsOnly {
				if calls == 20 {
					t.Fatal("pages did not finish")
				}
				page, projected := searchIDs(t, session, arguments)
				shrunk = shrunk || len(page.Results) < 50 && page.Truncated
				want = append(want, nameResultUIDs(page)...)
				next := page.NextCursor
				if idsOnly {
					got, next = append(got, projected.MessageIDs...), projected.NextCursor
				} else {
					for _, item := range page.Results {
						got = append(got, item.ID)
					}
				}
				if next == "" {
					break
				}
				arguments["cursor"], cursor = next, next
			}
			for index, uid := range want {
				if uid != uint32(120-index) {
					t.Fatalf("UID %d at %d, want %d", uid, index, 120-index)
				}
			}
			if slices.Sort(got); len(want) != 120 || len(slices.Compact(got)) != 120 || !shrunk {
				t.Fatalf("pages held %d messages (shrunk %v), want each of 120 once", len(want), shrunk)
			}

			before := len(f.server.Commands())
			for _, idsOnly := range []bool{false, true} {
				requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "subject": "ss", "limit": 50, "cursor": cursor, "idsOnly": idsOnly}), errInvalidArgument)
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
		for mailbox, want := range map[string]string{
			"Folders/Empty": `{"messageIds":[]}`,
			"INBOX":         `{"messageIds":[],"attachmentNamesIncomplete":true}`,
		} {
			arguments := map[string]any{"mailbox": mailbox, "attachmentName": "receipt.pdf"}
			searchIDs(t, session, arguments)
			arguments["idsOnly"] = true
			if got := resultText(t, callTool(t, session, "search_mail", arguments)); got != want {
				t.Fatalf("idsOnly in %s = %s, want %s", mailbox, got, want)
			}
		}
	})

	// Any idsOnly but an exact boolean is refused before Bridge, false answers
	// with the bytes an omitted one does, and no other tool has it.
	t.Run("Input", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: folderSearchMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})

		listed, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
		if err != nil {
			t.Fatal(err)
		}
		advertised := map[string]string{}
		for _, tool := range listed.Tools {
			encoded, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(encoded, &schema); err != nil {
				t.Fatal(err)
			}
			if property, ok := schema.Properties["idsOnly"]; ok {
				advertised[tool.Name] = string(property)
			}
		}
		if want := map[string]string{"search_mail": `{"type":"boolean"}`}; !maps.Equal(advertised, want) {
			t.Fatalf("idsOnly is advertised as %v, want %v", advertised, want)
		}

		for _, field := range []string{`"idsOnly":null`, `"idsOnly":1`, `"idsOnly":"true"`, `"IdsOnly":true`, `"idsonly":false`, `"idsOnly":true,"Limit":2`} {
			requireToolError(t, callTool(t, session, "search_mail", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)), errInvalidArgument)
		}
		for _, idsOnly := range []bool{false, true} {
			requireToolError(t, callTool(t, session, searchFoldersTool, json.RawMessage(fmt.Sprintf(`{"mailboxes":["INBOX"],"idsOnly":%t}`, idsOnly))), errInvalidArgument)
		}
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
