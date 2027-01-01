package mcpserver

import (
	"context"
	"encoding/base64"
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
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

const selectedSentinel = "selected-attachment-sentinel"

// selectedBody is a plain synthetic message, or with files a multipart one
// whose text comes first and each file is an attachment holding the
// sentinel.
func selectedBody(subject, text string, files ...string) string {
	header := "From: Sender <sender@example.test>\r\nTo: Owner <owner@croton.test>\r\nSubject: " + subject + "\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n"
	if len(files) == 0 {
		return header + "Content-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n"
	}
	body := header + "Content-Type: multipart/mixed; boundary=selected\r\n\r\n"
	if text != "" {
		body += "--selected\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text + "\r\n"
	}
	for _, file := range files {
		body += "--selected\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=\"" + file + "\"\r\n\r\n" +
			base64.StdEncoding.EncodeToString([]byte(selectedSentinel)) + "\r\n"
	}
	return body + "--selected--\r\n"
}

// selectedMailboxes holds INBOX UIDs 1 to 4, a message filed in Folders/Work
// whose file is an attachment, one each in Folders/Old, Folders/Gone and
// Folders/Emptied and three in Folders/Slow.
func selectedMailboxes() []testkit.MailboxSeed {
	seed := func(uid uint32, subject string) testkit.MessageSeed {
		return testkit.MessageSeed{UID: uid, Body: selectedBody(subject, "Synthetic "+strings.ToLower(subject)+" body")}
	}
	return []testkit.MailboxSeed{
		{Name: "INBOX", UIDValidity: 8101, Messages: []testkit.MessageSeed{seed(1, "Inbox one"), seed(2, "Inbox two"), seed(3, "Inbox three"), seed(4, "Inbox four")}},
		{Name: "Folders", Attributes: []string{`\Noselect`}},
		{Name: "Folders/Work", UIDValidity: 8102, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Invoice", "Synthetic invoice body", "invoice.pdf")}}},
		{Name: "Folders/Old", UIDValidity: 8103, Messages: []testkit.MessageSeed{seed(1, "Old one")}},
		{Name: "Folders/Slow", UIDValidity: 8104, Messages: []testkit.MessageSeed{seed(1, "Slow one"), seed(2, "Slow two"), seed(3, "Slow three")}},
		{Name: "Folders/Gone", UIDValidity: 8105, Messages: []testkit.MessageSeed{seed(1, "Gone one")}},
		{Name: "Folders/Emptied", UIDValidity: 8106, Messages: []testkit.MessageSeed{seed(1, "Emptied one")}},
	}
}

// selectedIDs maps "mailbox/uid" to the opaque ID search_mail returns.
func selectedIDs(t *testing.T, session *mcp.ClientSession) map[string]string {
	t.Helper()
	ids := map[string]string{}
	call := func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }
	for mailbox, uids := range threadSentIDs(t, call, "INBOX", "Folders/Work", "Folders/Old", "Folders/Slow", "Folders/Gone", "Folders/Emptied") {
		for uid, id := range uids {
			ids[fmt.Sprintf("%s/%d", mailbox, uid)] = id
		}
	}
	return ids
}

// getSelected calls get_messages with ids alone and returns its result as
// callSelected does.
func getSelected(t *testing.T, session *mcp.ClientSession, ids ...string) getMessagesResult {
	t.Helper()
	_, result := callSelected(t, session, map[string]any{}, ids...)
	return result
}

// callSelected calls get_messages with ids added to options, returns its text
// and result, and requires a bounded result, free of attachment bytes, whose
// rows keep the requested IDs in order and that always carries truncated.
func callSelected(t *testing.T, session *mcp.ClientSession, options map[string]any, ids ...string) (string, getMessagesResult) {
	t.Helper()
	arguments := maps.Clone(options)
	arguments["messageIds"] = ids
	called := callTool(t, session, getMessagesTool, arguments)
	text := resultText(t, called)
	if len(text) > maxToolResultBytes || !strings.Contains(text, `"truncated":`) || strings.Contains(text, selectedSentinel) ||
		strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(selectedSentinel))) {
		t.Fatalf("get_messages result of %d bytes: %.300s", len(text), text)
	}
	var result getMessagesResult
	decodeResult(t, called, &result)
	if len(result.Results) != len(ids) {
		t.Fatalf("get_messages returned %d rows for %d IDs", len(result.Results), len(ids))
	}
	for index, row := range result.Results {
		if row.ID != ids[index] || (row.Status == selectedMessageOK) != (row.Message != nil) || (row.Status == selectedMessageError) != (row.Code != "") {
			t.Fatalf("row %d = %+v, want id %q", index, row, ids[index])
		}
	}
	return text, result
}

// findSelected calls get_messages with find, a string as findText or a
// []string as findTexts, and returns rowStatuses and truncated. It requires
// the requested IDs in order and exactly the JSON keys each status has, so no
// field carries message contents and only an ok row has a textMatch, or
// textMatches with one element per term.
func findSelected(t *testing.T, session *mcp.ClientSession, find any, ids ...string) (rows string, truncated bool) {
	t.Helper()
	field, answer := "findText", "textMatch"
	terms, many := find.([]string)
	if many {
		field, answer = "findTexts", "textMatches"
	}
	called := callTool(t, session, getMessagesTool, map[string]any{"messageIds": ids, field: find})
	var result getMessagesResult
	decodeResult(t, called, &result)
	var fields map[string]json.RawMessage
	decodeResult(t, called, &fields)
	var rowFields []map[string]json.RawMessage
	if err := json.Unmarshal(fields["results"], &rowFields); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, []string{"results", "truncated"}) || len(rowFields) != len(ids) {
		t.Fatalf("get_messages returned %q with %d rows for %d IDs", got, len(rowFields), len(ids))
	}
	keys := map[string][]string{
		selectedMessageOK:      {"id", "status", answer},
		selectedMessageError:   {"code", "id", "status"},
		selectedMessageSkipped: {"id", "status"},
	}
	for index, row := range result.Results {
		if got := slices.Sorted(maps.Keys(rowFields[index])); row.ID != ids[index] || !slices.Equal(got, keys[row.Status]) {
			t.Fatalf("row %d = %q with keys %q, want id %q with keys %q", index, row.ID, got, ids[index], keys[row.Status])
		}
		if many && row.Status == selectedMessageOK && len(row.TextMatches) != len(terms) {
			t.Fatalf("row %d has textMatches %q for %d terms", index, row.TextMatches, len(terms))
		}
	}
	return rowStatuses(result), result.Truncated
}

// requireLinkHosts calls get_messages with linkHostsOnly and requires exactly
// these rows and truncated, so no other field of any message.
func requireLinkHosts(t *testing.T, session *mcp.ClientSession, ids []string, truncated bool, rows ...string) {
	t.Helper()
	want := fmt.Sprintf(`{"results":[%s],"truncated":%t}`, strings.Join(rows, ","), truncated)
	called := callTool(t, session, getMessagesTool, map[string]any{"messageIds": ids, "linkHostsOnly": true})
	if got := resultText(t, called); called.IsError || got != want {
		t.Fatalf("link hosts = %.2000s, want %s", got, want)
	}
}

// hostsRow is the ok row linkHostsOnly returns for id.
func hostsRow(id, linkStatus string, hosts ...string) string {
	quoted := make([]string, len(hosts))
	for index, host := range hosts {
		quoted[index] = `"` + host + `"`
	}
	return `{"id":"` + id + `","status":"ok","linkStatus":"` + linkStatus + `","hosts":[` + strings.Join(quoted, ",") + `]}`
}

// requireExcerpts calls get_messages with term and includeMatchExcerpt and
// requires exactly these rows and truncated, so no other field of any message.
func requireExcerpts(t *testing.T, session *mcp.ClientSession, term string, ids []string, truncated bool, rows ...string) {
	t.Helper()
	want := fmt.Sprintf(`{"results":[%s],"truncated":%t}`, strings.Join(rows, ","), truncated)
	called := callTool(t, session, getMessagesTool, map[string]any{"messageIds": ids, "findText": term, "includeMatchExcerpt": true})
	if got := resultText(t, called); called.IsError || got != want {
		t.Fatalf("excerpts of %.40q = %.2000s, want %.2000s", term, got, want)
	}
}

// excerptRow is the found row includeMatchExcerpt returns for id.
func excerptRow(id, excerpt string, truncated bool) string {
	return fmt.Sprintf(`{"id":"%s","status":"ok","textMatch":"found","matchExcerpt":"%s","excerptTruncated":%t}`, id, excerpt, truncated)
}

// matchRow is the ok row findText returns for id without an excerpt.
func matchRow(id, match string) string {
	return `{"id":"` + id + `","status":"ok","textMatch":"` + match + `"}`
}

// linkedBody is a synthetic HTML message holding body.
func linkedBody(body string) string {
	return linkSeed(1, "Content-Type: text/html; charset=utf-8\r\n", body).Body
}

// findFixture serves bodies as INBOX UIDs 1 onwards and returns their IDs in
// the same order.
func findFixture(t *testing.T, bounds bridge.BoundsPatch, bodies ...string) (*threadSentFixture, *mcp.ClientSession, []string) {
	t.Helper()
	messages := make([]testkit.MessageSeed, len(bodies))
	for index, body := range bodies {
		messages[index] = testkit.MessageSeed{UID: uint32(index + 1), Body: body}
	}
	f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8301, Messages: messages}}}, bounds, 0)
	session := connectTestClient(t, Options{Mail: f.adapter})
	byUID := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX")["INBOX"]
	ids := make([]string, len(bodies))
	for index := range bodies {
		ids[index] = byUID[uint32(index+1)]
	}
	return f, session, ids
}

