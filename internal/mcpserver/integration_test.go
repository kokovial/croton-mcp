package mcpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// wireItem is one search result or digest candidate with its closed
// dateSource and readState tokens kept as text.
type wireItem struct {
	ID                string `json:"id"`
	Mailbox           string `json:"mailbox"`
	UIDValidity       uint32 `json:"uidvalidity"`
	UID               uint32 `json:"uid"`
	Subject           string `json:"subject"`
	Size              int64  `json:"size"`
	From              string `json:"from"`
	Date              string `json:"date"`
	DateSource        string `json:"dateSource"`
	ReadState         string `json:"readState"`
	MetadataTruncated bool   `json:"metadataTruncated"`
}

type wireSearch struct {
	Results    []wireItem `json:"results"`
	Truncated  bool       `json:"truncated"`
	NextCursor string     `json:"nextCursor"`
}

type wireDigest struct {
	Mailbox       string     `json:"mailbox"`
	Candidates    []wireItem `json:"candidates"`
	TotalMessages int        `json:"totalMessages"`
	UnseenCount   int        `json:"unseenCount"`
	Truncated     bool       `json:"truncated"`
}

// The fixture mailbox: the linked thread at UIDs 101-103 (root read, reply,
// unrelated same-subject message), then the attachment report at 104 and
// the attachment-free message at 105, all in UIDVALIDITY 9001.
const (
	uidRoot       = 101
	uidReply      = 102
	uidUnrelated  = 103
	uidReport     = 104
	uidAttachFree = 105
)

func wireFixture() testkit.Options {
	text := func() *testkit.BodyPart {
		return &testkit.BodyPart{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: []testkit.BodyParam{{Name: "charset", Value: "utf-8"}}, Size: 35, Lines: 1}
	}
	report := &testkit.BodyPart{
		Kind: testkit.BodyPartMultipart, Subtype: "mixed", Params: []testkit.BodyParam{{Name: "boundary", Value: "synthetic-report"}},
		Children: []*testkit.BodyPart{text(), {
			Kind: testkit.BodyPartBasic, Type: "application", Subtype: "pdf",
			Params: []testkit.BodyParam{{Name: "name", Value: "report.pdf"}}, Encoding: "base64", Size: 40,
			Disposition: &testkit.BodyDisposition{Value: "attachment", Params: []testkit.BodyParam{{Name: "filename", Value: "report.pdf"}}},
		}},
	}

	return testkit.Options{
		Messages:       append(testkit.SyntheticLinkedThread(), testkit.SyntheticAttachmentMessages()...),
		Seen:           []bool{true},
		BodyStructures: []*testkit.BodyPart{text(), text(), text(), report, text()},
	}
}

