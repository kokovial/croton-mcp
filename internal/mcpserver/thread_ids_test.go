package mcpserver

import (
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

// threadIDs calls get_thread as given, then with idsOnly. The second answer
// must be exactly the first one's node keys, truncated, statuses and
// omissions, for the same commands. It returns both, the second as text.
func threadIDs(t *testing.T, server *testkit.Server, session *mcp.ClientSession, arguments map[string]any) (getThreadResult, string) {
	t.Helper()
	call := func(arguments map[string]any) (*mcp.CallToolResult, []string) {
		before := len(server.Commands())
		result := callTool(t, session, "get_thread", arguments)
		return result, commandWords(requireWire(t, server, before, false))
	}

	result, want := call(arguments)
	var thread getThreadResult
	var fields map[string]json.RawMessage
	decodeResult(t, result, &thread)
	decodeResult(t, result, &fields)
	keys := make([]string, 0, len(thread.Nodes))
	for _, node := range thread.Nodes {
		keys = append(keys, node.Key)
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	ids := fmt.Sprintf(`{"messageIds":%s,"truncated":%t`, encoded, thread.Truncated)
	for _, key := range []string{"sentStatus", "extraFolderStatuses", "unavailableMembers"} {
		if value, ok := fields[key]; ok {
			ids += fmt.Sprintf(`,%q:%s`, key, value)
		}
	}
	ids += "}"

	arguments = maps.Clone(arguments)
	arguments["idsOnly"] = true
	result, sent := call(arguments)
	if text := resultText(t, result); result.IsError || text != ids {
		t.Fatalf("idsOnly = %.2000s, want %.2000s", text, ids)
	}
	if len(want) == 0 || !slices.Equal(sent, want) {
		t.Fatalf("idsOnly sent %q, want %q", sent, want)
	}
	return thread, ids
}

// threadLocations is each node's "mailbox/uid", sorted.
func threadLocations(thread getThreadResult) []string {
	var locations []string
	for _, node := range thread.Nodes {
		locations = append(locations, fmt.Sprintf("%s/%d", node.Mailbox, node.UID))
	}
	slices.Sort(locations)
	return locations
}

func TestThreadIDs(t *testing.T) {
	t.Parallel()

	// Archive holds a copy of the reply in Sent, under the same UID and
	// Message-ID, and each copy has its own key.
	t.Run("Linked", func(t *testing.T) {
		t.Parallel()

		mailboxes := threadExtraMailboxes()
		mailboxes[1].Messages[0].Flags = []string{`\Seen`}
		mailboxes[2].Messages[0].Body = mailboxes[1].Messages[0].Body
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Mailboxes: mailboxes}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		seeded := server.Snapshot()
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, threadReadAccess)
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")

		thread, text := threadIDs(t, server, session, map[string]any{"messageId": recheckAnchor(t, session), "includeSent": true, "extraFolders": []string{"Archive", "Folders/Tax"}})
		if got, want := fmt.Sprint(threadLocations(thread)), "[Archive/7 Folders/Tax/7 Gesendet/7 INBOX/7]"; got != want {
			t.Fatalf("thread holds %s, want %s", got, want)
		}
		keys := map[string]bool{}
		for _, node := range thread.Nodes {
			keys[node.Key] = true
		}
		if len(keys) != 4 {
			t.Fatalf("thread = %+v, want four distinct keys", thread)
		}
		if want := `],"truncated":false,"sentStatus":"searched","extraFolderStatuses":[{"mailbox":"Archive","status":"searched"},{"mailbox":"Folders/Tax","status":"searched"}]}`; !strings.HasSuffix(text, want) {
			t.Fatalf("idsOnly = %s, want it to end %s", text, want)
		}
		if after := server.Snapshot(); !reflect.DeepEqual(after, seeded) {
			t.Fatalf("mailboxes = %+v, want them unchanged from %+v", after, seeded)
		}
	})

	// Each thread is incomplete for another reason, and no dropped message
	// comes back as an ID.
	t.Run("Partial", func(t *testing.T) {
		t.Parallel()

		// maxMessages drops the same-subject UID 6, and partialMail refuses the
		// linked UID 13 as stale.
		mailboxes := threadExtraMailboxes()
		inbox := &mailboxes[0]
		inbox.Messages = append([]testkit.MessageSeed{threadSentMessage(6, "Project plan", "<older@croton.test>", "", "")}, inbox.Messages...)
		inbox.Messages = append(inbox.Messages, threadSentMessage(13, "Late reply", "<late@croton.test>", "<plan@croton.test>", ""))
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: mailboxes}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: partialMail{f.adapter}})
		anchor := recheckAnchor(t, session)
		for _, test := range []struct {
			arguments map[string]any
			locations string
			suffix    string
		}{
			{map[string]any{"maxMessages": 2}, "[INBOX/7 INBOX/8]", `],"truncated":true}`},
			{map[string]any{"extraFolders": []string{"Missing", "Archive"}}, "[Archive/7 INBOX/7]", `],"truncated":true,"extraFolderStatuses":[{"mailbox":"Missing","status":"unavailable"},{"mailbox":"Archive","status":"searched"}],"unavailableMembers":[{"reason":"stale_id"}]}`},
		} {
			test.arguments["messageId"] = anchor
			thread, text := threadIDs(t, f.server, session, test.arguments)
			if got := fmt.Sprint(threadLocations(thread)); got != test.locations || !strings.HasSuffix(text, test.suffix) {
				t.Fatalf("idsOnly for %v = %s of %s, want %s ending %s", test.arguments, text, got, test.locations, test.suffix)
			}
		}

		// Twelve linked messages pass the output limit, so the ordinary answer
		// keeps six, though twelve IDs would fit. The cut is audited alike.
		large := testkit.MailboxSeed{Name: "INBOX", UIDValidity: threadSentUIDValidity, Messages: []testkit.MessageSeed{
			threadSentMessage(7, "Project plan", "<plan@croton.test>", "", ""),
		}}
		for uid := uint32(8); uid < 19; uid++ {
			large.Messages = append(large.Messages, threadSentMessage(uid, strings.Repeat("s", 12000), fmt.Sprintf("<reply-%d@croton.test>", uid), "<plan@croton.test>", ""))
		}
		f = newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{large}}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(32 << 10)}, 0)
		var audit auditLog
		session = connectTestClient(t, Options{Mail: f.adapter, Audit: audit.Auditor()})
		var page wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "subject": "Project plan"}, &page)
		if len(page.Results) != 1 {
			t.Fatalf("search = %d messages, want the anchor alone", len(page.Results))
		}
		anchor = page.Results[0].ID

		audit.Reset()
		thread, text := threadIDs(t, f.server, session, map[string]any{"messageId": anchor, "extraFolders": []string{"INBOX"}, "maxMessages": 13})
		if want := `],"truncated":true,"extraFolderStatuses":[{"mailbox":"INBOX","status":"searched"}]}`; len(thread.Nodes) != 6 || !strings.HasSuffix(text, want) {
			t.Fatalf("idsOnly = %s, want six IDs ending %s", text, want)
		}
		if got, want := audit.String(), strings.Repeat(`{"event":"tool_call","tool":"get_thread","outcome":"ok","truncated":true}`+"\n", 2); got != want {
			t.Fatalf("cut calls audited %s, want %s", got, want)
		}

		// A message past the limit alone is refused, though its ID would fit.
		// '<' is escaped to six JSON bytes.
		if err := f.server.SetMessageBody("INBOX", 7, threadSentMessage(7, strings.Repeat("<", 20000), "<plan@croton.test>", "", "").Body); err != nil {
			t.Fatal(err)
		}
		for _, idsOnly := range []bool{false, true} {
			requireToolError(t, callTool(t, session, "get_thread", map[string]any{"messageId": anchor, "maxMessages": 1, "idsOnly": idsOnly}), errBoundsExceeded)
		}
	})

	// Any idsOnly but an exact boolean, one beside a miscased argument, or true
	// beside another true mode is refused before Bridge, and false answers with
	// the bytes an omitted one does.
	t.Run("Input", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: threadExtraMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		anchor := recheckAnchor(t, session)
		before := len(f.server.Commands())
		for _, field := range []string{
			`"idsOnly":null`, `"idsOnly":1`, `"idsOnly":"true"`, `"IdsOnly":true`, `"idsonly":false`,
			`"idsOnly":true,"IncludeSent":true`, `"idsOnly":false,"IncludeSent":true`,
			`"idsOnly":true,"countsOnly":true`, `"idsOnly":true,"includeReadState":true`,
		} {
			requireToolError(t, callTool(t, session, "get_thread", json.RawMessage(fmt.Sprintf(`{"messageId":%q,%s}`, anchor, field))), errInvalidArgument)
		}
		if commands := f.server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a refused idsOnly reached Bridge: %+v", commands)
		}

		for _, mode := range []string{"", "includeReadState", "countsOnly"} {
			arguments := map[string]any{"messageId": anchor}
			if mode != "" {
				arguments[mode] = true
			}
			want := callTool(t, session, "get_thread", arguments)
			arguments["idsOnly"] = false
			if got := callTool(t, session, "get_thread", arguments); got.IsError || resultText(t, got) != resultText(t, want) {
				t.Fatalf("idsOnly false with %q = %s, want %s", mode, resultText(t, got), resultText(t, want))
			}
		}

		// The other modes at false do not conflict.
		threadIDs(t, f.server, session, map[string]any{"messageId": anchor, "countsOnly": false, "includeReadState": false})
	})
}