// rowStatuses renders each row as its status, then its textMatch, its
// textMatches joined by commas, or its code.
func rowStatuses(result getMessagesResult) string {
	var statuses []string
	for _, row := range result.Results {
		statuses = append(statuses, strings.TrimSuffix(row.Status+":"+row.TextMatch+strings.Join(row.TextMatches, ",")+row.Code, ":"))
	}
	return strings.Join(statuses, " ")
}

// holdSlow holds every UID FETCH in Folders/Slow while armed, until the
// returned release runs, and closes held once the first is held. Register
// release once the server has started, so it runs before the server closes.
func holdSlow(options *testkit.StatefulOptions, server **testkit.Server, armed *atomic.Bool) (release func(), held <-chan struct{}) {
	gate, holding := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	options.BeforeUIDFetch = func() {
		if armed.Load() && lastExamined(*server) == "Folders/Slow" {
			holdOnce.Do(func() { close(holding) })
			<-gate
		}
	}
	return func() { releaseOnce.Do(func() { close(gate) }) }, holding
}

// fetchedText reports whether the last command fetched a message's first
// body section, its text here.
func fetchedText(server *testkit.Server) bool {
	commands := server.Commands()
	return strings.Contains(strings.ToUpper(commands[len(commands)-1].Raw), "BODY.PEEK[1]")
}

// singleHeaders returns the JSON get_message returns for id with headersOnly
// true.
func singleHeaders(t *testing.T, session *mcp.ClientSession, id string) string {
	t.Helper()
	called := callTool(t, session, "get_message", map[string]any{"messageId": id, "headersOnly": true})
	decodeResult(t, called, &messageHeadersResult{})
	return resultText(t, called)
}

