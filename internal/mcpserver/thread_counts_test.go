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

// threadCounts calls get_thread with includeReadState, then with countsOnly,
// and returns the second answer. It must be exactly the first one's tally of
// node states, truncated, statuses and omissions, for the same commands. The
// client orders FETCH items at random, so each command's words are sorted.
func threadCounts(t *testing.T, server *testkit.Server, session *mcp.ClientSession, arguments map[string]any) string {
	t.Helper()
	call := func(option string) (*mcp.CallToolResult, []string) {
		options := maps.Clone(arguments)
		options[option] = true
		before := len(server.Commands())
		result := callTool(t, session, "get_thread", options)
		var sent []string
		for _, command := range requireWire(t, server, before, false) {
			words := strings.Fields(command.Raw)[1:]
			slices.Sort(words)
			sent = append(sent, strings.Join(words, " "))
		}
		return result, sent
	}

	result, want := call("includeReadState")
	var stated struct {
		Nodes               []wireItem      `json:"nodes"`
		Truncated           bool            `json:"truncated"`
		SentStatus          json.RawMessage `json:"sentStatus"`
		ExtraFolderStatuses json.RawMessage `json:"extraFolderStatuses"`
		UnavailableMembers  json.RawMessage `json:"unavailableMembers"`
	}
	decodeResult(t, result, &stated)
	tally := map[string]int{}
	for _, node := range stated.Nodes {
		tally[node.ReadState]++
	}
	counts := fmt.Sprintf(`{"read":%d,"unread":%d,"unknown":%d,"truncated":%t`, tally["read"], tally["unread"], tally["unknown"], stated.Truncated)
	if stated.SentStatus != nil {
		counts += `,"sentStatus":` + string(stated.SentStatus)
	}
	if stated.ExtraFolderStatuses != nil {
		counts += `,"extraFolderStatuses":` + string(stated.ExtraFolderStatuses)
	}
	if stated.UnavailableMembers != nil {
		counts += `,"unavailableMembers":` + string(stated.UnavailableMembers)
	}
	counts += "}"

	result, sent := call("countsOnly")
	if text := resultText(t, result); result.IsError || text != counts {
		t.Fatalf("counts = %.500s, want %s", text, counts)
	}
	if len(want) == 0 || !slices.Equal(sent, want) {
		t.Fatalf("countsOnly sent %q, want %q", sent, want)
	}
	return counts
}

// changedHeadersMail lets change alter or refuse each header read.
type changedHeadersMail struct {
	Mail
	change func(*bridge.MessageHeaders) error
}

func (mail changedHeadersMail) GetMessageHeaders(ctx context.Context, id string) (bridge.MessageHeaders, error) {
	headers, err := mail.Mail.GetMessageHeaders(ctx, id)
	if err == nil {
		err = mail.change(&headers)
	}
	return headers, err
}