func startIntegrationAdapter(t *testing.T, options testkit.Options, bounds ...bridge.BoundsPatch) (*testkit.Server, *bridge.Adapter) {
	t.Helper()

	options.Mode = testkit.ImplicitTLS
	server, err := testkit.Start(options)
	if err != nil {
		t.Fatalf("start fake server: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	var patch bridge.BoundsPatch
	if len(bounds) > 0 {
		patch = bounds[0]
	}
	adapter, err := bridge.NewAdapter(integrationConfig(t, server, patch))
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	return server, adapter
}

// integrationConfig pins server and logs in with the synthetic helper.
func integrationConfig(t *testing.T, server *testkit.Server, bounds bridge.BoundsPatch) bridge.Config {
	t.Helper()

	host, portText, err := net.SplitHostPort(server.Addr())
	if err != nil {
		t.Fatalf("split fake address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse fake port: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}

	return bridge.Config{Bounds: bounds, IMAP: bridge.IMAPConfig{
		Host:              host,
		Port:              port,
		TLSMode:           bridge.TLSModeImplicit,
		CredentialCommand: []string{executable, "-test.run=TestMCPCredentialHelperProcess", "--", "valid"},
		TLS:               bridge.TLSConfig{SPKISHA256: server.SPKISHA256()},
		ConnectTimeoutMs:  2000,
	}}
}

func TestMCPCredentialHelperProcess(t *testing.T) {
	if !strings.Contains(strings.Join(os.Args, " "), "TestMCPCredentialHelperProcess") {
		return
	}
	for index, value := range os.Args {
		if value == "--" && index+1 < len(os.Args) && os.Args[index+1] == "valid" {
			fmt.Fprint(os.Stdout, `{"username":"fixture-user","password":"fixture-password"}`)
			// Exit before the test framework can print PASS to stdout: the
			// credential parser strictly rejects trailing output.
			os.Exit(0)
		}
	}
}

// requireWire checks every command since before: TLS only, read-only, and a
// UID FETCH that reads body or part bytes only when bodyAllowed. It returns the
// commands for further checks.
func requireWire(t *testing.T, server *testkit.Server, before int, bodyAllowed bool) []testkit.Command {
	t.Helper()

	if err := server.AssertReadOnlyCommands(); err != nil {
		t.Fatalf("read-only transcript: %v", err)
	}
	if err := server.AssertNoInsecureAuthentication(); err != nil {
		t.Fatal(err)
	}

	commands := server.Commands()[before:]
	for _, command := range commands {
		upper := strings.ToUpper(command.Raw)
		if !command.TLS {
			t.Fatalf("command used plaintext transport: %q", command.Raw)
		}
		for _, field := range strings.Fields(upper) {
			switch field {
			case "STORE", "APPEND", "EXPUNGE", "DELETE", "RENAME", "CREATE", "COPY", "MOVE", "SUBSCRIBE", "UNSUBSCRIBE":
				t.Fatalf("mutating IMAP command reached the wire: %q", command.Raw)
			}
		}
		if strings.Contains(upper, "FETCH") && !bodyAllowed && fetchesContent(upper) {
			t.Fatalf("metadata-only read fetched message bytes: %q", command.Raw)
		}
	}

	return commands
}

var (
	fetchSection   = regexp.MustCompile(`(?:BODY|BINARY)(?:\.PEEK)?\[([^\]]*)\]`)
	headerSection  = regexp.MustCompile(`^(?:\d+\.)*(?:HEADER|MIME)`)
	wholeOrTextRFC = regexp.MustCompile(`(?:^|[ (])RFC822(?:\.TEXT)?(?:[ )]|$)`)
)

// fetchesContent reports whether an upper-cased FETCH asks for message or
// part bytes: any section other than a header or MIME header, or RFC822 and
// RFC822.TEXT.
func fetchesContent(upper string) bool {
	for _, match := range fetchSection.FindAllStringSubmatch(upper, -1) {
		if !headerSection.MatchString(match[1]) {
			return true
		}
	}

	return wholeOrTextRFC.MatchString(upper)
}

func callJSON(t *testing.T, session *mcp.ClientSession, name string, arguments map[string]any, target any) []byte {
	t.Helper()

	result := callTool(t, session, name, arguments)
	decodeResult(t, result, target)

	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal SDK result: %v", err)
	}
	return raw
}

func requireItems(t *testing.T, label string, items []wireItem, uids ...uint32) map[uint32]string {
	t.Helper()

	if items == nil || len(items) != len(uids) {
		t.Fatalf("%s = %+v, want UIDs %v", label, items, uids)
	}
	ids := make(map[uint32]string, len(items))
	for index, item := range items {
		if item.ID == "" || item.Mailbox != "INBOX" || item.UIDValidity != 9001 || item.UID != uids[index] || item.Size <= 0 {
			t.Fatalf("%s[%d] identity = %+v, want INBOX/9001/%d", label, index, item, uids[index])
		}
		if item.From != "Fixture <fixture@croton.test>" || item.DateSource != "header" || !strings.HasPrefix(item.Date, "2026-01-01T00:00:0") || item.MetadataTruncated {
			t.Fatalf("%s[%d] metadata = %+v", label, index, item)
		}
		wantState := "unread"
		if item.UID == uidRoot {
			wantState = "read"
		}
		if item.ReadState != wantState {
			t.Fatalf("%s[%d] readState = %q, want %q", label, index, item.ReadState, wantState)
		}
		ids[item.UID] = item.ID
	}
	return ids
}

func TestReadToolsOverTheWire(t *testing.T) {
	t.Parallel()

	server, adapter := startIntegrationAdapter(t, wireFixture())
	var audit auditLog
	session := connectTestClient(t, Options{Mail: adapter, Audit: audit.Auditor()})
	privateSentinels := []string{
		testkit.SyntheticAttachmentDecoded,
		base64.StdEncoding.EncodeToString([]byte(testkit.SyntheticAttachmentDecoded)),
		"fixture-user", "fixture-password",
	}
	bodySentinels := append([]string{testkit.SyntheticAttachmentBody, testkit.SyntheticAttachmentFreeBody, "Synthetic reply message."}, privateSentinels...)
	requireAbsent := func(t *testing.T, label string, raw []byte, sentinels []string) {
		t.Helper()
		for _, sentinel := range sentinels {
			if bytes.Contains(raw, []byte(sentinel)) {
				t.Fatalf("%s leaked %q", label, sentinel)
			}
		}
	}

	var folders listFoldersResult
	callJSON(t, session, "list_folders", map[string]any{}, &folders)
	if len(folders.Folders) != 1 || folders.Folders[0].Name != "INBOX" || folders.Truncated {
		t.Fatalf("list_folders = %+v", folders)
	}

	var ids map[uint32]string
	t.Run("search_mail", func(t *testing.T) {
		before := len(server.Commands())

		var all, unread, bounded wireSearch
		requireAbsent(t, "search_mail", callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &all), bodySentinels)
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "unreadOnly": true}, &unread)
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 2}, &bounded)
		requireWire(t, server, before, false)

		ids = requireItems(t, "search", all.Results, 105, 104, 103, 102, 101)
		requireItems(t, "unread search", unread.Results, 105, 104, 103, 102)
		requireItems(t, "bounded search", bounded.Results, 105, 104)
		if all.Truncated || unread.Truncated || !bounded.Truncated {
			t.Fatalf("search truncation = %v/%v/%v, want false/false/true", all.Truncated, unread.Truncated, bounded.Truncated)
		}
	})
	if ids == nil {
		t.FailNow()
	}

	t.Run("select_digest_candidates", func(t *testing.T) {
		before := len(server.Commands())

		var all, unread, bounded wireDigest
		requireAbsent(t, "digest", callJSON(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "unreadOnly": false, "sinceHours": 168}, &all), bodySentinels)
		callJSON(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX"}, &unread)
		callJSON(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "unreadOnly": false, "limit": 1}, &bounded)
		commands := requireWire(t, server, before, false)

		requireItems(t, "digest", all.Candidates, 105, 104, 103, 102, 101)
		requireItems(t, "unread digest", unread.Candidates, 105, 104, 103, 102)
		requireItems(t, "bounded digest", bounded.Candidates, 105)
		for _, digest := range []wireDigest{all, unread, bounded} {
			if digest.Mailbox != "INBOX" || digest.TotalMessages != 5 || digest.UnseenCount != 4 {
				t.Fatalf("digest summary = %+v", digest)
			}
		}
		if all.Truncated || unread.Truncated || !bounded.Truncated {
			t.Fatalf("digest truncation = %v/%v/%v, want false/false/true", all.Truncated, unread.Truncated, bounded.Truncated)
		}
		statuses := 0
		for _, command := range commands {
			upper := strings.ToUpper(command.Raw)
			if command.Name == "STATUS" {
				statuses++
			}
			if strings.Contains(upper, "UID SEARCH") && (!strings.Contains(upper, " SINCE ") || !strings.Contains(upper, " BEFORE ")) {
				t.Fatalf("digest search lacks its date window: %q", command.Raw)
			}
		}
		if statuses != 3 {
			t.Fatalf("digest STATUS commands = %d, want 3", statuses)
		}
	})

	t.Run("get_message", func(t *testing.T) {
		before := len(server.Commands())

		var message getMessageResult
		requireAbsent(t, "get_message", callJSON(t, session, "get_message", map[string]any{"messageId": ids[uidReport]}, &message), privateSentinels)
		requireWire(t, server, before, true)

		if message.ID != ids[uidReport] || message.Mailbox != "INBOX" || message.UIDValidity != 9001 || message.UID != uidReport || message.Truncated {
			t.Fatalf("get_message identity = %+v", message)
		}
		if message.Headers.Subject != "Synthetic attachment report" || message.Headers.MessageID != "<attachment-report@croton.test>" || !strings.Contains(message.Text, testkit.SyntheticAttachmentBody) {
			t.Fatalf("get_message content = %+v", message)
		}
		if len(message.Attachments) != 1 || message.Attachments[0].Filename != "report.pdf" || message.Attachments[0].ContentType != "application/pdf" {
			t.Fatalf("get_message attachments = %+v", message.Attachments)
		}
	})

	t.Run("get_thread", func(t *testing.T) {
		for _, arguments := range []map[string]any{
			{"messageId": ids[uidReply], "maxMessages": 10},
			{"messageId": ids[uidReply], "maxMessages": 1},
			{"messageId": ids[uidReply], "maxMessages": 10, "includeSent": false},
		} {
			limit := arguments["maxMessages"].(int)
			before := len(server.Commands())

			var thread getThreadResult
			requireAbsent(t, "get_thread", callJSON(t, session, "get_thread", arguments, &thread), bodySentinels)
			commands := requireWire(t, server, before, false)

			if thread.ID != ids[uidReply] || thread.Mailbox != "INBOX" || thread.UnavailableMembers != nil || thread.SentStatus != "" {
				t.Fatalf("thread identity = %+v", thread)
			}
			// Without includeSent there is no Sent lookup.
			if listed(server, before) || len(linkSearches(server, before)) != 0 {
				t.Fatalf("%v looked up Sent", arguments)
			}
			parents := map[string]string{}
			for _, node := range thread.Nodes {
				if node.Mailbox != "INBOX" || node.UIDValidity != 9001 || ids[node.UID] != node.Key {
					t.Fatalf("thread node identity = %+v", node)
				}
				parents[node.Key] = node.ParentKey
			}
			want := map[string]string{ids[uidRoot]: "", ids[uidReply]: ids[uidRoot], ids[uidUnrelated]: ""}
			if limit == 1 {
				want = map[string]string{ids[uidReply]: ""}
			}
			if fmt.Sprint(parents) != fmt.Sprint(want) || thread.Truncated != (limit == 1) {
				t.Fatalf("maxMessages=%d thread = %+v, want parents %v", limit, thread, want)
			}

			headerReads := 0
			for _, command := range commands {
				upper := strings.ToUpper(command.Raw)
				if strings.Contains(upper, "UID FETCH") && strings.Contains(upper, "BODY.PEEK[HEADER]") && !strings.ContainsAny(strings.Fields(upper)[3], ":,*") {
					headerReads++
				}
			}
			if headerReads == 0 || headerReads > limit {
				t.Fatalf("maxMessages=%d made %d selected header reads", limit, headerReads)
			}
		}
	})

	t.Run("list_attachments", func(t *testing.T) {
		for _, tc := range []struct {
			uid   uint32
			count int
		}{{uidReport, 1}, {uidAttachFree, 0}} {
			before := len(server.Commands())

			var listed listAttachmentsResult
			requireAbsent(t, "list_attachments", callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[tc.uid]}, &listed), bodySentinels)
			commands := requireWire(t, server, before, false)

			if listed.ID != ids[tc.uid] || listed.Mailbox != "INBOX" || listed.UIDValidity != 9001 || listed.UID != tc.uid || listed.Truncated {
				t.Fatalf("list_attachments identity = %+v", listed)
			}
			if listed.Attachments == nil || len(listed.Attachments) != tc.count {
				t.Fatalf("list_attachments(%d) = %+v, want %d entries", tc.uid, listed.Attachments, tc.count)
			}
			if tc.count == 1 && (listed.Attachments[0].Filename != "report.pdf" || listed.Attachments[0].Disposition != "attachment" || listed.Attachments[0].HasDeclaredSize) {
				t.Fatalf("attachment metadata = %+v", listed.Attachments[0])
			}
			structure := false
			for _, command := range commands {
				structure = structure || strings.Contains(strings.ToUpper(command.Raw), "BODYSTRUCTURE")
			}
			if !structure {
				t.Fatal("list_attachments did not read BODYSTRUCTURE")
			}
		}
	})

	requireAbsent(t, "audit", audit.Bytes(), append(bodySentinels, "INBOX", "Synthetic"))
	for _, event := range auditLines(t, &audit) {
		requireAllowlistedKeys(t, event)
		if event["event"] != "tool_call" || event["outcome"] != "ok" {
			t.Fatalf("unexpected audit event: %v", event)
		}
	}
}

func TestReadToolsEmptyOverTheWire(t *testing.T) {
	t.Parallel()

	// The fixture LIST always names INBOX, so an empty folder list comes
	// from an adapter that reports none.
	var folders listFoldersResult
	empty := connectTestClient(t, Options{Mail: &fakeMail{}})
	if raw := callJSON(t, empty, "list_folders", map[string]any{}, &folders); !bytes.Contains(raw, []byte(`{\"folders\":[]}`)) {
		t.Fatalf("empty folder list is not an empty array: %s", raw)
	}

	options := wireFixture()
	options.Messages, options.BodyStructures = options.Messages[4:], options.BodyStructures[4:]
	server, adapter := startIntegrationAdapter(t, options)
	session := connectTestClient(t, Options{Mail: adapter})

	var all, unread wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &all)
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "unreadOnly": true}, &unread)
	if len(all.Results) != 1 || unread.Results == nil || len(unread.Results) != 0 || unread.Truncated {
		t.Fatalf("search = %+v, unread = %+v; want one message and an empty unread page", all, unread)
	}
	id := all.Results[0].ID

	var digest wireDigest
	callJSON(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX"}, &digest)
	if digest.Candidates == nil || len(digest.Candidates) != 0 || digest.TotalMessages != 1 || digest.UnseenCount != 0 || digest.Truncated {
		t.Fatalf("empty digest = %+v", digest)
	}

	var thread getThreadResult
	callJSON(t, session, "get_thread", map[string]any{"messageId": id}, &thread)
	if len(thread.Nodes) != 1 || thread.Nodes[0].Key != id || thread.Truncated {
		t.Fatalf("single-message thread = %+v", thread)
	}

	var message getMessageResult
	callJSON(t, session, "get_message", map[string]any{"messageId": id}, &message)
	if message.Attachments != nil || message.Truncated || message.TextSource != "plain" {
		t.Fatalf("attachment-free message = %+v", message)
	}

	var listed listAttachmentsResult
	if raw := callJSON(t, session, "list_attachments", map[string]any{"messageId": id}, &listed); !bytes.Contains(raw, []byte(`\"attachments\":[]`)) {
		t.Fatalf("empty attachment list is not an empty array: %s", raw)
	}

	requireWire(t, server, 0, true)
}