func TestGetMessages(t *testing.T) {
	t.Parallel()

	// Three IDs across two folders come back in request order, each as
	// get_message returns it, from EXAMINE, BODYSTRUCTURE and PEEK reads
	// alone: no attachment bytes and no flag change.
	t.Run("Read", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		snapshot := f.server.Snapshot()

		requested := []string{ids["INBOX/3"], ids["Folders/Work/1"], ids["INBOX/1"]}
		before := len(f.server.Commands())
		result := getSelected(t, session, requested...)
		commands := requireWire(t, f.server, before, true)
		if rowStatuses(result) != "ok ok ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", rowStatuses(result), result.Truncated)
		}
		want := []struct {
			mailbox     string
			uidValidity uint32
			subject     string
			text        string
		}{{"INBOX", 8101, "Inbox three", "Synthetic inbox three body"}, {"Folders/Work", 8102, "Invoice", "Synthetic invoice body"}, {"INBOX", 8101, "Inbox one", "Synthetic inbox one body"}}
		for index, row := range result.Results {
			message := row.Message
			if message.ID != requested[index] || message.Mailbox != want[index].mailbox || message.UIDValidity != want[index].uidValidity || message.UID == 0 ||
				message.Headers.Subject != want[index].subject || message.Headers.From != "Sender <sender@example.test>" || !strings.Contains(message.Text, want[index].text) || message.TextSource != "plain" {
				t.Fatalf("row %d message = %+v", index, message)
			}
		}
		if attachments := result.Results[1].Message.Attachments; len(attachments) != 1 || attachments[0].Filename != "invoice.pdf" || attachments[0].Disposition != "attachment" {
			t.Fatalf("invoice attachments = %+v", attachments)
		}

		// The only body sections read are each message's text; the
		// invoice's file, section 2, is never fetched.
		structures, sections := 0, []string{}
		for _, command := range commands {
			upper := strings.ToUpper(command.Raw)
			if command.Name == "SELECT" {
				t.Fatalf("read selected a mailbox read-write: %q", command.Raw)
			}
			if strings.Contains(upper, "BODYSTRUCTURE") {
				structures++
			}
			for _, match := range fetchSection.FindAllStringSubmatch(upper, -1) {
				if !headerSection.MatchString(match[1]) {
					sections = append(sections, match[0])
				}
			}
		}
		if structures != 3 || fmt.Sprint(sections) != "[BODY.PEEK[1] BODY.PEEK[1] BODY.PEEK[1]]" {
			t.Fatalf("get_messages read %d structures and sections %v", structures, sections)
		}
		if fmt.Sprint(examined(f.server, before)) != "[INBOX INBOX Folders/Work Folders/Work INBOX INBOX]" {
			t.Fatalf("examined %v", examined(f.server, before))
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("get_messages changed mailbox state")
		}

		// Each message is exactly what get_message returns for its ID.
		for index, id := range requested {
			var single getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": id}, &single)
			if !reflect.DeepEqual(&single, result.Results[index].Message) {
				t.Fatalf("row %d = %+v, get_message = %+v", index, result.Results[index].Message, single)
			}
		}
	})

	// With includeLinks true each message is what get_message returns with it,
	// from the reads a call without it makes, and a stale ID's row carries no
	// message. Omitted and false return the existing result, and a malformed or
	// combined option beside a readable ID is refused before any Bridge
	// command.
	t.Run("Links", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		anchor := linkSeed(1, "Content-Type: text/html; charset=utf-8\r\n", `<p>Pay <a href="https://other.test/private-path?token=secret-query#secret-fragment">bank.test</a></p>`)
		if err := f.server.SetMessageBody("INBOX", 1, anchor.Body); err != nil {
			t.Fatal(err)
		}
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}

		// The plain message, then the older linked one, then the stale ID.
		requested := []string{ids["INBOX/2"], ids["INBOX/1"], ids["Folders/Old/1"]}
		var transcripts [][]string
		var texts []string
		var result getMessagesResult
		for _, options := range []map[string]any{{}, {"includeLinks": false}, {"includeLinks": true}} {
			before := len(f.server.Commands())
			var text string
			text, result = callSelected(t, session, options, requested...)
			requireWire(t, f.server, before, true)
			if rowStatuses(result) != "ok ok error:stale_id" || result.Truncated || !strings.Contains(text, `{"id":"`+requested[2]+`","status":"error","code":"stale_id"}`) {
				t.Fatalf("%v: rows = %s, truncated %v", options, rowStatuses(result), result.Truncated)
			}
			texts = append(texts, text)
			transcripts = append(transcripts, fetchTranscript(f.server, before))
		}
		if len(transcripts[0]) == 0 || !slices.Equal(transcripts[0], transcripts[1]) || !slices.Equal(transcripts[0], transcripts[2]) {
			t.Fatalf("transcripts differ: %q", transcripts)
		}
		if texts[0] != texts[1] || strings.Contains(texts[0], `"links"`) || strings.Contains(texts[0], `"linkStatus"`) {
			t.Fatalf("results without links differ: %s / %s", texts[0], texts[1])
		}
		for _, part := range []string{"private-path", "token", "secret-query", "secret-fragment"} {
			if strings.Contains(texts[2], part) {
				t.Fatalf("result kept %q of the destination: %s", part, texts[2])
			}
		}
		plain, linked := result.Results[0].Message, result.Results[1].Message
		if plain.LinkStatus != "unavailable" || plain.Links != nil || linked.LinkStatus != "complete" || !slices.Equal(linked.Links, []bridge.LinkHost{{Caption: "bank.test", Host: "other.test"}}) {
			t.Fatalf("plain = %+v, linked = %+v", plain, linked)
		}
		for index, message := range []*getMessageResult{plain, linked} {
			var single getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": requested[index], "includeLinks": true}, &single)
			if !reflect.DeepEqual(&single, message) {
				t.Fatalf("row %d = %+v, get_message = %+v", index, message, single)
			}
		}

		before := len(f.server.Commands())
		for _, field := range []string{
			`"includeLinks":null`, `"includeLinks":"true"`, `"includeLinks":1`, `"IncludeLinks":true`,
			`"includeLinks":true,"findText":"pay"`, `"includeLinks":true,"findTexts":["pay"]`,
		} {
			requireToolError(t, callTool(t, session, getMessagesTool, json.RawMessage(`{"messageIds":["`+requested[1]+`"],`+field+`}`)), errInvalidArgument)
		}
		if len(f.server.Commands()) != before {
			t.Fatal("a refused option reached Bridge")
		}
		// False beside a term is the term's check alone.
		called := callTool(t, session, getMessagesTool, map[string]any{"messageIds": requested[1:2], "includeLinks": false, "findText": "pay"})
		if got, want := resultText(t, called), `{"results":[{"id":"`+requested[1]+`","status":"ok","textMatch":"found"}],"truncated":false}`; got != want {
			t.Fatalf("false with findText = %s, want %s", got, want)
		}
	})

	// With linkHostsOnly true a plain message, one linking to a host twice
	// then another, and a stale ID keep their order and statuses, with only
	// distinct hosts from the reads includeLinks makes.
	t.Run("Hosts", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		if err := f.server.SetMessageBody("INBOX", 1, linkedBody(`<p>Pay <a href="https://Other.test/a?token=x">bank.test</a> <a href="http://other.test:8080/">Again</a> <a href="https://bank.test/">Bank</a></p>`)); err != nil {
			t.Fatal(err)
		}
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}

		requested := []string{ids["INBOX/2"], ids["INBOX/1"], ids["Folders/Old/1"]}
		before := len(f.server.Commands())
		callSelected(t, session, map[string]any{"includeLinks": true}, requested...)
		ordinary := fetchTranscript(f.server, before)

		before = len(f.server.Commands())
		requireLinkHosts(t, session, requested, false,
			hostsRow(requested[0], "unavailable"),
			hostsRow(requested[1], "complete", "other.test", "bank.test"),
			`{"id":"`+requested[2]+`","status":"error","code":"stale_id"}`)
		requireWire(t, f.server, before, true)
		if hosts := fetchTranscript(f.server, before); len(hosts) == 0 || !slices.Equal(hosts, ordinary) {
			t.Fatalf("linkHostsOnly sent %q, want %q", hosts, ordinary)
		}
	})

	// Where output shrinking replaces a row, or cuts only text, linkHostsOnly
	// keeps the includeLinks result's rows, codes, hosts and statuses. Shrink
	// compares the two where links alone are dropped.
	t.Run("HostsBound", func(t *testing.T) {
		t.Parallel()

		small := selectedBody("Small", "Synthetic")
		f, session, ids := findFixture(t, bridge.BoundsPatch{}, small, small, small, small)
		const anchor = `<a href="https://other.test/"></a>`
		// Each '<' of a subject is six JSON bytes that cannot shrink.
		for uid, body := range map[uint32]string{
			1: selectedBody(strings.Repeat("<", 12000), anchor),
			2: selectedBody(strings.Repeat("<", 10000), anchor),
			3: selectedBody("Long", anchor+strings.Repeat("l", 70000)),
			4: selectedBody("Short", anchor+strings.Repeat("s", 40000)),
		} {
			if err := f.server.SetMessageBody("INBOX", uid, strings.Replace(body, "text/plain", "text/html", 1)); err != nil {
				t.Fatal(err)
			}
		}

		replaced, cut := ids[:2], ids[2:]
		_, result := callSelected(t, session, map[string]any{"includeLinks": true}, replaced...)
		if rowStatuses(result) != "error:bounds_exceeded ok" || result.Results[1].Message.LinkStatus != "partial" || result.Results[1].Message.Links != nil {
			t.Fatalf("replacing shrink = %s", rowStatuses(result))
		}
		requireLinkHosts(t, session, replaced, true,
			`{"id":"`+replaced[0]+`","status":"error","code":"bounds_exceeded"}`,
			hostsRow(replaced[1], "partial"))

		_, result = callSelected(t, session, map[string]any{"includeLinks": true}, cut...)
		links := []bridge.LinkHost{{Host: "other.test"}}
		if rowStatuses(result) != "ok ok" || result.Results[0].Message.LinkStatus != "partial" || result.Results[1].Message.LinkStatus != "complete" ||
			!slices.Equal(result.Results[0].Message.Links, links) || !slices.Equal(result.Results[1].Message.Links, links) {
			t.Fatalf("text shrink = %s", rowStatuses(result))
		}
		requireLinkHosts(t, session, cut, true, hostsRow(cut[0], "partial", "other.test"), hostsRow(cut[1], "complete", "other.test"))
	})

	// More than ten links, or a skipped ambiguous destination, is partial
	// without any output shrinking, even where it leaves no host to list.
	t.Run("HostsPartial", func(t *testing.T) {
		t.Parallel()

		_, session, ids := findFixture(t, bridge.BoundsPatch{},
			linkedBody(strings.Repeat(`<a href="https://other.test/"></a><a href="https://bank.test/"></a>`, 5)+`<a href="https://eleventh.test/"></a>`),
			linkedBody(`<a href="https://user@skipped.test/"></a><a href="https://other.test/"></a>`),
			linkedBody(`<a href="https://user@skipped.test/"></a>`))
		requireLinkHosts(t, session, ids, false,
			hostsRow(ids[0], "partial", "other.test", "bank.test"),
			hostsRow(ids[1], "partial", "other.test"),
			hostsRow(ids[2], "partial"))
	})

	// Another Bridge connection that logs in as another login during the last
	// linked message's read fails a linkHostsOnly call without its rows.
	// Grants covers a grant revoked then.
	t.Run("HostsRecheck", func(t *testing.T) {
		t.Parallel()

		var texts atomic.Int32
		var f *threadSentFixture
		body := linkedBody(`<a href="https://other.test/"></a>`)
		options := &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8302, Messages: []testkit.MessageSeed{{UID: 1, Body: body}, {UID: 2, Body: body}}}}}
		options.BeforeUIDFetch = func() {
			if fetchedText(f.server) && texts.Add(-1) == 0 {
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
		byUID := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX")["INBOX"]
		ids := []string{byUID[1], byUID[2]}
		requireLinkHosts(t, session, ids, false, hostsRow(ids[0], "complete", "other.test"), hostsRow(ids[1], "complete", "other.test"))

		texts.Store(2)
		requireToolError(t, callTool(t, session, getMessagesTool, map[string]any{"messageIds": ids, "linkHostsOnly": true}), errStaleID)
		if left := texts.Load(); left != 0 {
			t.Fatalf("%d text reads left, want the login switched during the last", left)
		}
	})

	// A stale, a missing, an oversized and a held message each fail their
	// own row, and their neighbours are still read.
	t.Run("Isolation", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		// As Bridge does, the fixture refuses a UID SEARCH in an empty
		// mailbox.
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes(), RefuseEmptyUIDSearch: true}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter, messageReadTimeout: 300 * time.Millisecond})
		ids := selectedIDs(t, session)

		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMailbox("Folders/Gone"); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMessage("Folders/Emptied", 1); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMessage("INBOX", 2); err != nil {
			t.Fatal(err)
		}
		// A header beyond the 16 KiB header bound.
		if err := f.server.SetMessageBody("INBOX", 3, "X-Synthetic-Pad: "+strings.Repeat("p", 20<<10)+"\r\n"+selectedBody("Inbox three", "Synthetic")); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)

		before := len(f.server.Commands())
		started := time.Now()
		result := getSelected(t, session, ids["INBOX/1"], ids["Folders/Old/1"], ids["Folders/Gone/1"], ids["Folders/Emptied/1"], ids["INBOX/2"], ids["INBOX/3"], ids["Folders/Slow/1"], ids["INBOX/4"])
		if elapsed := time.Since(started); elapsed > 4*time.Second {
			t.Fatalf("get_messages took %v; the item cap did not end the held read", elapsed)
		}
		requireWire(t, f.server, before, true)
		if got := rowStatuses(result); got != "ok error:stale_id error:not_found error:not_found error:not_found error:bounds_exceeded error:timed_out ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if result.Results[0].Message.Headers.Subject != "Inbox one" || result.Results[7].Message.Headers.Subject != "Inbox four" {
			t.Fatalf("neighbours = %+v and %+v", result.Results[0].Message, result.Results[7].Message)
		}
		// get_message still searches the emptied mailbox, and Bridge's
		// refusal leaves it unavailable.
		before = len(f.server.Commands())
		requireToolError(t, callTool(t, session, "get_message", map[string]any{"messageId": ids["Folders/Emptied/1"]}), errUnavailable)
		if !slices.ContainsFunc(f.server.Commands()[before:], func(command testkit.Command) bool {
			return strings.HasPrefix(strings.ToUpper(testkit.ParseTranscriptCommand(command).Verb), "UID SEARCH")
		}) {
			t.Fatal("get_message did not search the emptied mailbox")
		}
		// get_message still reports a removed mailbox as unavailable.
		requireToolError(t, callTool(t, session, "get_message", map[string]any{"messageId": ids["Folders/Gone/1"]}), errUnavailable)
	})

	// A LIST that checks a refused mailbox and is held past the message's
	// cap times that message out alone.
	t.Run("Listing", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		gate := make(chan struct{})
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeList = func() {
			if armed.Load() {
				<-gate
			}
		}
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		t.Cleanup(func() { close(gate) })
		session := connectTestClient(t, Options{Mail: f.adapter, messageReadTimeout: 300 * time.Millisecond})
		ids := selectedIDs(t, session)
		if err := f.server.RemoveMailbox("Folders/Gone"); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)

		result := getSelected(t, session, ids["INBOX/1"], ids["Folders/Gone/1"], ids["INBOX/4"])
		if got := rowStatuses(result); got != "ok error:timed_out ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}

		// get_message sends no LIST, so the held one cannot change its
		// unavailable.
		before := len(f.server.Commands())
		requireToolError(t, callTool(t, session, "get_message", map[string]any{"messageId": ids["Folders/Gone/1"]}), errUnavailable)
		if listed(f.server, before) {
			t.Fatal("get_message listed mailboxes")
		}
	})

	// Over a public listener, the call's read budget running out while a
	// message is held times that message out and skips every later one,
	// unread.
	t.Run("Budget", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		t.Cleanup(release)
		// Under the 4s item cap, so only the budget ends the held read.
		budget := 2500
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{ReadTimeoutMs: &budget}, nil, 0, threadReadAccess)
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")
		ids := selectedIDs(t, session)
		armed.Store(true)

		before := len(server.Commands())
		result := getSelected(t, session, ids["INBOX/1"], ids["Folders/Slow/1"], ids["INBOX/4"], ids["Folders/Old/1"])
		if got := rowStatuses(result); got != "ok error:timed_out skipped skipped" || !result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if got := fmt.Sprint(examined(server, before)); got != "[INBOX INBOX Folders/Slow]" {
			t.Fatalf("examined %s; a skipped message was read", got)
		}
	})

	// Over stdio, which sets no deadline, the call's own read deadline ends
	// a run of held messages: later messages are skipped, not each given a
	// fresh cap.
	t.Run("Deadline", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter, messageReadTimeout: 300 * time.Millisecond, messagesDeadline: 800 * time.Millisecond})
		ids := selectedIDs(t, session)
		armed.Store(true)

		before := len(f.server.Commands())
		started := time.Now()
		result := getSelected(t, session, ids["Folders/Slow/1"], ids["Folders/Slow/2"], ids["Folders/Slow/3"], ids["INBOX/1"], ids["INBOX/4"])
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("get_messages took %v past its 800ms deadline", elapsed)
		}
		statuses := strings.Fields(rowStatuses(result))
		if statuses[0] != "error:timed_out" || statuses[3] != "skipped" || statuses[4] != "skipped" || !result.Truncated {
			t.Fatalf("rows = %v, truncated %v", statuses, result.Truncated)
		}
		for _, status := range statuses[1:3] {
			if status != "error:timed_out" && status != "skipped" {
				t.Fatalf("rows = %v", statuses)
			}
		}
		if slices.Contains(examined(f.server, before), "INBOX") {
			t.Fatal("a message after the deadline was read")
		}
	})

	// The wait for a session is not charged to a message's cap: a read
	// queued behind another for longer than the cap is still read.
	t.Run("Admission", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, held := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter, messageReadTimeout: 300 * time.Millisecond})
		ids := selectedIDs(t, session)
		armed.Store(true)

		// The one read session is held by another call for 600ms.
		occupant := connectTestClient(t, Options{Mail: f.adapter})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = occupant.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_message", Arguments: map[string]any{"messageId": ids["Folders/Slow/1"]}})
		}()
		<-held
		time.AfterFunc(600*time.Millisecond, release)
		result := getSelected(t, session, ids["INBOX/1"])
		<-done
		if rowStatuses(result) != "ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", rowStatuses(result), result.Truncated)
		}
	})

	// Over a public listener, a queue that never admits the first message
	// times it out and skips the rest, unread.
	t.Run("Queue", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, held := holdSlow(options, &server, &armed)
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		t.Cleanup(release)
		queue := 800
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{QueueTimeoutMs: &queue}, nil, 0, threadReadAccess)
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")
		ids := selectedIDs(t, session)
		armed.Store(true)

		occupant := seenClient(t, endpoint, "reader.test", "2026-07-28")
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = occupant.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_message", Arguments: map[string]any{"messageId": ids["Folders/Slow/1"]}})
		}()
		<-held
		before := len(server.Commands())
		result := getSelected(t, session, ids["INBOX/1"], ids["INBOX/4"])
		read := examined(server, before)
		release()
		<-done
		if got := rowStatuses(result); got != "error:timed_out skipped" || !result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if len(read) != 0 {
			t.Fatalf("examined %v while the queue was full", read)
		}
	})

	// Shrinking halves the longest text first, then attachment lists, then
	// link lists, and finally replaces the largest message, keeping every row
	// in order.
	t.Run("Shrink", func(t *testing.T) {
		t.Parallel()

		messages := make([]testkit.MessageSeed, 9)
		for index := range messages {
			messages[index] = testkit.MessageSeed{UID: uint32(index + 1), Body: selectedBody(fmt.Sprintf("Shrink %d", index+1), "Synthetic")}
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8201, Messages: messages}}},
			bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(100)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX")["INBOX"]

		// Texts of 70,000 and 40,000 bytes: halving the longer one fits.
		long, short := strings.Repeat("l", 70000), strings.Repeat("s", 40000)
		for uid, text := range map[uint32]string{1: long, 2: short} {
			if err := f.server.SetMessageBody("INBOX", uid, selectedBody(fmt.Sprintf("Shrink %d", uid), text)); err != nil {
				t.Fatal(err)
			}
		}
		var shorter getMessageResult
		callJSON(t, session, "get_message", map[string]any{"messageId": ids[2]}, &shorter)
		result := getSelected(t, session, ids[1], ids[2])
		halved, kept := result.Results[0].Message, result.Results[1].Message
		if rowStatuses(result) != "ok ok" || !result.Truncated || halved.Truncation != (messageTruncation{Output: true}) || !halved.Truncated ||
			len(halved.Text) > len(long)/2 || len(halved.Text) < len(long)/4 || !strings.HasPrefix(long, halved.Text) || !reflect.DeepEqual(kept, &shorter) {
			t.Fatalf("text shrink = %s, truncated %v: first %d bytes %+v, second %d bytes %+v", rowStatuses(result), result.Truncated, len(halved.Text), halved.Truncation, len(kept.Text), kept.Truncation)
		}

		// Four lists of 100 long file names, beside one short text: the text
		// goes first, then the longest lists are halved, one at a time.
		files := make([]string, 100)
		for index := range files {
			files[index] = fmt.Sprintf("%03d-%s.bin", index, strings.Repeat("f", 200))
		}
		for uid := uint32(3); uid <= 6; uid++ {
			text := ""
			if uid == 3 {
				text = strings.Repeat("t", 2000)
			}
			if err := f.server.SetMessageBody("INBOX", uid, selectedBody(fmt.Sprintf("Shrink %d", uid), text, files...)); err != nil {
				t.Fatal(err)
			}
		}
		result = getSelected(t, session, ids[3], ids[4], ids[5], ids[6])
		if rowStatuses(result) != "ok ok ok ok" || !result.Truncated {
			t.Fatalf("attachment shrink = %s, truncated %v", rowStatuses(result), result.Truncated)
		}
		lists := []int{}
		for index, row := range result.Results {
			message := row.Message
			cut := len(message.Attachments) < len(files)
			if message.Text != "" || len(message.Attachments) != len(files) && len(message.Attachments) != len(files)/2 || message.Truncation.Output != (cut || index == 0) || message.Truncated != message.Truncation.Output {
				t.Fatalf("row %d: text %d bytes, %d attachments, truncation %+v", index, len(message.Text), len(message.Attachments), message.Truncation)
			}
			lists = append(lists, len(message.Attachments))
		}
		// Equal lists are halved in row order, so the halved ones lead.
		if !slices.Contains(lists, len(files)/2) || !slices.IsSorted(lists) {
			t.Fatalf("attachment lists = %v, want the first ones halved", lists)
		}

		// Subjects of 12,000 and 10,000 '<', six JSON bytes each, cannot
		// shrink: the larger message becomes a bounds_exceeded row.
		for uid, subject := range map[uint32]string{7: strings.Repeat("<", 12000), 8: strings.Repeat("<", 10000)} {
			if err := f.server.SetMessageBody("INBOX", uid, selectedBody(subject, "Synthetic")); err != nil {
				t.Fatal(err)
			}
		}
		result = getSelected(t, session, ids[7], ids[8], ids[9])
		if got := rowStatuses(result); got != "error:bounds_exceeded ok ok" || !result.Truncated || len(result.Results[1].Message.Headers.Subject) != 10000 || result.Results[2].Message.Headers.Subject != "Shrink 9" {
			t.Fatalf("replacing shrink = %s, truncated %v", got, result.Truncated)
		}

		// Two such subjects beside ten long hosts each, with no text to cut
		// first, fit once both link lists are halved: every row stays, each
		// kept link is the one get_message lists there, and only a shortened
		// list is partial. linkHostsOnly lists the kept hosts alone, though all
		// of them would fit.
		anchors := ""
		for index := range 10 {
			anchors += fmt.Sprintf(`<a href="https://%d%s.%s.%s.test/"></a>`, index, strings.Repeat("a", 60), strings.Repeat("b", 60), strings.Repeat("c", 60))
		}
		for uid, body := range map[uint32]string{
			7: selectedBody(strings.Repeat("<", 8000), anchors),
			8: selectedBody(strings.Repeat("<", 8000), anchors),
			9: selectedBody("Shrink 9", `<a href="https://kept.test/"></a>`),
		} {
			if err := f.server.SetMessageBody("INBOX", uid, strings.Replace(body, "text/plain", "text/html", 1)); err != nil {
				t.Fatal(err)
			}
		}
		_, result = callSelected(t, session, map[string]any{"includeLinks": true}, ids[8], ids[9], ids[7])
		if rowStatuses(result) != "ok ok ok" || !result.Truncated {
			t.Fatalf("link shrink = %s, truncated %v", rowStatuses(result), result.Truncated)
		}
		var hostRows []string
		for index, want := range []struct {
			links  int
			status string
		}{{5, "partial"}, {1, "complete"}, {5, "partial"}} {
			message := result.Results[index].Message
			var single getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": message.ID, "includeLinks": true}, &single)
			if single.LinkStatus != "complete" || len(message.Links) != want.links || !slices.Equal(message.Links, single.Links[:want.links]) || message.LinkStatus != want.status ||
				message.Headers.Subject != single.Headers.Subject || message.Truncated != (want.status == "partial") || message.Truncation != (messageTruncation{Output: message.Truncated}) {
				t.Fatalf("row %d kept %d links, %s, truncation %+v; get_message has %d, %s", index, len(message.Links), message.LinkStatus, message.Truncation, len(single.Links), single.LinkStatus)
			}
			var hosts []string
			for _, link := range message.Links {
				hosts = append(hosts, link.Host)
			}
			hostRows = append(hostRows, hostsRow(message.ID, message.LinkStatus, hosts...))
		}
		requireLinkHosts(t, session, []string{ids[8], ids[9], ids[7]}, true, hostRows...)
	})

	// Every malformed selection is refused before any Bridge command.
	t.Run("Arguments", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		eleven := make([]string, maxSelectedMessages+1)
		for index := range eleven {
			eleven[index] = fmt.Sprintf("opaque-%d", index)
		}
		elevenJSON, err := json.Marshal(map[string]any{"messageIds": eleven})
		if err != nil {
			t.Fatal(err)
		}
		for _, arguments := range []string{
			``, `{}`, `{"messageIds":null}`, `{"messageIds":[]}`, `{"messageIds":"opaque-a"}`,
			`{"messageIds":["opaque-a","opaque-a"]}`, string(elevenJSON), `{"messageIds":[""]}`, `{"messageIds":[" \t"]}`,
			`{"messageIds":["opaque-a",null]}`, `{"messageIds":[1]}`, `{"messageIds":["` + strings.Repeat("a", maxMessageIDArgumentBytes+1) + `"]}`,
			`{"messageIds":["opaque-a"],"limit":1}`, `{"MessageIds":["opaque-a"]}`, `{"messageIds":["opaque-a"],"messageIds":["opaque-b"]}`,
		} {
			if _, code := runGetMessages(t.Context(), Options{Mail: f.adapter}, json.RawMessage(arguments)); code != errInvalidArgument {
				t.Fatalf("%.80s returned %q, want %q", arguments, code, errInvalidArgument)
			}
		}
		if commands := f.server.Commands(); len(commands) != 0 {
			t.Fatalf("a refused selection reached Bridge: %d commands", len(commands))
		}
	})

	// Over HTTP, a bearer without mail.read cannot call it, a grant revoked
	// between two messages fails the call before the second is examined, and
	// one revoked during the last read, with no later lease to recheck it,
	// fails the call in every mode without its rows.
	t.Run("Grants", func(t *testing.T) {
		t.Parallel()

		var revoked, armed, headersOnly atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() {
			if armed.Load() && (headersOnly.Load() || fetchedText(server)) {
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
		ids := selectedIDs(t, reader)

		organizer := seenClient(t, endpoint, "organize.test", "2026-07-28")
		before := len(server.Commands())
		requireToolError(t, callTool(t, organizer, getMessagesTool, map[string]any{"messageIds": []string{ids["INBOX/1"]}}), errAccessDenied)
		if len(server.Commands()) != before {
			t.Fatal("an ungranted call reached Bridge")
		}

		armed.Store(true)
		requireToolError(t, callTool(t, reader, getMessagesTool, map[string]any{"messageIds": []string{ids["INBOX/1"], ids["INBOX/4"]}}), errAccessDenied)
		if got := fmt.Sprint(examined(server, before)); got != "[INBOX INBOX]" {
			t.Fatalf("examined %s after the grant was revoked", got)
		}

		for _, arguments := range []map[string]any{{}, {"findText": "synthetic"}, {"findTexts": []string{"synthetic", "absent"}}, {"includeLinks": true}, {"linkHostsOnly": true}, {"headersOnly": true}} {
			revoked.Store(false)
			headersOnly.Store(arguments["headersOnly"] == true)
			arguments["messageIds"] = []string{ids["INBOX/1"]}
			requireToolError(t, callTool(t, reader, getMessagesTool, arguments), errAccessDenied)
		}
	})

	// A session that reopens as another login between two messages fails
	// the call before any command runs under that login, so no result
	// combines two accounts.
	t.Run("Login", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() {
			if fetchedText(f.server) && armed.CompareAndSwap(true, false) {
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
		ids := selectedIDs(t, session)

		before := len(f.server.Commands())
		armed.Store(true)
		requireToolError(t, callTool(t, session, getMessagesTool, map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Work/1"], ids["INBOX/4"]}}), errStaleID)
		commands := f.server.Commands()[before:]
		last := slices.IndexFunc(commands, func(command testkit.Command) bool { return command.Name == "LOGIN" })
		if last < 0 || slices.ContainsFunc(commands[last:], func(command testkit.Command) bool { return command.Name == "EXAMINE" || command.Name == "UID" }) {
			t.Fatalf("a command ran under the other login: %v", examined(f.server, before))
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX INBOX Folders/Work]" {
			t.Fatalf("examined %s, want the first message, then the dropped EXAMINE", got)
		}
	})

	// Another Bridge connection that logs in as another login during the last
	// message's read, with no later session to refuse, fails the call without
	// its rows.
	t.Run("OtherLogin", func(t *testing.T) {
		t.Parallel()

		var texts atomic.Int32
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() {
			if fetchedText(f.server) && texts.Add(-1) == 0 {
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
		ids := selectedIDs(t, session)

		before := len(f.server.Commands())
		texts.Store(2)
		requireToolError(t, callTool(t, session, getMessagesTool, map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Work/1"]}}), errStaleID)
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX INBOX Folders/Work Folders/Work]" {
			t.Fatalf("examined %s, want both messages", got)
		}
	})

	// The caller's cancellation, during a read or the last grant check, and a
	// Bridge failure that a replay does not cure each fail the whole call,
	// keeping no message read before it.
	t.Run("Failure", func(t *testing.T) {
		t.Parallel()

		var armed, drop atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		// Once the first message's text is read, the next EXAMINE and its
		// replay drop.
		slow := options.BeforeUIDFetch
		options.BeforeUIDFetch = func() {
			if fetchedText(server) && drop.CompareAndSwap(true, false) {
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
		ids := selectedIDs(t, session)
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
		arguments, err := json.Marshal(map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Slow/1"], ids["INBOX/4"]}})
		if err != nil {
			t.Fatal(err)
		}
		if result, code := runGetMessages(ctx, Options{Mail: f.adapter}, arguments); code != errCanceled || result != nil {
			t.Fatalf("a canceled call returned %v, %q", result, code)
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX INBOX Folders/Slow]" {
			t.Fatalf("examined %s after cancellation", got)
		}

		// Each of the message's two leases checks the grant, then the call
		// checks it once more.
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		checks := 0
		ctx = bridge.WithReadAdmission(ctx, func() bool {
			if checks++; checks == 3 {
				cancel()
			}
			return true
		})
		if result, code := runGetMessages(ctx, Options{Mail: f.adapter}, json.RawMessage(fmt.Sprintf(`{"messageIds":[%q]}`, ids["INBOX/1"]))); code != errCanceled || result != nil || checks != 3 {
			t.Fatalf("a call canceled in its last grant check returned %v, %q after %d checks", result, code, checks)
		}

		before = len(f.server.Commands())
		drop.Store(true)
		requireToolError(t, callTool(t, session, getMessagesTool, map[string]any{"messageIds": []string{ids["INBOX/1"], ids["INBOX/4"]}}), errUnavailable)
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX INBOX INBOX INBOX]" {
			t.Fatalf("examined %s, want the first message, then the second's dropped EXAMINE and replay", got)
		}
	})

	// Words a raw BODY comparison misses, split by a quoted-printable soft
	// break or hidden by base64, are found in the decoded text, and a phrase
	// matches across any run of whitespace, in exactly the reads a call
	// without either option makes: no whole message and no attachment.
	// Several terms are answered in term order, each as it is alone.
	t.Run("FindText", func(t *testing.T) {
		t.Parallel()

		encoded := func(encoding, text string) string {
			return strings.Replace(selectedBody("Decoded", text), "charset=utf-8\r\n", "charset=utf-8\r\nContent-Transfer-Encoding: "+encoding+"\r\n", 1)
		}
		f, session, ids := findFixture(t, bridge.BoundsPatch{},
			encoded("quoted-printable", "Synthetic scout=\r\nmarker body"),
			encoded("base64", base64.StdEncoding.EncodeToString([]byte("Synthetic SCOUTmarker body"))),
			selectedBody("Wrapped", "Synthetic budget\r\nreview body"),
			selectedBody("Indented", "Synthetic budget \r\n\r\n\t\u00a0review body"),
			selectedBody("Joined", "Synthetic budgetreview body", "joined.bin"))
		sent := func(before int) (commands []string) {
			for _, command := range requireWire(t, f.server, before, true) {
				_, raw, _ := strings.Cut(command.Raw, " ")
				// The client orders these two FETCH items at random.
				commands = append(commands, strings.Replace(raw, "RFC822.SIZE FLAGS", "FLAGS RFC822.SIZE", 1))
			}
			return commands
		}
		before := len(f.server.Commands())
		getSelected(t, session, ids...)
		plain := sent(before)
		for _, tc := range []struct {
			find any
			want string
		}{
			{"ScoutMarker", "ok:found ok:found ok:not_found ok:not_found ok:not_found"},
			{"Budget review", "ok:not_found ok:not_found ok:found ok:found ok:not_found"},
			{"budget \t\n REVIEW", "ok:not_found ok:not_found ok:found ok:found ok:not_found"},
			{"absent", "ok:not_found ok:not_found ok:not_found ok:not_found ok:not_found"},
			{[]string{"ScoutMarker", "Budget review", "absent"}, "ok:found,not_found,not_found ok:found,not_found,not_found ok:not_found,found,not_found ok:not_found,found,not_found ok:not_found,not_found,not_found"},
		} {
			before := len(f.server.Commands())
			if rows, truncated := findSelected(t, session, tc.find, ids...); rows != tc.want || truncated {
				t.Fatalf("%q: rows = %s, truncated %v, want %s", tc.find, rows, truncated, tc.want)
			}
			if got := sent(before); !slices.Equal(got, plain) {
				t.Fatalf("%q: sent %q, want %q", tc.find, got, plain)
			}
		}
	})

	// A miss is unknown when there was no text or the text, part or depth
	// limit cut the message, but not when only its References or attachment
	// list was cut. A hit wins over a cut.
	t.Run("FindCoverage", func(t *testing.T) {
		t.Parallel()

		padding := strings.Repeat("p", 4096)
		nested := "Content-Type: text/plain\r\n\r\nSynthetic deepest\r\n"
		for level := range 12 {
			boundary := fmt.Sprintf("level-%d-end", level)
			nested = "Content-Type: multipart/mixed; boundary=" + boundary + "\r\n\r\n--" + boundary + "\r\nContent-Type: text/plain\r\n\r\nSynthetic\r\n--" + boundary + "\r\n" + nested + "--" + boundary + "--\r\n"
		}
		references := "References:"
		for index := range 60 {
			references += fmt.Sprintf(" <reference-%d@example.test>\r\n", index)
		}
		cases := []struct {
			body, row string
			cut       messageTruncation
		}{
			{selectedBody("Cut miss", padding+selectedSentinel), "ok:unknown", messageTruncation{Text: true}},
			{selectedBody("Cut hit", selectedSentinel+padding), "ok:found", messageTruncation{Text: true}},
			{selectedBody("No text", "", selectedSentinel+".bin"), "ok:unknown", messageTruncation{}},
			{references + selectedBody("References", "Synthetic unrelated body"), "ok:not_found", messageTruncation{References: true}},
			{selectedBody("Attachments", "Synthetic unrelated body", selectedSentinel+".bin", "b.bin", "c.bin"), "ok:not_found", messageTruncation{Attachments: true}},
			{selectedBody("Parts", "Synthetic unrelated body", slices.Repeat([]string{"a.bin"}, 40)...), "ok:unknown", messageTruncation{Attachments: true, MIMEParts: true}},
			{"Subject: Depth\r\nMIME-Version: 1.0\r\n" + nested, "ok:unknown", messageTruncation{MIMEDepth: true}},
		}
		bodies := make([]string, len(cases))
		for index, tc := range cases {
			bodies[index] = tc.body
		}
		_, session, ids := findFixture(t, bridge.BoundsPatch{MaxBodyBytes: bridge.Int(2048), MaxAttachmentCount: bridge.Int(2), MaxMimeParts: bridge.Int(30)}, bodies...)
		for index, tc := range cases {
			var message getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": ids[index]}, &message)
			if message.Truncation != tc.cut {
				t.Fatalf("%s: truncation = %+v, want %+v", message.Headers.Subject, message.Truncation, tc.cut)
			}
			if row, truncated := findSelected(t, session, selectedSentinel, ids[index]); row != tc.row || truncated != message.Truncated {
				t.Fatalf("%s: row = %s, truncated %v, want %s, %v", message.Headers.Subject, row, truncated, tc.row, message.Truncated)
			}
		}

		// Text that output shrinking would halve is compared whole.
		_, session, ids = findFixture(t, bridge.BoundsPatch{}, selectedBody("Long", strings.Repeat("p", maxToolResultBytes)+selectedSentinel))
		if row, truncated := findSelected(t, session, selectedSentinel, ids...); row != "ok:found" || truncated {
			t.Fatalf("long text: row = %s, truncated %v", row, truncated)
		}
	})

	// With findText or findTexts, a stale ID's row after a cut message keeps
	// its code and a deadline-skipped row its status, neither with an answer.
	// Each term of the cut text is answered on its own, a repeat included.
	t.Run("FindPartial", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{MaxBodyBytes: bridge.Int(2048)}, 0)
		server = f.server
		t.Cleanup(release)
		// Under the 4s item cap, so only the deadline ends the held read.
		session := connectTestClient(t, Options{Mail: f.adapter, messagesDeadline: 2 * time.Second})
		ids := selectedIDs(t, session)
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}
		if err := f.server.SetMessageBody("INBOX", 1, selectedBody("Inbox one", "Synthetic visible "+strings.Repeat("p", 4096)+" hidden")); err != nil {
			t.Fatal(err)
		}
		terms := []string{"visible", "hidden", "visible"}
		// With no row skipped, the cut alone sets truncated.
		if rows, truncated := findSelected(t, session, terms, ids["INBOX/1"], ids["Folders/Old/1"]); rows != "ok:found,unknown,found error:stale_id" || !truncated {
			t.Fatalf("cut alone: rows = %s, truncated %v", rows, truncated)
		}
		armed.Store(true)

		for _, tc := range []struct {
			find   any
			answer string
		}{{"visible", "found"}, {terms, "found,unknown,found"}} {
			rows, truncated := findSelected(t, session, tc.find, ids["INBOX/1"], ids["Folders/Old/1"], ids["Folders/Slow/1"], ids["INBOX/4"])
			if rows != "ok:"+tc.answer+" error:stale_id error:timed_out skipped" || !truncated {
				t.Fatalf("%q: rows = %s, truncated %v", tc.find, rows, truncated)
			}
		}
	})

	// Every malformed term is refused before any Bridge command, and one of
	// exactly 1024 UTF-8 bytes is compared.
	t.Run("FindBounds", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("\u00e9", maxSearchTermBytes/2)
		f, session, ids := findFixture(t, bridge.BoundsPatch{}, selectedBody("Longest", longest))
		before := len(f.server.Commands())
		for _, field := range []string{
			`"findText":null`, `"findText":""`, `"findText":" \t\r\n\u00a0"`, `"findText":1`, `"findText":"` + longest + `a"`,
		} {
			arguments := `{"messageIds":["` + ids[0] + `"],` + field + `}`
			if _, code := runGetMessages(t.Context(), Options{Mail: f.adapter}, json.RawMessage(arguments)); code != errInvalidArgument {
				t.Fatalf("%.40s returned %q, want %q", field, code, errInvalidArgument)
			}
		}
		if len(f.server.Commands()) != before {
			t.Fatal("a refused term reached Bridge")
		}
		if rows, truncated := findSelected(t, session, longest, ids...); rows != "ok:found" || truncated {
			t.Fatalf("rows = %s, truncated %v", rows, truncated)
		}
	})

	// Over HTTP with mail.read alone, every malformed list is refused before
	// any Bridge command, and five terms, one of exactly 1024 UTF-8 bytes,
	// are answered.
	t.Run("ManyBounds", func(t *testing.T) {
		t.Parallel()

		longest := strings.Repeat("\u00e9", maxSearchTermBytes/2)
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8401, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Longest", longest)}}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, threadReadAccess)
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")
		id := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX")["INBOX"][1]

		before := len(server.Commands())
		for _, field := range []string{
			`"findTexts":null`, `"findTexts":[]`, `"findTexts":["a","b","c","d","e","f"]`, `"findTexts":"a"`,
			`"findTexts":["a",""]`, `"findTexts":["a"," \t\r\n\u00a0"]`, `"findTexts":["a",null]`, `"findTexts":["a",1]`, `"findTexts":["a","` + longest + `a"]`,
			`"FindTexts":["a"]`, `"findText":"a","findTexts":["a"]`, `"findText":"a","findTexts":[]`,
		} {
			called := callTool(t, session, getMessagesTool, json.RawMessage(`{"messageIds":["`+id+`"],`+field+`}`))
			if !called.IsError {
				t.Fatalf("%.40s was accepted", field)
			}
			requireToolError(t, called, errInvalidArgument)
		}
		if len(server.Commands()) != before {
			t.Fatal("a refused list reached Bridge")
		}
		if rows, truncated := findSelected(t, session, []string{longest, "a", "b", "c", longest}, id); rows != "ok:found,not_found,not_found,not_found,found" || truncated {
			t.Fatalf("rows = %s, truncated %v", rows, truncated)
		}
	})

	// With headersOnly true, two messages with the same UID in two folders,
	// each with a Bcc, a link and a file, are byte for byte what get_message
	// returns with it, in request order, from one header PEEK each.
	t.Run("Headers", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		for _, mailbox := range []string{"INBOX", "Folders/Work"} {
			body := "Cc: Copy <copy@cc.test>\r\nBcc: Hidden <hidden@bcc.test>\r\n" +
				strings.Replace(selectedBody(mailbox+" plan", `Synthetic <a href="https://other.test/">bank.test</a>`, "plan.pdf"), "text/plain", "text/html", 1)
			if err := f.server.SetMessageBody(mailbox, 1, body); err != nil {
				t.Fatal(err)
			}
		}
		snapshot := f.server.Snapshot()

		requested := []string{ids["Folders/Work/1"], ids["INBOX/1"]}
		before := len(f.server.Commands())
		text, _ := callSelected(t, session, map[string]any{"headersOnly": true}, requested...)
		var fetches []string
		for _, command := range requireWire(t, f.server, before, false) {
			if upper := strings.ToUpper(command.Raw); strings.Contains(upper, "FETCH") {
				fetches = append(fetches, upper)
			}
		}
		if len(fetches) != len(requested) || slices.ContainsFunc(fetches, func(fetch string) bool {
			return strings.Count(fetch, "BODY") != 1 || !strings.Contains(fetch, "BODY.PEEK[HEADER]")
		}) {
			t.Fatalf("get_messages sent %q, want one header PEEK each", fetches)
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[Folders/Work INBOX]" {
			t.Fatalf("examined %s", got)
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("get_messages changed mailbox state")
		}
		want := `{"results":[{"id":"` + requested[0] + `","status":"ok","message":` + singleHeaders(t, session, requested[0]) +
			`},{"id":"` + requested[1] + `","status":"ok","message":` + singleHeaders(t, session, requested[1]) + `}],"truncated":false}`
		if text != want {
			t.Fatalf("get_messages = %s, want %s", text, want)
		}
		if strings.Count(text, "copy@cc.test") != len(requested) {
			t.Fatalf("header rows lack a Cc: %s", text)
		}
		for _, absent := range []string{"Hidden", "bcc.test", `"text`, `"attachments"`, `"link`, "plan.pdf", "other.test"} {
			if strings.Contains(text, absent) {
				t.Fatalf("header rows hold %q: %s", absent, text)
			}
		}
	})

	// A repeated Cc is omitted and flagged, and a missing message and a stale
	// ID fail their own rows, beside a good row.
	t.Run("HeaderRows", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		if err := f.server.SetMessageBody("INBOX", 1, "Cc: <first@cc.test>\r\nCC: <second@cc.test>\r\n"+selectedBody("Inbox one", "Synthetic")); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMessage("INBOX", 2); err != nil {
			t.Fatal(err)
		}
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}

		text, result := callSelected(t, session, map[string]any{"headersOnly": true}, ids["INBOX/1"], ids["INBOX/2"], ids["Folders/Old/1"], ids["INBOX/4"])
		if got := rowStatuses(result); got != "ok error:not_found error:stale_id ok" || !result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if repeated := result.Results[0].Message; strings.Contains(text, "cc.test") || strings.Contains(text, `"cc"`) || repeated.Truncation != (messageTruncation{Headers: true}) || !repeated.Truncated {
			t.Fatalf("repeated Cc = %+v", repeated)
		}
		if good := result.Results[3].Message; good.Headers.Subject != "Inbox four" || good.Truncated || good.Truncation != (messageTruncation{}) {
			t.Fatalf("good row = %+v", good)
		}
	})

	// An ID whose folder was deleted fails its own row, as in the full read.
	// get_message with headersOnly and get_thread still send one refused
	// EXAMINE and no LIST for it, and still return unavailable.
	t.Run("HeaderFolder", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		if err := f.server.RemoveMailbox("Folders/Gone"); err != nil {
			t.Fatal(err)
		}

		_, result := callSelected(t, session, map[string]any{"headersOnly": true}, ids["Folders/Gone/1"], ids["INBOX/1"])
		if got := rowStatuses(result); got != "error:not_found ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		for name, arguments := range map[string]map[string]any{"get_message": {"headersOnly": true}, "get_thread": {}} {
			arguments["messageId"] = ids["Folders/Gone/1"]
			before := len(f.server.Commands())
			requireToolError(t, callTool(t, session, name, arguments), errUnavailable)
			if commands := f.server.Commands()[before:]; len(commands) != 1 || commands[0].Name != "EXAMINE" {
				t.Fatalf("%s sent %+v, want one EXAMINE", name, commands)
			}
		}
	})

	// Header rows have nothing to halve: the largest messages are replaced,
	// one at a time, until the result fits, and the others stay whole.
	t.Run("HeaderSize", func(t *testing.T) {
		t.Parallel()

		// Each '<' is six JSON bytes, so the four hold about 190,000 bytes,
		// 115,000 without the largest and 55,000 without the two largest.
		small := selectedBody("Small", "Synthetic")
		f, session, ids := findFixture(t, bridge.BoundsPatch{}, small, small, small, small)
		for uid, length := range map[uint32]int{1: 10000, 3: 12000, 4: 9000} {
			if err := f.server.SetMessageBody("INBOX", uid, selectedBody(strings.Repeat("<", length), "Synthetic")); err != nil {
				t.Fatal(err)
			}
		}
		text, result := callSelected(t, session, map[string]any{"headersOnly": true}, ids...)
		if got := rowStatuses(result); got != "error:bounds_exceeded ok error:bounds_exceeded ok" || !result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		for _, index := range []int{1, 3} {
			if !strings.Contains(text, `{"id":"`+ids[index]+`","status":"ok","message":`+singleHeaders(t, session, ids[index])+`}`) {
				t.Fatalf("row %d is not what get_message returns", index)
			}
		}
	})

	// A malformed headersOnly or linkHostsOnly, or a true one beside another
	// mode, is refused before any Bridge command. False is the same call as
	// omission in every mode.
	t.Run("ModeInput", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{}, strings.Replace(selectedBody("Input", `Synthetic <a href="https://other.test/">bank.test</a>`), "text/plain", "text/html", 1))
		before := len(f.server.Commands())
		for _, field := range []string{
			`"headersOnly":null`, `"headersOnly":1`, `"HeadersOnly":true`, `"headersonly":false`,
			`"headersOnly":true,"includeLinks":true`, `"headersOnly":true,"findText":"synthetic"`, `"headersOnly":true,"findTexts":["synthetic"]`,
			`"linkHostsOnly":null`, `"linkHostsOnly":1`, `"LinkHostsOnly":true`, `"linkHostsOnly":true,"includeLinks":true`,
			`"linkHostsOnly":true,"headersOnly":true`, `"linkHostsOnly":true,"findText":"synthetic"`, `"linkHostsOnly":true,"findTexts":["synthetic"]`,
		} {
			requireToolError(t, callTool(t, session, getMessagesTool, json.RawMessage(`{"messageIds":["`+ids[0]+`"],`+field+`}`)), errInvalidArgument)
		}
		if len(f.server.Commands()) != before {
			t.Fatal("a refused option reached Bridge")
		}

		for _, mode := range []map[string]any{{}, {"includeLinks": true}, {"headersOnly": true}, {"linkHostsOnly": true}, {"findText": "synthetic"}, {"findTexts": []string{"synthetic", "absent"}}} {
			mode["messageIds"] = ids
			explicit := map[string]any{"headersOnly": false, "linkHostsOnly": false}
			maps.Copy(explicit, mode)
			var texts []string
			var transcripts [][]string
			for _, arguments := range []map[string]any{mode, explicit} {
				before := len(f.server.Commands())
				called := callTool(t, session, getMessagesTool, arguments)
				decodeResult(t, called, &getMessagesResult{})
				texts = append(texts, resultText(t, called))
				transcripts = append(transcripts, fetchTranscript(f.server, before))
			}
			if texts[0] != texts[1] || !slices.Equal(transcripts[0], transcripts[1]) {
				t.Fatalf("an explicit false changed %v: %s / %s", mode, texts[0], texts[1])
			}
		}
	})

	// Another Bridge connection that logs in as another login during the last
	// header read, with no later session to refuse, fails the call without its
	// rows.
	t.Run("HeaderLogin", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() {
			if armed.CompareAndSwap(true, false) {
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
		ids := selectedIDs(t, session)

		armed.Store(true)
		requireToolError(t, callTool(t, session, getMessagesTool, map[string]any{"messageIds": []string{ids["INBOX/1"]}, "headersOnly": true}), errStaleID)
	})

	// With includeMatchExcerpt true, only a message whose text holds the term
	// adds its first passage, decoded and in its own case, from the reads and
	// with the statuses and flags of the same findText call.
	t.Run("Excerpt", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{},
			strings.Replace(selectedBody("Quoted", "Invoice 12: payment d=\r\nue Fri=\r\nday. "+strings.Repeat("n", 100)+" Another bill is DUE FRIDAY too."), "charset=utf-8\r\n", "charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n", 1),
			selectedBody("Wrapped", "Reminder: it was Due\r\n\tFRIday.", "reminder.pdf"),
			selectedBody("Due Friday", "Synthetic unrelated body"))
		snapshot := f.server.Snapshot()

		before := len(f.server.Commands())
		rows, truncated := findSelected(t, session, "due friday", ids...)
		plain := fetchTranscript(f.server, before)
		if rows != "ok:found ok:found ok:not_found" || truncated {
			t.Fatalf("findText rows = %s, truncated %v", rows, truncated)
		}

		before = len(f.server.Commands())
		requireExcerpts(t, session, "due friday", ids, false,
			excerptRow(ids[0], "Invoice 12: payment due Friday. "+strings.Repeat("n", 100), true),
			excerptRow(ids[1], "Reminder: it was Due FRIday.", false),
			matchRow(ids[2], "not_found"))
		requireWire(t, f.server, before, true)
		if got := fetchTranscript(f.server, before); len(got) == 0 || !slices.Equal(got, plain) {
			t.Fatalf("includeMatchExcerpt sent %q, want %q", got, plain)
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("get_messages changed mailbox state")
		}
	})

	// The window is 48 code points before the match and 112 from its start,
	// counted in the text as shown. The Kelvin sign is three bytes that
	// lowercase to one and U+023A two that lowercase to three, so an offset in
	// folded bytes would be off either way.
	t.Run("ExcerptBounds", func(t *testing.T) {
		t.Parallel()

		cases := []struct{ text, term, excerpt string }{
			{"\u212Aelvin \t\u00a0 Scale\r\n\r\n" + strings.Repeat("z", 200), "kelvin scale", "\u212Aelvin Scale " + strings.Repeat("z", 99)},
			{strings.Repeat("\u212A", 60) + " \r\n\t\u00a0DUE\u2003\u2003Friday\u2003" + strings.Repeat("\u023A", 200), "due \u00a0 friday", strings.Repeat("\u212A", 47) + " DUE Friday " + strings.Repeat("\u023A", 101)},
			{strings.Repeat("\u023A", 100) + "\r\n\r\nKelvin", "\u212AELVIN", strings.Repeat("\u023A", 47) + " Kelvin"},
			{strings.Repeat("p", 100) + "  " + strings.Repeat("\u00c9", maxSearchTermBytes/2), strings.Repeat("\u00e9", maxSearchTermBytes/2), strings.Repeat("p", 47) + " " + strings.Repeat("\u00c9", 112)},
		}
		bodies := make([]string, len(cases))
		for index, tc := range cases {
			bodies[index] = selectedBody("Bounds", tc.text)
		}
		_, session, ids := findFixture(t, bridge.BoundsPatch{}, bodies...)
		for index, tc := range cases {
			if length := utf8.RuneCountInString(tc.excerpt); length > 160 {
				t.Fatalf("case %d wants %d code points", index, length)
			}
			requireExcerpts(t, session, tc.term, ids[index:index+1], false, excerptRow(ids[index], tc.excerpt, true))
		}
	})

	// A hit in a cut text keeps its passage, which goes on past the cut. A
	// miss there, a stale ID, a timed-out row and a skipped one have none, and
	// the cut alone still sets truncated.
	t.Run("ExcerptPartial", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{MaxBodyBytes: bridge.Int(2048)}, 0)
		server = f.server
		t.Cleanup(release)
		// Under the 4s item cap, so only the deadline ends the held read.
		session := connectTestClient(t, Options{Mail: f.adapter, messagesDeadline: 2 * time.Second})
		ids := selectedIDs(t, session)
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}
		// The read part of the first text is one short passage.
		for uid, text := range map[uint32]string{1: "Synthetic Visible" + strings.Repeat(" ", 4096) + "hidden", 2: strings.Repeat("p", 4096) + " visible"} {
			if err := f.server.SetMessageBody("INBOX", uid, selectedBody("Cut", text)); err != nil {
				t.Fatal(err)
			}
		}
		requested := []string{ids["INBOX/1"], ids["INBOX/2"], ids["Folders/Old/1"], ids["Folders/Slow/1"], ids["INBOX/4"]}
		rows := []string{
			excerptRow(requested[0], "Synthetic Visible ", true),
			matchRow(requested[1], "unknown"),
			`{"id":"` + requested[2] + `","status":"error","code":"stale_id"}`,
			`{"id":"` + requested[3] + `","status":"error","code":"timed_out"}`,
			`{"id":"` + requested[4] + `","status":"skipped"}`,
		}
		requireExcerpts(t, session, "visible", requested[:3], true, rows[:3]...)
		armed.Store(true)
		requireExcerpts(t, session, "visible", requested, true, rows...)
	})

	// A malformed includeMatchExcerpt, or a true one without findText alone,
	// is refused before any Bridge command. False is the same call as omission
	// in every mode.
	t.Run("ExcerptInput", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{}, linkedBody(`Synthetic <a href="https://other.test/">bank.test</a>`))
		before := len(f.server.Commands())
		for _, field := range []string{
			`"includeMatchExcerpt":null,"findText":"synthetic"`, `"includeMatchExcerpt":1,"findText":"synthetic"`, `"includeMatchExcerpt":"true","findText":"synthetic"`,
			`"IncludeMatchExcerpt":true,"findText":"synthetic"`, `"includematchexcerpt":false,"findText":"synthetic"`, `"includeMatchExcerpts":true,"findText":"synthetic"`,
			`"includeMatchExcerpt":true`, `"includeMatchExcerpt":true,"findText":null`, `"includeMatchExcerpt":true,"findTexts":["synthetic"]`, `"includeMatchExcerpt":true,"findText":"synthetic","findTexts":["synthetic"]`,
			`"includeMatchExcerpt":true,"includeLinks":true`, `"includeMatchExcerpt":true,"headersOnly":true`, `"includeMatchExcerpt":true,"linkHostsOnly":true`,
			`"includeMatchExcerpt":true,"findText":"synthetic","includeLinks":true`, `"includeMatchExcerpt":true,"findText":"synthetic","headersOnly":true`, `"includeMatchExcerpt":true,"findText":"synthetic","linkHostsOnly":true`,
		} {
			called := callTool(t, session, getMessagesTool, json.RawMessage(`{"messageIds":["`+ids[0]+`"],`+field+`}`))
			if !called.IsError {
				t.Fatalf("%s was accepted", field)
			}
			requireToolError(t, called, errInvalidArgument)
		}
		if len(f.server.Commands()) != before {
			t.Fatal("a refused option reached Bridge")
		}

		for _, mode := range []map[string]any{{}, {"includeLinks": true}, {"headersOnly": true}, {"linkHostsOnly": true}, {"findText": "synthetic"}, {"findTexts": []string{"synthetic", "absent"}}} {
			mode["messageIds"] = ids
			explicit := maps.Clone(mode)
			explicit["includeMatchExcerpt"] = false
			var texts []string
			var transcripts [][]string
			for _, arguments := range []map[string]any{mode, explicit} {
				before := len(f.server.Commands())
				called := callTool(t, session, getMessagesTool, arguments)
				decodeResult(t, called, &getMessagesResult{})
				texts = append(texts, resultText(t, called))
				transcripts = append(transcripts, fetchTranscript(f.server, before))
			}
			if texts[0] != texts[1] || !slices.Equal(transcripts[0], transcripts[1]) || strings.Contains(strings.ToLower(texts[0]), "excerpt") {
				t.Fatalf("an explicit false changed %v: %s / %s", mode, texts[0], texts[1])
			}
		}
	})

	// An HTML-only message's passage comes from its converted text. A term
	// only in the subject, a file name or the text section not selected gives
	// none.
	t.Run("ExcerptSource", func(t *testing.T) {
		t.Parallel()

		_, session, ids := findFixture(t, bridge.BoundsPatch{},
			linkedBody(`<p>Synthetic&nbsp;<b>Payment</b></p><p>Due &amp;  Payable</p>`),
			selectedBody("Payment due & payable", "Synthetic subject body"),
			selectedBody("File", "Synthetic file body", "payment due & payable.pdf"),
			linkSeed(1, "Content-Type: multipart/alternative; boundary=source\r\n",
				"--source\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSynthetic section body\r\n"+
					"--source\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Payment due &amp; payable</p>\r\n--source--\r\n").Body)
		requireExcerpts(t, session, "payment due & payable", ids, false,
			excerptRow(ids[0], `Synthetic Payment Due \u0026 Payable`, false),
			matchRow(ids[1], "not_found"), matchRow(ids[2], "not_found"), matchRow(ids[3], "not_found"))
	})

	// A text that exactly fills the window is whole, and one code point more
	// on either side is not.
	t.Run("ExcerptCut", func(t *testing.T) {
		t.Parallel()

		before, after := strings.Repeat("b", 47)+" ", strings.Repeat("a", 106)
		_, session, ids := findFixture(t, bridge.BoundsPatch{},
			selectedBody("Whole", before+"Friday"+after),
			selectedBody("Before", "B"+before+"Friday"+after),
			selectedBody("After", before+"Friday"+after+"a"),
			selectedBody("Both", "B"+before+"Friday"+after+"a"))
		requireExcerpts(t, session, "friday", ids, false,
			excerptRow(ids[0], before+"Friday"+after, false),
			excerptRow(ids[1], before+"Friday"+after, true),
			excerptRow(ids[2], before+"Friday"+after, true),
			excerptRow(ids[3], before+"Friday"+after, true))
	})

	// A grant revoked, or another Bridge connection logging in as another
	// login, during the last message's read fails the call without a passage.
	t.Run("ExcerptRecheck", func(t *testing.T) {
		t.Parallel()

		var texts atomic.Int32
		var revoked atomic.Bool
		var f *threadSentFixture
		during := func() { revoked.Store(true) }
		body := selectedBody("Recheck", "Synthetic Friday")
		options := &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 8303, Messages: []testkit.MessageSeed{{UID: 1, Body: body}, {UID: 2, Body: body}}}}}
		options.BeforeUIDFetch = func() {
			if fetchedText(f.server) && texts.Add(-1) == 0 {
				during()
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
		_, endpoint := serveReads(t, f.server, true, bridge.BoundsPatch{}, nil, 0, func(token string) (owneroauth.BearerAccess, bool) {
			access, ok := authorizeGroupToken(token)
			return access, ok && !revoked.Load()
		})
		check := func(session *mcp.ClientSession, code string) {
			byUID := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX")["INBOX"]
			ids := []string{byUID[1], byUID[2]}
			requireExcerpts(t, session, "friday", ids, false, excerptRow(ids[0], "Synthetic Friday", false), excerptRow(ids[1], "Synthetic Friday", false))

			texts.Store(2)
			requireToolError(t, callTool(t, session, getMessagesTool, map[string]any{"messageIds": ids, "findText": "friday", "includeMatchExcerpt": true}), code)
			if left := texts.Load(); left != 0 {
				t.Fatalf("%s: %d text reads left, want the change during the last", code, left)
			}
		}
		check(seenClient(t, endpoint, "reader.test", "2026-07-28"), errAccessDenied)

		during = func() {
			if err := f.login("other@croton.test"); err != nil {
				panic(err)
			}
			if _, err := f.adapter.ListFolders(context.Background()); err != nil {
				panic(err)
			}
		}
		check(connectTestClient(t, Options{Mail: f.adapter}), errStaleID)
	})

	// A first match past the text a full read keeps after output shrinking
	// still has its passage.
	t.Run("ExcerptLong", func(t *testing.T) {
		t.Parallel()

		_, session, ids := findFixture(t, bridge.BoundsPatch{}, selectedBody("Long", strings.Repeat("p", maxToolResultBytes)+" Payment due Friday "+strings.Repeat("q", 200)))
		_, result := callSelected(t, session, map[string]any{}, ids...)
		if message := result.Results[0].Message; message.Truncation != (messageTruncation{Output: true}) || strings.Contains(message.Text, "Friday") {
			t.Fatalf("full read kept %d bytes, truncation %+v", len(message.Text), message.Truncation)
		}
		requireExcerpts(t, session, "payment due", ids, false,
			excerptRow(ids[0], strings.Repeat("p", 47)+" Payment due Friday "+strings.Repeat("q", 93), true))
	})
}