func TestThreadCounts(t *testing.T) {
	t.Parallel()

	seen := []string{`\Seen`}
	inboxAnchor := func(t *testing.T, session *mcp.ClientSession) string {
		t.Helper()
		return threadSentIDs(t, func(name string, arguments map[string]any, target any) {
			callJSON(t, session, name, arguments, target)
		}, "INBOX")["INBOX"][7]
	}

	// Archive holds an unread copy of the read reply in Sent. All four linked
	// messages have UID 7, and each folder's copy counts by its own flags.
	t.Run("Linked", func(t *testing.T) {
		t.Parallel()

		mailboxes := threadExtraMailboxes()
		mailboxes[1].Messages[0].Flags = seen
		mailboxes[2].Messages[0].Body = mailboxes[1].Messages[0].Body
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Mailboxes: mailboxes}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		seeded := server.Snapshot()
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, threadReadAccess)
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")

		const want = `{"read":1,"unread":3,"unknown":0,"truncated":false,"sentStatus":"searched","extraFolderStatuses":[{"mailbox":"Archive","status":"searched"},{"mailbox":"Folders/Tax","status":"searched"}]}`
		if got := threadCounts(t, server, session, map[string]any{"messageId": inboxAnchor(t, session), "includeSent": true, "extraFolders": []string{"Archive", "Folders/Tax"}}); got != want {
			t.Fatalf("counts = %s, want %s", got, want)
		}
		if after := server.Snapshot(); !reflect.DeepEqual(after, seeded) {
			t.Fatalf("mailboxes = %+v, want them unchanged from %+v", after, seeded)
		}
	})

	// The reply in Sent comes without flags, Folders/Tax's link is omitted and
	// one folder is missing: only the reply is unknown.
	t.Run("Partial", func(t *testing.T) {
		t.Parallel()

		mailboxes := threadExtraMailboxes()
		mailboxes[0].Messages[0].Flags = seen
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: mailboxes}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: changedHeadersMail{f.adapter, func(headers *bridge.MessageHeaders) error {
			switch headers.Metadata.Mailbox {
			case "Gesendet":
				headers.Metadata.ReadState = bridge.ReadStateUnknown
			case "Folders/Tax":
				return &bridge.Error{Code: bridge.CodeStaleMessageID}
			}
			return nil
		}}})

		// Folders/Tax's second omission is the stranger its search also matches.
		const want = `{"read":1,"unread":1,"unknown":1,"truncated":true,"sentStatus":"searched","extraFolderStatuses":[{"mailbox":"Archive","status":"searched"},{"mailbox":"Folders/Tax","status":"searched"},{"mailbox":"Missing","status":"unavailable"}],"unavailableMembers":[{"reason":"stale_id"},{"reason":"stale_id"}]}`
		if got := threadCounts(t, f.server, session, map[string]any{"messageId": inboxAnchor(t, session), "includeSent": true, "extraFolders": []string{"Archive", "Folders/Tax", "Missing"}}); got != want {
			t.Fatalf("counts = %s, want %s", got, want)
		}
	})

	// Twelve linked messages pass the output limit, so the ordinary answer
	// keeps six: nothing else cuts it, so truncated, audited too, says just
	// that. One message past the limit alone fails the call either way.
	t.Run("Oversized", func(t *testing.T) {
		t.Parallel()

		inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: threadSentUIDValidity, Messages: []testkit.MessageSeed{
			threadSentMessage(7, "Project plan", "<plan@croton.test>", "", ""),
		}}
		for uid := uint32(8); uid < 19; uid++ {
			message := threadSentMessage(uid, strings.Repeat("s", 12000), fmt.Sprintf("<reply-%d@croton.test>", uid), "<plan@croton.test>", "")
			if uid%3 == 0 {
				message.Flags = seen
			}
			inbox.Messages = append(inbox.Messages, message)
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(32 << 10)}, 0)
		var audit auditLog
		session := connectTestClient(t, Options{Mail: f.adapter, Audit: audit.Auditor()})
		var page wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "subject": "Project plan"}, &page)
		if len(page.Results) != 1 {
			t.Fatalf("search = %d messages, want the anchor alone", len(page.Results))
		}
		anchor := page.Results[0].ID

		audit.Reset()
		var counts struct{ Read, Unread, Unknown int }
		text := threadCounts(t, f.server, session, map[string]any{"messageId": anchor, "extraFolders": []string{"INBOX"}, "maxMessages": 13})
		if err := json.Unmarshal([]byte(text), &counts); err != nil {
			t.Fatal(err)
		}
		if counts.Read == 0 || counts.Read+counts.Unread != 6 || !strings.Contains(text, `"truncated":true,"extraFolderStatuses":[{"mailbox":"INBOX","status":"searched"}]`) {
			t.Fatalf("counts = %s, want the six retained of twelve, truncated", text)
		}
		if got, want := audit.String(), strings.Repeat(`{"event":"tool_call","tool":"get_thread","outcome":"ok","truncated":true}`+"\n", 2); got != want {
			t.Fatalf("cut calls audited %s, want %s", got, want)
		}

		// '<' is escaped to six JSON bytes.
		if err := f.server.SetMessageBody("INBOX", 7, threadSentMessage(7, strings.Repeat("<", 20000), "<plan@croton.test>", "", "").Body); err != nil {
			t.Fatal(err)
		}
		for _, option := range []string{"includeReadState", "countsOnly"} {
			requireToolError(t, callTool(t, session, "get_thread", map[string]any{"messageId": anchor, "maxMessages": 1, option: true}), errBoundsExceeded)
		}
	})

	// Each cut call leaves out an unread message, so its unread 0 comes with
	// truncated true. The linked one spends its last read on Archive's link,
	// after the strangers its searches also match, and skips Gesendet.
	t.Run("Truncated", func(t *testing.T) {
		t.Parallel()

		mailboxes := threadExtraMailboxes()
		inbox := &mailboxes[0]
		inbox.Messages = append([]testkit.MessageSeed{threadSentMessage(6, "Project plan", "<older@croton.test>", "", "")}, inbox.Messages...)
		inbox.Messages[1].Flags, inbox.Messages[2].Flags = seen, seen
		mailboxes[2].Messages[0].Flags = seen
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: mailboxes}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		anchor := inboxAnchor(t, session)
		for _, test := range []struct {
			arguments map[string]any
			want      string
		}{
			{map[string]any{}, `{"read":2,"unread":1,"unknown":0,"truncated":false}`},
			{map[string]any{"maxMessages": 2}, `{"read":2,"unread":0,"unknown":0,"truncated":true}`},
			{map[string]any{"maxMessages": 4, "extraFolders": []string{"Archive", "Gesendet"}}, `{"read":2,"unread":0,"unknown":0,"truncated":true,"extraFolderStatuses":[{"mailbox":"Archive","status":"searched"},{"mailbox":"Gesendet","status":"skipped"}]}`},
		} {
			test.arguments["messageId"] = anchor
			if got := threadCounts(t, f.server, session, test.arguments); got != test.want {
				t.Fatalf("counts for %v = %s, want %s", test.arguments, got, test.want)
			}
		}
	})

	// Any countsOnly but an exact boolean, or one beside a miscased argument, is
	// refused before Bridge, false answers with the bytes an omitted one does,
	// and true counts with either includeReadState.
	t.Run("Input", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: threadExtraMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		anchor := inboxAnchor(t, session)
		quoted, err := json.Marshal(anchor)
		if err != nil {
			t.Fatal(err)
		}
		before := len(f.server.Commands())
		for _, field := range []string{`"countsOnly":null`, `"countsOnly":1`, `"countsOnly":"true"`, `"CountsOnly":true`, `"countsonly":false`, `"countsOnly":true,"IncludeSent":true`} {
			requireToolError(t, callTool(t, session, "get_thread", json.RawMessage(`{"messageId":`+string(quoted)+`,`+field+`}`)), errInvalidArgument)
		}
		if commands := f.server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a refused countsOnly reached Bridge: %+v", commands)
		}

		for _, readState := range []bool{false, true} {
			arguments := map[string]any{"messageId": anchor, "includeReadState": readState}
			want := resultText(t, callTool(t, session, "get_thread", arguments))
			arguments["countsOnly"] = false
			if got := resultText(t, callTool(t, session, "get_thread", arguments)); got != want || !strings.Contains(got, `"nodes":[{`) {
				t.Fatalf("countsOnly false = %s, want %s", got, want)
			}
			arguments["countsOnly"] = true
			if got, want := resultText(t, callTool(t, session, "get_thread", arguments)), `{"read":0,"unread":2,"unknown":0,"truncated":false}`; got != want {
				t.Fatalf("counts with includeReadState %t = %s, want %s", readState, got, want)
			}
		}
	})
}