// TestDigestLimit uses the stateful fixture, which applies the date filters,
// holds UIDs above one narrow window and has a mailbox state to compare.
func TestDigestLimit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		first      uint32 // lowest of the mailbox's 40 UIDs
		qualifying int    // how many, from first up, are unread and recent
		arguments  map[string]any
		bounds     bridge.BoundsPatch
		newest     uint32
		count      int
		unseen     int
		searches   int
		truncated  bool
	}{
		{"Small", 7511, 40, map[string]any{"limit": 3}, bridge.BoundsPatch{}, 7550, 3, 40, 1, true},
		{"Default", 7511, 40, map[string]any{}, bridge.BoundsPatch{}, 7550, 20, 40, 1, true},
		{"Bounds/result cap below limit", 7511, 40, map[string]any{"limit": 30}, bridge.BoundsPatch{MaxSearchResults: bridge.Int(5)}, 7550, 5, 40, 1, true},
		{"Bounds/limit below result cap", 7511, 40, map[string]any{"limit": 4}, bridge.BoundsPatch{MaxSearchResults: bridge.Int(5)}, 7550, 4, 40, 1, true},
		{"Bounds/matches equal limit", 1, 40, map[string]any{"limit": 40}, bridge.BoundsPatch{}, 40, 40, 40, 1, false},
		{"Bounds/fewer matches", 1, 6, map[string]any{"limit": 10}, bridge.BoundsPatch{}, 6, 6, 23, 1, false},
		// Eight narrow windows end the page above UID 1.
		{"Bounds/fewer matches, older mail unexamined", 7511, 6, map[string]any{"limit": 10}, bridge.BoundsPatch{}, 7516, 6, 23, 8, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Mail that does not qualify is in turn recent but read, and
			// unread but too old.
			recent := time.Now().UTC()
			inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 9001}
			for index := range 40 {
				message := testkit.MessageSeed{
					UID:          tc.first + uint32(index),
					Body:         "From: Fixture <fixture@croton.test>\r\nSubject: Synthetic digest\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n\r\nSynthetic digest body.\r\n",
					InternalDate: recent,
				}
				if index >= tc.qualifying && index%2 == 0 {
					message.Flags = []string{`\Seen`}
				} else if index >= tc.qualifying {
					message.InternalDate = recent.AddDate(0, 0, -30)
				}
				inbox.Messages = append(inbox.Messages, message)
			}
			server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}}, tc.bounds)
			session := connectTestClient(t, Options{Mail: adapter})
			snapshot := server.Snapshot()

			tc.arguments["mailbox"] = "INBOX"
			var digest wireDigest
			callJSON(t, session, "select_digest_candidates", tc.arguments, &digest)
			commands := requireWire(t, server, 0, false)
			requireNoWrites(t, server, snapshot)

			var want []uint32
			for index := range tc.count {
				want = append(want, tc.newest-uint32(index))
			}
			requireItems(t, "digest", digest.Candidates, want...)
			if digest.TotalMessages != 40 || digest.UnseenCount != tc.unseen || digest.Truncated != tc.truncated {
				t.Fatalf("counters = %d/%d, truncated %v; want 40/%d, %v", digest.TotalMessages, digest.UnseenCount, digest.Truncated, tc.unseen, tc.truncated)
			}

			// The newest window is searched, then exactly the candidates'
			// headers are read, before any older window is searched.
			var walk []string
			for _, recorded := range commands {
				switch command := testkit.ParseTranscriptCommand(recorded); command.Verb {
				case "UID SEARCH":
					walk = append(walk, "SEARCH")
				case "UID FETCH":
					walk = append(walk, "FETCH "+command.Set)
				}
			}
			wantWalk := []string{"SEARCH", fmt.Sprintf("FETCH %d:%d", want[tc.count-1], tc.newest)}
			wantWalk = append(wantWalk, slices.Repeat([]string{"SEARCH"}, tc.searches-1)...)
			if !slices.Equal(walk, wantWalk) {
				t.Fatalf("walk = %v, want %v", walk, wantWalk)
			}
		})
	}

	// The senders repeat in this order from the oldest message up.
	from := []string{"b@croton.test", "a@croton.test", "b@croton.test", "a@croton.test", "c@croton.test"}
	for _, tc := range []struct {
		name      string
		first     uint32 // lowest UID
		messages  int
		arguments map[string]any
		sampled   int
		truncated bool
		want      string
	}{
		{"Sender summary/five messages, complete", 1, 5, map[string]any{}, 5, false, `{"mailbox":"INBOX","totalMessages":5,"unseenCount":5,"sampled":5,"ungrouped":0,"senders":[{"from":"a@croton.test","count":2},{"from":"b@croton.test","count":2},{"from":"c@croton.test","count":1}],"truncated":false}`},
		{"Sender summary/five messages, older UIDs unexamined", 7511, 5, map[string]any{}, 5, true, `{"mailbox":"INBOX","totalMessages":5,"unseenCount":5,"sampled":5,"ungrouped":0,"senders":[{"from":"a@croton.test","count":2},{"from":"b@croton.test","count":2},{"from":"c@croton.test","count":1}],"truncated":true}`},
		{"Sender summary/limit three of forty", 7511, 40, map[string]any{"limit": 3}, 3, true, `{"mailbox":"INBOX","totalMessages":40,"unseenCount":40,"sampled":3,"ungrouped":0,"senders":[{"from":"a@croton.test","count":1},{"from":"b@croton.test","count":1},{"from":"c@croton.test","count":1}],"truncated":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 9001}
			for index := range tc.messages {
				inbox.Messages = append(inbox.Messages, testkit.MessageSeed{
					UID:          tc.first + uint32(index),
					Body:         "From: " + from[index%len(from)] + "\r\nSubject: Synthetic digest\r\n\r\nSynthetic digest body.\r\n",
					InternalDate: time.Now().UTC(),
				})
			}
			server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
			session := connectTestClient(t, Options{Mail: adapter})
			snapshot := server.Snapshot()

			// call returns the result text and the mailbox commands it sent,
			// each without its tag and with its words sorted, as the IMAP
			// client orders STATUS and FETCH items at random. A nil flag is
			// omitted.
			call := func(flag any) (string, []string) {
				arguments := map[string]any{"mailbox": "INBOX"}
				maps.Copy(arguments, tc.arguments)
				if flag != nil {
					arguments["senderSummaryOnly"] = flag
				}
				before := len(server.Commands())
				result := callTool(t, session, "select_digest_candidates", arguments)
				var sent []string
				for _, recorded := range requireWire(t, server, before, false) {
					switch testkit.ParseTranscriptCommand(recorded).Verb {
					case "STATUS", "EXAMINE", "UID SEARCH", "UID FETCH":
						words := strings.Fields(strings.NewReplacer("(", "", ")", "").Replace(recorded.Raw))[1:]
						slices.Sort(words)
						sent = append(sent, strings.Join(words, " "))
					}
				}
				return resultText(t, result), sent
			}

			omitted, ordinary := call(nil)
			var digest wireDigest
			if err := json.Unmarshal([]byte(omitted), &digest); err != nil {
				t.Fatal(err)
			}
			if len(digest.Candidates) != tc.sampled || digest.TotalMessages != tc.messages || digest.UnseenCount != tc.messages || digest.Truncated != tc.truncated {
				t.Fatalf("ordinary result = %s", omitted)
			}
			explicit, off := call(false)
			if explicit != omitted {
				t.Fatalf("senderSummaryOnly false = %s, omitted = %s", explicit, omitted)
			}
			summary, on := call(true)
			if summary != tc.want {
				t.Fatalf("summary = %s, want %s", summary, tc.want)
			}
			if len(ordinary) == 0 || !slices.Equal(off, ordinary) || !slices.Equal(on, ordinary) {
				t.Fatalf("commands omitted %q, false %q, true %q; want the same", ordinary, off, on)
			}

			before := len(server.Commands())
			requireToolError(t, callTool(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "senderSummaryOnly": "true"}), errInvalidArgument)
			if sent := server.Commands()[before:]; len(sent) != 0 {
				t.Fatalf("a string flag reached Bridge: %d commands", len(sent))
			}
			requireNoWrites(t, server, snapshot)
		})
	}
}

func TestDigestExcludeSender(t *testing.T) {
	t.Parallel()

	// Four recent unread arrivals: two from a shop whose bodies name the noisy
	// sender, then two from that sender.
	inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 9001}
	for index, from := range []string{"orders@shop.test", "orders@shop.test", "noise@croton.test", "noise@croton.test"} {
		inbox.Messages = append(inbox.Messages, testkit.MessageSeed{
			UID:          uint32(index + 1),
			Body:         "From: " + from + "\r\nSubject: Synthetic digest\r\n\r\nSynthetic note about noise@croton.test.\r\n",
			InternalDate: time.Now().UTC(),
		})
	}
	var revoked atomic.Bool
	server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{
		Mailboxes:      []testkit.MailboxSeed{inbox},
		BeforeUIDFetch: func() { revoked.Store(true) },
	}})
	session := connectTestClient(t, Options{Mail: adapter})
	snapshot := server.Snapshot()

	// The exclusion applies before the limit, in the digest's one search, so
	// the newest messages do not crowd out the other sender.
	t.Run("Page", func(t *testing.T) {
		before := len(server.Commands())
		var digest wireDigest
		callJSON(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "limit": 2, "excludeSender": "noise"}, &digest)
		if got := resultUIDs(wireSearch{Results: digest.Candidates}); !slices.Equal(got, []uint32{2, 1}) || digest.TotalMessages != 4 || digest.UnseenCount != 4 || digest.Truncated {
			t.Fatalf("digest = UIDs %v of %+v, want [2 1], counters 4/4 and no truncation", got, digest)
		}
		want := regexp.MustCompile(`^UID 1:4 SINCE \S+ BEFORE \S+ UNSEEN NOT \(FROM "NOISE"\)$`)
		if searches := uidSearches(server.Commands()[before:]); len(searches) != 1 || !want.MatchString(strings.Join(searches[0][3:], " ")) {
			t.Fatalf("searched %q, want one search matching %s", searches, want)
		}
	})

	// The counters still cover the whole mailbox, even when the exclusion
	// leaves nothing to sample.
	t.Run("Summary", func(t *testing.T) {
		for exclude, want := range map[string]string{
			"noise": `{"mailbox":"INBOX","totalMessages":4,"unseenCount":4,"sampled":2,"ungrouped":0,"senders":[{"from":"orders@shop.test","count":2}],"truncated":false}`,
			".test": `{"mailbox":"INBOX","totalMessages":4,"unseenCount":4,"sampled":0,"ungrouped":0,"senders":[],"truncated":false}`,
		} {
			if got := resultText(t, callTool(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "limit": 2, "excludeSender": exclude, "senderSummaryOnly": true})); got != want {
				t.Fatalf("summary without %q = %s, want %s", exclude, got, want)
			}
		}
	})

	// The term has the search_mail schema and bounds, and any other shape or
	// spelling fails before the STATUS. Without it, nothing is excluded and
	// other arguments keep their loose spelling.
	t.Run("Input", func(t *testing.T) {
		properties := listedTool(t, session, "select_digest_candidates").InputSchema.(map[string]any)["properties"].(map[string]any)
		schema, err := json.Marshal(properties["excludeSender"])
		if want := `{"maxLength":255,"minLength":1,"type":"string","x-maxBytes":255}`; err != nil || string(schema) != want {
			t.Fatalf("excludeSender schema = %s (%v), want %s", schema, err, want)
		}
		longest := strings.Repeat("n", 255)
		for field, suffix := range map[string]string{
			`"excludeSender":"` + longest + `"`: ` UNSEEN NOT (FROM "` + strings.ToUpper(longest) + `")`,
			`"UnreadOnly":true`:                 ` UNSEEN`,
		} {
			before := len(server.Commands())
			if result := callTool(t, session, "select_digest_candidates", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)); result.IsError {
				t.Fatalf("%s = %s", field, resultText(t, result))
			}
			searches := uidSearches(server.Commands()[before:])
			if len(searches) != 1 {
				t.Fatalf("%s searched %q, want one search", field, searches)
			}
			if search := strings.Join(searches[0], " "); !strings.HasSuffix(search, suffix) || strings.Contains(search, " NOT ") != strings.Contains(suffix, " NOT ") {
				t.Fatalf("%s searched %q, want it to end with %q and no other NOT", field, search, suffix)
			}
		}
		before := len(server.Commands())
		for _, field := range []string{
			`"excludeSender":null`, `"excludeSender":7`, `"excludeSender":" \t"`, `"excludeSender":"n` + longest + `"`,
			`"ExcludeSender":"noise"`, `"excludeSender":"noise","UnreadOnly":true`,
		} {
			requireToolError(t, callTool(t, session, "select_digest_candidates", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)), errInvalidArgument)
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("sent %+v for a refused excludeSender", commands)
		}
	})

	// A grant revoked during the last read returns no data.
	t.Run("Recheck", func(t *testing.T) {
		revoked.Store(false)
		ctx := bridge.WithReadAdmission(t.Context(), func() bool { return !revoked.Load() })
		if result, code := runSelectDigestCandidates(ctx, Options{Mail: adapter}, json.RawMessage(`{"mailbox":"INBOX","excludeSender":"noise"}`)); code != errAccessDenied || result != nil || !revoked.Load() {
			t.Fatalf("revoked digest = %v, %q", result, code)
		}
	})
	requireWire(t, server, 0, false)
	requireNoWrites(t, server, snapshot)
}

func TestDigestExcludeSubject(t *testing.T) {
	t.Parallel()

	const shop, noise = "From: orders@shop.test\r\n", "From: noise@croton.test\r\n"
	// seed holds one recent unread message per header, from UID 1 up, each with
	// a body that names both exclusions.
	seed := func(name string, headers ...string) testkit.MailboxSeed {
		mailbox := testkit.MailboxSeed{Name: name, UIDValidity: 9001}
		for index, header := range headers {
			mailbox.Messages = append(mailbox.Messages, testkit.MessageSeed{
				UID:          uint32(index + 1),
				Body:         header + "\r\nSynthetic note about the newsletter from noise@croton.test.\r\n",
				InternalDate: time.Now().UTC(),
			})
		}
		return mailbox
	}
	order, newsletter := shop+"Subject: Synthetic order\r\n", shop+"Subject: Synthetic Newsletter\r\n"
	inbox := seed("INBOX", order, order, newsletter, newsletter)
	server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
		inbox,
		seed("Mixed", order, order, noise+"Subject: Synthetic offer\r\n", newsletter, newsletter),
		seed("Missing", shop, shop+"Subject: \r\n", "Subject: Synthetic order\r\n", noise, noise+"Subject: \r\n", "Subject: Synthetic newsletter\r\n"),
	}}})
	session := connectTestClient(t, Options{Mail: adapter})
	snapshot := server.Snapshot()

	// requireSearch checks that the commands since before hold one search, with
	// the digest's dates and UNSEEN ahead of exclusions.
	requireSearch := func(t *testing.T, before int, exclusions string) {
		t.Helper()
		want := regexp.MustCompile(`^UID 1:\d+ SINCE \S+ BEFORE \S+ UNSEEN` + regexp.QuoteMeta(exclusions) + `$`)
		if searches := uidSearches(server.Commands()[before:]); len(searches) != 1 || !want.MatchString(strings.Join(searches[0][3:], " ")) {
			t.Fatalf("searched %q, want one search matching %s", searches, want)
		}
	}

	// The exclusion applies before the limit, in the digest's one search, so
	// newer newsletters do not crowd out orders from the same shop.
	t.Run("Page", func(t *testing.T) {
		before := len(server.Commands())
		var digest wireDigest
		callJSON(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "limit": 2, "excludeSubject": "newsletter"}, &digest)
		if got := resultUIDs(wireSearch{Results: digest.Candidates}); !slices.Equal(got, []uint32{2, 1}) || digest.TotalMessages != 4 || digest.UnseenCount != 4 || digest.Truncated {
			t.Fatalf("digest = UIDs %v of %+v, want [2 1], counters 4/4 and no truncation", got, digest)
		}
		requireSearch(t, before, ` NOT (SUBJECT "NEWSLETTER")`)
	})

	// Both exclusions apply in one search, and the counters still cover the
	// whole mailbox, even when nothing is left to sample.
	t.Run("Summary", func(t *testing.T) {
		for _, test := range []struct {
			arguments        map[string]any
			exclusions, want string
		}{
			{
				map[string]any{"excludeSubject": "newsletter", "excludeSender": "noise"},
				` NOT (SUBJECT "NEWSLETTER") NOT (FROM "NOISE")`,
				`{"mailbox":"Mixed","totalMessages":5,"unseenCount":5,"sampled":2,"ungrouped":0,"senders":[{"from":"orders@shop.test","count":2}],"truncated":false}`,
			},
			{
				map[string]any{"excludeSubject": "synthetic"},
				` NOT (SUBJECT "SYNTHETIC")`,
				`{"mailbox":"Mixed","totalMessages":5,"unseenCount":5,"sampled":0,"ungrouped":0,"senders":[],"truncated":false}`,
			},
		} {
			maps.Copy(test.arguments, map[string]any{"mailbox": "Mixed", "limit": 2, "senderSummaryOnly": true})
			before := len(server.Commands())
			if got := resultText(t, callTool(t, session, "select_digest_candidates", test.arguments)); got != test.want {
				t.Fatalf("%v = %s, want %s", test.arguments, got, test.want)
			}
			requireSearch(t, before, test.exclusions)
		}
	})

	// The term has the excludeSender schema and bounds, and any other shape or
	// spelling fails before the STATUS. Without it, no subject is excluded and
	// other arguments keep their loose spelling.
	t.Run("Input", func(t *testing.T) {
		properties := listedTool(t, session, "select_digest_candidates").InputSchema.(map[string]any)["properties"].(map[string]any)
		if got, want := properties["excludeSubject"], properties["excludeSender"]; got == nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("excludeSubject schema = %v, want %v", got, want)
		}
		longest := strings.Repeat("n", 255)
		for _, test := range []struct{ field, exclusions string }{
			{`"excludeSubject":"` + longest + `"`, ` NOT (SUBJECT "` + strings.ToUpper(longest) + `")`},
			{`"UnreadOnly":true`, ``},
			{`"excludeSender":"noise"`, ` NOT (FROM "NOISE")`},
		} {
			before := len(server.Commands())
			if result := callTool(t, session, "select_digest_candidates", json.RawMessage(`{"mailbox":"INBOX",`+test.field+`}`)); result.IsError {
				t.Fatalf("%s = %s", test.field, resultText(t, result))
			}
			requireSearch(t, before, test.exclusions)
		}
		before := len(server.Commands())
		for _, field := range []string{
			`"excludeSubject":null`, `"excludeSubject":""`, `"excludeSubject":" \t"`, `"excludeSubject":7`, `"excludeSubject":["newsletter"]`,
			`"excludeSubject":"n` + longest + `"`, `"excludeSubject":"` + strings.Repeat("é", 128) + `"`,
			`"ExcludeSubject":"newsletter"`, `"excludeSubject":"newsletter","UnreadOnly":true`,
			`"excludeSubject":" ","excludeSender":"noise"`, `"excludeSubject":"newsletter","excludeSender":" "`,
		} {
			requireToolError(t, callTool(t, session, "select_digest_candidates", json.RawMessage(`{"mailbox":"INBOX",`+field+`}`)), errInvalidArgument)
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("sent %+v for a refused excludeSubject", commands)
		}
	})

	// UIDs 1 and 4 have no Subject, 2 and 5 a blank one, and 3 and 6 no From.
	// A missing or blank header matches no exclusion, so only the other header
	// can drop the message.
	t.Run("Missing", func(t *testing.T) {
		for _, test := range []struct {
			arguments map[string]any
			want      []uint32
			summary   string
		}{
			{map[string]any{"excludeSubject": "newsletter"}, []uint32{5, 4, 3, 2, 1}, `"sampled":5,"ungrouped":1,"senders":[{"from":"noise@croton.test","count":2},{"from":"orders@shop.test","count":2}]`},
			{map[string]any{"excludeSender": "noise"}, []uint32{6, 3, 2, 1}, `"sampled":4,"ungrouped":2,"senders":[{"from":"orders@shop.test","count":2}]`},
			{map[string]any{"excludeSubject": "newsletter", "excludeSender": "noise"}, []uint32{3, 2, 1}, `"sampled":3,"ungrouped":1,"senders":[{"from":"orders@shop.test","count":2}]`},
		} {
			test.arguments["mailbox"] = "Missing"
			var digest wireDigest
			callJSON(t, session, "select_digest_candidates", test.arguments, &digest)
			if got := resultUIDs(wireSearch{Results: digest.Candidates}); !slices.Equal(got, test.want) {
				t.Fatalf("%v = UIDs %v, want %v", test.arguments, got, test.want)
			}
			test.arguments["senderSummaryOnly"] = true
			want := `{"mailbox":"Missing","totalMessages":6,"unseenCount":6,` + test.summary + `,"truncated":false}`
			if got := resultText(t, callTool(t, session, "select_digest_candidates", test.arguments)); got != want {
				t.Fatalf("%v = %s, want %s", test.arguments, got, want)
			}
		}
	})

	// A login that changes or a grant revoked during the last read returns no
	// data in either form.
	t.Run("Recheck", func(t *testing.T) {
		for _, code := range []string{errStaleID, errAccessDenied} {
			for _, arguments := range []string{
				`{"mailbox":"INBOX","excludeSubject":"newsletter"}`,
				`{"mailbox":"INBOX","excludeSubject":"newsletter","senderSummaryOnly":true}`,
			} {
				// The hook acts when fetches reaches zero.
				var fetches atomic.Int32
				var revoked atomic.Bool
				var f *threadSentFixture
				f = newThreadSentFixture(t, &testkit.StatefulOptions{
					Mailboxes: []testkit.MailboxSeed{inbox},
					BeforeUIDFetch: func() {
						if fetches.Add(-1) != 0 {
							return
						}
						if code == errAccessDenied {
							revoked.Store(true)
							return
						}
						// Another connection logs in as another login.
						if err := f.login("other@croton.test"); err != nil {
							panic(err)
						}
						if _, err := f.adapter.ListFolders(t.Context()); err != nil {
							panic(err)
						}
					},
				}, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
				ctx := bridge.WithReadAdmission(t.Context(), func() bool { return !revoked.Load() })
				if result, got := runSelectDigestCandidates(ctx, Options{Mail: f.adapter}, json.RawMessage(arguments)); got != "" || result == nil {
					t.Fatalf("%s = %v, %q", arguments, result, got)
				}
				fetches.Store(-fetches.Load())
				if result, got := runSelectDigestCandidates(ctx, Options{Mail: f.adapter}, json.RawMessage(arguments)); got != code || result != nil || fetches.Load() != 0 {
					t.Fatalf("%s = %v, %q with %d fetches left, want %q", arguments, result, got, fetches.Load(), code)
				}
			}
		}
	})
	requireWire(t, server, 0, false)
	requireNoWrites(t, server, snapshot)
}

func TestReadToolsBoundsOverTheWire(t *testing.T) {
	t.Parallel()

	_, adapter := startIntegrationAdapter(t, testkit.Options{Scenario: testkit.Scenario{ListResponseCount: 201}})
	requireToolError(t, callTool(t, connectTestClient(t, Options{Mail: adapter}), "list_folders", map[string]any{}), errBoundsExceeded)

	// UID 101 fits the 256 KiB body budget but not the result budget.
	text := strings.Repeat("Synthetic oversize line of plain text.\r\n", (150<<10)/40)
	server, adapter := startIntegrationAdapter(t, testkit.Options{
		Messages: []string{"From: Fixture <fixture@croton.test>\r\nSubject: Synthetic oversize\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\n" + text},
		BodyStructures: []*testkit.BodyPart{{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: []testkit.BodyParam{{Name: "charset", Value: "utf-8"}}, Size: uint32(len(text)), Lines: uint32(len(text) / 40)}},
	})
	session := connectTestClient(t, Options{Mail: adapter})

	var search wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
	if len(search.Results) != 1 || search.Results[0].UID != 101 {
		t.Fatalf("search = %+v", search)
	}

	result := callTool(t, session, "get_message", map[string]any{"messageId": search.Results[0].ID})
	var decoded getMessageResult
	decodeResult(t, result, &decoded)
	if len(resultText(t, result)) > maxToolResultBytes || !decoded.Truncated || !decoded.Truncation.Output || decoded.UID != 101 {
		t.Fatalf("oversize message: %d bytes, truncation %+v", len(resultText(t, result)), decoded.Truncation)
	}

	for _, tc := range []struct {
		tool      string
		arguments map[string]any
	}{
		{"search_mail", map[string]any{"mailbox": "INBOX", "limit": 0}},
		{"search_mail", map[string]any{"mailbox": strings.Repeat("m", maxMailboxArgumentBytes+1)}},
		{"search_mail", map[string]any{"mailbox": "INBOX", "subject": strings.Repeat("s", maxSearchTermBytes+1)}},
		{"search_mail", map[string]any{"mailbox": "INBOX", "since": "yesterday"}},
		{"select_digest_candidates", map[string]any{"mailbox": "INBOX", "sinceHours": -1}},
		{"get_message", map[string]any{"messageId": strings.Repeat("x", maxMessageIDArgumentBytes+1)}},
		{"get_thread", map[string]any{"messageId": search.Results[0].ID, "maxMessages": 0}},
		{"list_attachments", map[string]any{"messageId": ""}},
		{"list_folders", map[string]any{"pattern": "*"}},
	} {
		requireToolError(t, callTool(t, session, tc.tool, tc.arguments), errInvalidArgument)
	}

	requireWire(t, server, 0, true)

	// A sender-built structure with 21 attachments keeps the first 20 and
	// names the attachment bound.
	parts := []*testkit.BodyPart{{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Size: 4, Lines: 1}}
	for index := range 21 {
		name := []testkit.BodyParam{{Name: "filename", Value: fmt.Sprintf("part-%02d.bin", index)}}
		parts = append(parts, &testkit.BodyPart{Kind: testkit.BodyPartBasic, Type: "application", Subtype: "octet-stream", Size: 4, Disposition: &testkit.BodyDisposition{Value: "attachment", Params: name}})
	}
	_, adapter = startIntegrationAdapter(t, testkit.Options{
		Messages:       []string{"From: Fixture <fixture@croton.test>\r\nSubject: Synthetic many parts\r\nContent-Type: multipart/mixed; boundary=many\r\n\r\n--many--\r\n"},
		BodyStructures: []*testkit.BodyPart{{Kind: testkit.BodyPartMultipart, Subtype: "mixed", Params: []testkit.BodyParam{{Name: "boundary", Value: "many"}}, Children: parts}},
	})
	session = connectTestClient(t, Options{Mail: adapter})
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
	if len(search.Results) != 1 {
		t.Fatalf("many-part search = %+v", search)
	}
	var listed listAttachmentsResult
	callJSON(t, session, "list_attachments", map[string]any{"messageId": search.Results[0].ID}, &listed)
	if len(listed.Attachments) != 20 || listed.Attachments[19].Filename != "part-19.bin" || listed.Truncation != (attachmentListTruncation{Attachments: true}) || !listed.Truncated {
		t.Fatalf("21 attachments = %d entries, truncation %+v (truncated %v)", len(listed.Attachments), listed.Truncation, listed.Truncated)
	}
}

func TestGetMessageLargeAttachments(t *testing.T) {
	t.Parallel()

	const header = "From: Fixture <fixture@croton.test>\r\nSubject: Synthetic large\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n"
	textParam := []testkit.BodyParam{{Name: "charset", Value: "utf-8"}}

	// UID 101: a short plain body and two 280 KiB base64 attachments.
	body := "Synthetic short body before two large attachments."
	attachment := strings.Repeat(strings.Repeat("A", 76)+"\r\n", (280<<10)/78)
	large := header + "Content-Type: multipart/mixed; boundary=large\r\n\r\n--large\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n"
	parts := []*testkit.BodyPart{{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: textParam, Size: uint32(len(body)), Lines: 1}}
	for _, name := range []string{"first.bin", "second.bin"} {
		large += "--large\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=" + name + "\r\n\r\n" + attachment
		parts = append(parts, &testkit.BodyPart{Kind: testkit.BodyPartBasic, Type: "application", Subtype: "octet-stream", Encoding: "base64", Size: uint32(len(attachment)),
			Disposition: &testkit.BodyDisposition{Value: "attachment", Params: []testkit.BodyParam{{Name: "filename", Value: name}}}})
	}
	large += "--large--\r\n"

	// UID 102: a plain body longer than a 16 KiB body bound.
	long := strings.Repeat(strings.Repeat("p", 78)+"\r\n", (20<<10)/80)

	// UID 103: an HTML-only body.
	html := "<html><head><style>p{}</style></head><body><p>Synthetic =\r\nHTML body</p></body></html>"

	// UID 104: a base64 plain body whose 74-column encoding is longer than a
	// 16 KiB body bound.
	encodedText := strings.Repeat("Synthetic base64 text.\n", 22000/23)
	encoded := base64.StdEncoding.EncodeToString([]byte(encodedText))
	var wrapped strings.Builder
	for len(encoded) > 74 {
		wrapped.WriteString(encoded[:74] + "\r\n")
		encoded = encoded[74:]
	}
	wrapped.WriteString(encoded + "\r\n")

	// UID 105: a quoted-printable plain body longer than a 16 KiB body bound,
	// cut inside a line.
	printable := strings.Repeat(strings.Repeat("q", 74)+"\r\n", (20<<10)/76)

	// UID 106: a plain body of three-byte runes longer than a 16 KiB body
	// bound, cut inside a rune.
	runes := strings.Repeat("€", (20<<10)/3)

	options := testkit.Options{
		Seen: []bool{true},
		Messages: []string{
			large,
			header + "Content-Type: text/plain; charset=utf-8\r\n\r\n" + long,
			header + "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" + html,
			header + "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" + wrapped.String(),
			header + "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" + printable,
			header + "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" + runes,
		},
		BodyStructures: []*testkit.BodyPart{
			{Kind: testkit.BodyPartMultipart, Subtype: "mixed", Params: []testkit.BodyParam{{Name: "boundary", Value: "large"}}, Children: parts},
			{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: textParam, Size: uint32(len(long)), Lines: uint32(len(long) / 80)},
			{Kind: testkit.BodyPartText, Type: "text", Subtype: "html", Params: textParam, Encoding: "quoted-printable", Size: uint32(len(html)), Lines: 2},
			{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: textParam, Encoding: "base64", Size: uint32(wrapped.Len()), Lines: uint32(wrapped.Len() / 76)},
			{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: textParam, Encoding: "quoted-printable", Size: uint32(len(printable)), Lines: uint32(len(printable) / 76)},
			{Kind: testkit.BodyPartText, Type: "text", Subtype: "plain", Params: textParam, Encoding: "8bit", Size: uint32(len(runes)), Lines: 1},
		},
	}
	server, adapter := startIntegrationAdapter(t, options)
	session := connectTestClient(t, Options{Mail: adapter})
	if len(large) < 560<<10 {
		t.Fatalf("large fixture is %d bytes", len(large))
	}

	var search wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
	ids := requireItems(t, "search", search.Results, 106, 105, 104, 103, 102, 101)

	before := len(server.Commands())
	var message getMessageResult
	callJSON(t, session, "get_message", map[string]any{"messageId": ids[101]}, &message)
	commands := requireWire(t, server, before, true)
	if message.Text != body || message.TextSource != "plain" || message.Truncated || message.Headers.Subject != "Synthetic large" {
		t.Fatalf("large message = %+v", message)
	}
	if len(message.Attachments) != 2 || message.Attachments[0].Filename != "first.bin" || message.Attachments[1].Filename != "second.bin" {
		t.Fatalf("large message attachments = %+v", message.Attachments)
	}
	structures := 0
	var sections []string
	for _, command := range commands {
		upper := strings.ToUpper(command.Raw)
		if strings.Contains(upper, "BODYSTRUCTURE") {
			structures++
		}
		for _, match := range fetchSection.FindAllStringSubmatch(upper, -1) {
			if !headerSection.MatchString(match[1]) {
				sections = append(sections, match[0])
			}
		}
	}
	if structures != 1 || len(sections) != 1 || sections[0] != "BODY.PEEK[1]" {
		t.Fatalf("get_message read %d structures and sections %q", structures, sections)
	}

	callJSON(t, session, "get_message", map[string]any{"messageId": ids[103]}, &message)
	if message.Text != "Synthetic HTML body" || message.TextSource != "html" || message.Truncated {
		t.Fatalf("HTML message = %+v", message)
	}

	_, adapter = startIntegrationAdapter(t, options, bridge.BoundsPatch{MaxBodyBytes: bridge.Int(16 << 10)})
	session = connectTestClient(t, Options{Mail: adapter})
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
	ids = requireItems(t, "bounded search", search.Results, 106, 105, 104, 103, 102, 101)
	callJSON(t, session, "get_message", map[string]any{"messageId": ids[102]}, &message)
	if len(message.Text) != 16<<10 || message.Text != long[:16<<10] || message.TextSource != "plain" || message.Truncation != (messageTruncation{Text: true}) || !message.Truncated {
		t.Fatalf("long message text is %d bytes, truncation %+v", len(message.Text), message.Truncation)
	}
	callJSON(t, session, "get_message", map[string]any{"messageId": ids[104]}, &message)
	if len(message.Text) < 11<<10 || !strings.HasPrefix(encodedText, message.Text) || message.TextSource != "plain" || message.Truncation != (messageTruncation{Text: true}) {
		t.Fatalf("long base64 message text is %d bytes, truncation %+v", len(message.Text), message.Truncation)
	}
	callJSON(t, session, "get_message", map[string]any{"messageId": ids[105]}, &message)
	if message.Text != printable[:16<<10] || message.TextSource != "plain" || message.Truncation != (messageTruncation{Text: true}) {
		t.Fatalf("long quoted-printable message text is %d bytes, truncation %+v", len(message.Text), message.Truncation)
	}
	callJSON(t, session, "get_message", map[string]any{"messageId": ids[106]}, &message)
	if message.Text != runes[:16<<10-1] || message.TextSource != "plain" || message.Truncation != (messageTruncation{Text: true}) {
		t.Fatalf("long UTF-8 message text is %d bytes, truncation %+v", len(message.Text), message.Truncation)
	}
}

// headersOnlySeed is one unseen synthetic message with the given header lines
// after its From, To and Subject.
func headersOnlySeed(uid uint32, lines ...string) testkit.MessageSeed {
	return testkit.MessageSeed{UID: uid, Body: "From: Sender <sender@croton.test>\r\nTo: Reader <reader@croton.test>\r\nSubject: Plan\r\n" + strings.Join(lines, "") + "\r\nSynthetic plain body.\r\n"}
}

func TestMessageHeadersOnly(t *testing.T) {
	t.Parallel()

	const bodySentinel = "Synthetic headers-only body"
	const repeatedCc = "Cc: <first@cc.test>\r\nCC: <second@cc.test>\r\n"
	references := "References:"
	for index := range 51 {
		references += fmt.Sprintf(" <ref-%02d@croton.test>\r\n", index)
	}
	filler := strings.Repeat("X-Filler: synthetic\r\n", 100)
	inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7303, Messages: []testkit.MessageSeed{
		{UID: 1, Body: "From: Sender <sender@croton.test>\r\nTo: Reader <reader@croton.test>\r\nCc: =?utf-8?q?Jos=C3=A9?= <copy@cc.test>\r\nBcc: Hidden <hidden@bcc.test>\r\n" +
			"Subject: Plan\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nMessage-ID: <plan@croton.test>\r\nIn-Reply-To: <ref-01@croton.test>\r\nReferences: <ref-00@croton.test> <ref-01@croton.test>\r\n" +
			"Content-Type: multipart/mixed; boundary=mix\r\n\r\n--mix\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>" + bodySentinel + " <a href=\"https://other.example/\">bank.example</a></p>\r\n" +
			"--mix\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=plan.bin\r\n\r\nAAAA\r\n--mix--\r\n"},
		headersOnlySeed(2, repeatedCc),
		headersOnlySeed(3, references),
		headersOnlySeed(4, filler, "Cc: <late@cc.test>\r\n"),
		headersOnlySeed(5),
		headersOnlySeed(6, repeatedCc, references),
		// The two Cc fields are the 4th and the 101st.
		headersOnlySeed(7, "Cc: <first@cc.test>\r\n", strings.Repeat("X-Filler: synthetic\r\n", 96), "Cc: <second@cc.test>\r\n"),
		headersOnlySeed(8, "Cc: <first@cc.test>\r\ncc : <second@cc.test>\r\n"),
		headersOnlySeed(9, "Cc: <first@cc.test>\r\nCc\r\n : <second@cc.test>\r\n"),
	}}
	server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
	var audit auditLog
	session := connectTestClient(t, Options{Mail: adapter, Audit: audit.Auditor()})
	ids := threadSentIDs(t, func(name string, arguments map[string]any, target any) {
		callJSON(t, session, name, arguments, target)
	}, "INBOX")["INBOX"]
	snapshot := server.Snapshot()

	// read requires one FETCH, of the header alone.
	read := func(t *testing.T, uid uint32) (string, messageHeadersResult) {
		t.Helper()
		before := len(server.Commands())
		result := callTool(t, session, "get_message", map[string]any{"messageId": ids[uid], "headersOnly": true})
		var headers messageHeadersResult
		decodeResult(t, result, &headers)
		var fetches []string
		for _, command := range requireWire(t, server, before, false) {
			if upper := strings.ToUpper(command.Raw); strings.Contains(upper, "FETCH") {
				fetches = append(fetches, upper)
			}
		}
		if len(fetches) != 1 || strings.Count(fetches[0], "BODY") != 1 || !strings.Contains(fetches[0], "BODY.PEEK[HEADER]") {
			t.Fatalf("UID %d read sent %q, want one header PEEK", uid, fetches)
		}
		return resultText(t, result), headers
	}

	t.Run("Projection", func(t *testing.T) {
		text, headers := read(t, 1)
		if !bytes.Contains(audit.Bytes(), []byte(`"get_message"`)) {
			t.Fatalf("audit missed the header read: %s", audit.Bytes())
		}
		for _, private := range []string{"croton.test", "cc.test", "José", "Plan"} {
			if bytes.Contains(audit.Bytes(), []byte(private)) {
				t.Fatalf("audit recorded %q: %s", private, audit.Bytes())
			}
		}

		var full getMessageResult
		callJSON(t, session, "get_message", map[string]any{"messageId": ids[1], "headersOnly": false, "includeLinks": true}, &full)
		if full.Headers.Cc != "José <copy@cc.test>" || len(full.Headers.References) != 2 || !strings.Contains(full.Text, bodySentinel) || len(full.Attachments) != 1 || len(full.Links) != 1 {
			t.Fatalf("ordinary read = %+v", full)
		}
		want := messageHeadersResult{HeadersOnly: true, ID: ids[1], Mailbox: "INBOX", UIDValidity: 7303, UID: 1, Size: full.Size, Headers: full.Headers}
		if !reflect.DeepEqual(headers, want) || full.ID != ids[1] || full.UID != 1 || full.Size <= 0 {
			t.Fatalf("headers = %+v, want %+v", headers, want)
		}

		var fields, headerFields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &fields); err != nil {
			t.Fatal(err)
		}
		if keys := slices.Sorted(maps.Keys(fields)); !slices.Equal(keys, []string{"headers", "headersOnly", "id", "mailbox", "size", "truncation", "uid", "uidvalidity"}) {
			t.Fatalf("result fields = %q", keys)
		}
		if err := json.Unmarshal(fields["headers"], &headerFields); err != nil {
			t.Fatal(err)
		}
		if keys := slices.Sorted(maps.Keys(headerFields)); !slices.Equal(keys, []string{"cc", "date", "from", "inReplyTo", "messageId", "references", "subject", "to"}) {
			t.Fatalf("header fields = %q", keys)
		}
		if strings.Contains(text, "Hidden") || strings.Contains(text, "hidden@bcc.test") {
			t.Fatalf("header read showed Bcc: %s", text)
		}
	})

	t.Run("Truncation", func(t *testing.T) {
		for uid, want := range map[uint32]messageTruncation{2: {Headers: true}, 3: {References: true}, 4: {HeaderCount: true}, 6: {Headers: true, References: true}, 7: {Headers: true, HeaderCount: true}, 8: {Headers: true}, 9: {Headers: true}} {
			text, headers := read(t, uid)
			if headers.Truncation != want || !headers.Truncated || headers.Headers.To != "Reader <reader@croton.test>" || strings.Contains(text, "@cc.test") || strings.Contains(text, `"cc"`) {
				t.Fatalf("UID %d = %s", uid, text)
			}
			var full getMessageResult
			result := callTool(t, session, "get_message", map[string]any{"messageId": ids[uid]})
			decodeResult(t, result, &full)
			if strings.Contains(resultText(t, result), `"cc"`) || !full.Truncated || !reflect.DeepEqual(headers.Headers, full.Headers) || headers.Truncation != full.Truncation {
				t.Errorf("UID %d = %s, ordinary read %+v", uid, text, full)
			}
		}
	})

	t.Run("Arguments", func(t *testing.T) {
		before := len(server.Commands())
		for _, extra := range []string{`"headersOnly":true,"includeLinks":true`, `"headersOnly":"true"`} {
			raw := json.RawMessage(`{"messageId":"` + ids[1] + `",` + extra + `}`)
			requireToolError(t, callTool(t, session, "get_message", raw), errInvalidArgument)
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("rejected arguments reached the wire: %+v", commands)
		}

		// An explicit false is the same read as omission, with or without links.
		for _, links := range []bool{false, true} {
			var texts []string
			var transcripts [][]string
			for _, arguments := range []map[string]any{
				{"messageId": ids[1], "includeLinks": links},
				{"messageId": ids[1], "includeLinks": links, "headersOnly": false},
			} {
				before := len(server.Commands())
				texts = append(texts, resultText(t, callTool(t, session, "get_message", arguments)))
				transcripts = append(transcripts, fetchTranscript(server, before))
			}
			if texts[0] != texts[1] || !slices.Equal(transcripts[0], transcripts[1]) || !strings.Contains(texts[0], bodySentinel) || strings.Contains(texts[0], "headersOnly") || strings.Contains(texts[0], `"linkStatus"`) != links {
				t.Fatalf("headersOnly false changed the read with includeLinks %v: %s / %s", links, texts[0], texts[1])
			}
		}

		// Only includeLinks true conflicts with headersOnly true.
		var headers messageHeadersResult
		callJSON(t, session, "get_message", map[string]any{"messageId": ids[1], "headersOnly": true, "includeLinks": false}, &headers)
		if !headers.HeadersOnly || headers.ID != ids[1] {
			t.Fatalf("header read with includeLinks false = %+v", headers)
		}
	})

	requireNoWrites(t, server, snapshot)

	// A header the ordinary read refuses is refused with the same code, also
	// when the malformed line lies past the 100 kept fields. The bodies change
	// only after the search, which refuses such a header too.
	t.Run("Refusals", func(t *testing.T) {
		const badWord = "X-Kept: yes\r\nIn-Reply-To: =?utf-8?B?***?=\r\n"
		const badLine = "synthetic line without a separator\r\n"
		for _, tc := range []struct {
			name  string
			lines []string
			want  string
		}{
			{"encoded word", []string{badWord}, errInternal},
			{"late line", []string{filler, badLine}, errUnavailable},
			{"encoded word and late line", []string{badWord, filler, badLine}, errUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if err := server.SetMessageBody("INBOX", 5, headersOnlySeed(5, tc.lines...).Body); err != nil {
					t.Fatal(err)
				}
				for _, headersOnly := range []bool{false, true} {
					requireToolError(t, callTool(t, session, "get_message", map[string]any{"messageId": ids[5], "headersOnly": headersOnly}), tc.want)
				}
			})
		}
	})

	// The adapter alone drops a malformed line past the 100 kept fields, which
	// does not hide a Cc repeated after it. The fake cannot split such a message,
	// so it serves an empty text section.
	t.Run("LateLine", func(t *testing.T) {
		const firstCc = "Cc: <first@cc.test>\r\n"
		const badLine = "synthetic line without a separator\r\n"
		for _, tc := range []struct {
			name, last, cc string
			want           bridge.Truncation
		}{
			{"one Cc", "", "<first@cc.test>", bridge.Truncation{HeaderCount: true}},
			{"repeated Cc", "Cc: <second@cc.test>\r\n", "", bridge.Truncation{Headers: true, HeaderCount: true}},
		} {
			if err := server.SetMessageBody("INBOX", 5, headersOnlySeed(5, firstCc, filler, badLine, tc.last).Body); err != nil {
				t.Fatal(err)
			}
			message, err := adapter.GetMessage(t.Context(), ids[5])
			if err != nil || message.Headers.Cc != tc.cc || message.Truncation != tc.want || message.TextSource != bridge.TextSourcePlain {
				t.Errorf("%s = %+v, %v", tc.name, message, err)
			}
		}
	})

	t.Run("Identity", func(t *testing.T) {
		if err := server.ReplaceUIDValidity("INBOX", 7304); err != nil {
			t.Fatal(err)
		}
		// A fallback to the ordinary read would examine the mailbox again before
		// failing with the same code.
		before := len(server.Commands())
		requireToolError(t, callTool(t, session, "get_message", map[string]any{"messageId": ids[1], "headersOnly": true}), errStaleID)
		examines := 0
		for _, command := range requireWire(t, server, before, false) {
			switch command.Name {
			case "EXAMINE":
				examines++
			case "UID":
				t.Fatalf("stale ID reached a message command: %q", command.Raw)
			}
		}
		if examines != 1 {
			t.Fatalf("stale ID sent %d EXAMINE commands, want 1", examines)
		}

		// The ordinary read of each ID would succeed, so a fallback shows too.
		for id, metadata := range map[string]bridge.MessageMetadata{
			"opaque-target": identity("opaque-other", 7),
			"opaque-bare":   {ID: "opaque-bare", Mailbox: "INBOX"},
		} {
			mail := &fakeMail{metadata: identity(id, 7), body: []byte("Subject: Plan\r\n\r\nbody\r\n"), headers: map[string]bridge.MessageHeaders{id: {Metadata: metadata}}}
			requireToolError(t, callTool(t, connectTestClient(t, Options{Mail: mail}), "get_message", map[string]any{"messageId": id, "headersOnly": true}), errUnavailable)
			if mail.headerReads != 1 {
				t.Fatalf("%s took %d header reads, want 1", id, mail.headerReads)
			}
		}
	})
}

func TestSearchMailCursorPages(t *testing.T) {
	t.Parallel()

	// 120 matching messages take UIDs 101-220.
	messages := make([]string, 120)
	for index := range messages {
		messages[index] = fmt.Sprintf("From: Fixture <fixture@croton.test>\r\nSubject: Synthetic page %d\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n\r\nSynthetic page body.\r\n", index)
	}
	server, adapter := startIntegrationAdapter(t, testkit.Options{Messages: messages})
	session := connectTestClient(t, Options{Mail: adapter})

	var pages []wireSearch
	next := uint32(220)
	arguments := map[string]any{"mailbox": "INBOX", "limit": 50}
	for index, size := range []int{50, 50, 20} {
		var page wireSearch
		callJSON(t, session, "search_mail", arguments, &page)
		if len(page.Results) != size {
			t.Fatalf("page %d has %d results, want %d", index, len(page.Results), size)
		}
		for _, item := range page.Results {
			if item.UID != next {
				t.Fatalf("page %d UID %d, want %d", index, item.UID, next)
			}
			next--
		}
		last := index == 2
		if page.Truncated == last || (page.NextCursor == "") != last {
			t.Fatalf("page %d truncated %v, nextCursor %q", index, page.Truncated, page.NextCursor)
		}
		pages = append(pages, page)
		arguments = map[string]any{"mailbox": "INBOX", "limit": 50, "cursor": page.NextCursor}
	}

	cursor := pages[0].NextCursor
	tampered := []byte(cursor)
	tampered[len(tampered)/2] ^= 1
	before := len(server.Commands())
	for _, arguments := range []map[string]any{
		{"mailbox": "Archive", "cursor": cursor},
		{"mailbox": "INBOX", "unreadOnly": true, "cursor": cursor},
		{"mailbox": "INBOX", "subject": "Synthetic", "cursor": cursor},
		{"mailbox": "INBOX", "cursor": string(tampered)},
		{"mailbox": "INBOX", "cursor": pages[0].Results[0].ID},
	} {
		requireToolError(t, callTool(t, session, "search_mail", arguments), errInvalidArgument)
	}
	if commands := server.Commands()[before:]; len(commands) != 0 {
		t.Fatalf("rejected cursors reached the wire: %+v", commands)
	}
	requireWire(t, server, 0, false)

	// The generation changes after the first page's EXAMINE.
	_, adapter = startIntegrationAdapter(t, testkit.Options{Messages: messages, Scenario: testkit.Scenario{UIDValidityAfterExamine: 9002}})
	session = connectTestClient(t, Options{Mail: adapter})
	var first wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 50}, &first)
	requireToolError(t, callTool(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 50, "cursor": first.NextCursor}), errStaleID)

	// Pages the output budget shrinks still resume below their last result.
	for index := range messages {
		messages[index] = fmt.Sprintf("From: Fixture <fixture@croton.test>\r\nSubject: Synthetic page %d %s\r\n\r\nSynthetic page body.\r\n", index, strings.Repeat("s", 3000))
	}
	_, adapter = startIntegrationAdapter(t, testkit.Options{Messages: messages}, bridge.BoundsPatch{MaxOutputBytes: bridge.Int(400000)})
	session = connectTestClient(t, Options{Mail: adapter})
	next, shrunk := uint32(220), false
	arguments = map[string]any{"mailbox": "INBOX", "limit": 50}
	for calls := 0; ; calls++ {
		if calls == 20 {
			t.Fatal("shrunk pages did not finish")
		}
		var page wireSearch
		callJSON(t, session, "search_mail", arguments, &page)
		shrunk = shrunk || len(page.Results) < 50 && page.NextCursor != ""
		for _, item := range page.Results {
			if item.UID != next {
				t.Fatalf("shrunk page UID %d, want %d", item.UID, next)
			}
			next--
		}
		if page.NextCursor == "" {
			break
		}
		arguments = map[string]any{"mailbox": "INBOX", "limit": 50, "cursor": page.NextCursor}
	}
	if next != 100 || !shrunk {
		t.Fatalf("shrunk pages ended at UID %d (shrunk %v), want every match", next+1, shrunk)
	}

	// A single result over the output budget keeps its identity and cursor.
	oversized := []string{messages[0], "From: Fixture <fixture@croton.test>\r\nSubject: " + strings.Repeat("<", 20000) + "\r\n\r\nSynthetic page body.\r\n"}
	_, adapter = startIntegrationAdapter(t, testkit.Options{Messages: oversized}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
	session = connectTestClient(t, Options{Mail: adapter})
	var single, rest wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 1}, &single)
	if len(single.Results) != 1 || single.Results[0].UID != 102 || !single.Truncated || single.NextCursor == "" {
		t.Fatalf("oversized single result = %d results, truncated %v, cursor %q", len(single.Results), single.Truncated, single.NextCursor)
	}
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "limit": 1, "cursor": single.NextCursor}, &rest)
	if len(rest.Results) != 1 || rest.Results[0].UID != 101 {
		t.Fatalf("page after oversized result has %d results", len(rest.Results))
	}

	// An oversized terminal result is cut, not the page.
	_, adapter = startIntegrationAdapter(t, testkit.Options{Messages: oversized[1:]}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
	session = connectTestClient(t, Options{Mail: adapter})
	var terminal wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &terminal)
	if len(terminal.Results) != 1 || !terminal.Results[0].MetadataTruncated || terminal.Truncated || terminal.NextCursor != "" {
		t.Fatalf("oversized terminal result = %d results, truncated %v, cursor %q", len(terminal.Results), terminal.Truncated, terminal.NextCursor)
	}

	// A lone match fills a page of limit 1, which leaves the older window
	// of a body-text search unexamined; its cursor ends the search with an empty page.
	seenFlags := make([]bool, 700)
	for index := range 699 {
		seenFlags[index] = true
	}
	_, adapter = startIntegrationAdapter(t, testkit.Options{Messages: slices.Repeat(messages[:100], 7), Seen: seenFlags})
	session = connectTestClient(t, Options{Mail: adapter})
	var lone, after wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "text": "Synthetic page body", "unreadOnly": true, "limit": 1}, &lone)
	if len(lone.Results) != 1 || lone.Results[0].UID != 800 || !lone.Truncated || lone.NextCursor == "" {
		t.Fatalf("lone match = %d results, truncated %v, cursor %q", len(lone.Results), lone.Truncated, lone.NextCursor)
	}
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX", "text": "Synthetic page body", "unreadOnly": true, "limit": 1, "cursor": lone.NextCursor}, &after)
	if len(after.Results) != 0 || after.Truncated || after.NextCursor != "" {
		t.Fatalf("page after lone match = %d results, truncated %v, cursor %q; want an empty last page", len(after.Results), after.Truncated, after.NextCursor)
	}
}

// TestAdapterRejectsWideSearchReply answers every window SEARCH with one
// reply above 4096 bytes, which only search_mail accepts, and only without
// body text.
func TestAdapterRejectsWideSearchReply(t *testing.T) {
	t.Parallel()

	server, adapter := startIntegrationAdapter(t, testkit.Options{Scenario: testkit.Scenario{
		SearchResponse:         "* OK " + strings.Repeat("X", 4<<10) + "\r\n* SEARCH 101",
		ExactUIDSearchResponse: "* SEARCH 101",
	}})
	session := connectTestClient(t, Options{Mail: adapter})

	var search wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
	if len(search.Results) != 1 {
		t.Fatalf("search_mail returned %d results, want 1", len(search.Results))
	}
	if folders := searchFolders(t, session, map[string]any{"mailboxes": []string{"INBOX"}}); folderStatuses(folders) != errBoundsExceeded {
		t.Fatalf("search_folders statuses = %s, want bounds_exceeded", folderStatuses(folders))
	}

	for tool, arguments := range map[string]map[string]any{
		"get_thread":               {"messageId": search.Results[0].ID},
		"select_digest_candidates": {"mailbox": "INBOX"},
	} {
		mark := len(server.Commands())
		requireToolError(t, callTool(t, session, tool, arguments), errBoundsExceeded)
		if !slices.ContainsFunc(server.Commands()[mark:], func(command testkit.Command) bool {
			return strings.Contains(command.Raw, "UID SEARCH") && strings.Contains(command.Raw, "1:102")
		}) {
			t.Fatalf("%s was refused before its window SEARCH", tool)
		}
	}
}

func TestReadToolsUnavailableOverTheWire(t *testing.T) {
	t.Parallel()

	t.Run("stale_id", func(t *testing.T) {
		t.Parallel()

		// The generation changes after the search's EXAMINE; every selected
		// read refuses before any FETCH, so no BODYSTRUCTURE is needed.
		options := wireFixture()
		options.BodyStructures, options.Scenario.UIDValidityAfterExamine = nil, 9002
		_, adapter := startIntegrationAdapter(t, options)
		session := connectTestClient(t, Options{Mail: adapter})

		var search wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
		if len(search.Results) == 0 {
			t.Fatal("fixture search is empty")
		}
		for _, tool := range []string{"get_message", "get_thread", "list_attachments"} {
			requireToolError(t, callTool(t, session, tool, map[string]any{"messageId": search.Results[0].ID}), errStaleID)
		}
	})

	t.Run("bridge_gone", func(t *testing.T) {
		t.Parallel()

		server, adapter := startIntegrationAdapter(t, wireFixture())
		session := connectTestClient(t, Options{Mail: adapter})
		var search wireSearch
		callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &search)
		if len(search.Results) == 0 {
			t.Fatal("fixture search is empty")
		}
		if err := server.Close(); err != nil {
			t.Fatalf("close fake server: %v", err)
		}

		for tool, arguments := range readCalls {
			if arguments["messageId"] != nil {
				arguments = map[string]any{"messageId": search.Results[0].ID}
			}
			requireToolError(t, callTool(t, session, tool, arguments), errUnavailable)
		}
	})
}
