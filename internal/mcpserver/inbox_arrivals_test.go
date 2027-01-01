package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

// arrivalsPage is the part of a check_inbox_arrivals result these tests read.
type arrivalsPage struct {
	Messages []struct {
		UID               uint32 `json:"uid"`
		Subject           string `json:"subject"`
		MetadataTruncated bool   `json:"metadataTruncated"`
	} `json:"messages"`
	Truncated  bool   `json:"truncated"`
	NextCursor string `json:"nextCursor"`
}

func arrivalsInbox() *testkit.StatefulOptions {
	return &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 7101, Messages: []testkit.MessageSeed{
		{UID: 1, Body: arrivalBody("Existing")},
	}}}}
}

func arrivalBody(subject string) string {
	return "From: sender@example.test\r\n" + senderlessBody(subject)
}

func senderlessBody(subject string) string {
	return "Subject: " + subject + "\r\n\r\nSynthetic arrival\r\n"
}

func deliver(t *testing.T, server *testkit.Server, subject string) uint32 {
	t.Helper()
	return deliverBody(t, server, arrivalBody(subject))
}

func deliverFrom(t *testing.T, server *testkit.Server, from, subject string) uint32 {
	t.Helper()
	return deliverBody(t, server, "From: "+from+"\r\n"+senderlessBody(subject))
}

func deliverBody(t *testing.T, server *testkit.Server, body string) uint32 {
	t.Helper()
	uid, err := server.InsertMessage("INBOX", testkit.MessageSeed{Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return uid
}

func deliverRead(t *testing.T, server *testkit.Server, subject string) uint32 {
	t.Helper()
	uid := deliver(t, server, subject)
	if err := server.SetMessageFlag("INBOX", uid, `\Seen`, true); err != nil {
		t.Fatal(err)
	}
	return uid
}

func arrivalUIDs(page arrivalsPage) []uint32 {
	var uids []uint32
	for _, message := range page.Messages {
		uids = append(uids, message.UID)
	}
	return uids
}

// checkArrivals calls check_inbox_arrivals and requires a result within the
// tool output cap and without a coverage key.
func checkArrivals(t *testing.T, session *mcp.ClientSession, args map[string]any) arrivalsPage {
	t.Helper()
	result := callTool(t, session, checkInboxArrivalsTool, args)
	if text := resultText(t, result); len(text) > maxToolResultBytes || !strings.Contains(text, `"messages":[`) || !strings.Contains(text, `"truncated":`) || strings.Contains(text, "CoverageIncomplete") {
		t.Fatalf("arrivals result of %d bytes: %.200s", len(text), text)
	}
	var page arrivalsPage
	decodeResult(t, result, &page)
	if page.NextCursor == "" {
		t.Fatal("arrivals result without nextCursor")
	}
	return page
}

// checkFiltered is checkArrivals with senderContains, subjectContains or both
// in args. It requires the result to have exactly the filtered keys, with a
// boolean coverage key for each filter given and no other, and returns its text
// and those booleans too.
func checkFiltered(t *testing.T, session *mcp.ClientSession, args map[string]any) (page arrivalsPage, text string, senderIncomplete, subjectIncomplete bool) {
	t.Helper()
	result := callTool(t, session, checkInboxArrivalsTool, args)
	var fields map[string]json.RawMessage
	decodeResult(t, result, &fields)
	want := []string{"messages", "nextCursor"}
	for _, coverage := range []struct {
		filter, key string
		incomplete  *bool
	}{
		{"senderContains", "senderCoverageIncomplete", &senderIncomplete},
		{"subjectContains", "subjectCoverageIncomplete", &subjectIncomplete},
	} {
		if args[coverage.filter] == nil {
			continue
		}
		want = append(want, coverage.key)
		value := string(fields[coverage.key])
		if value != "true" && value != "false" {
			t.Fatalf("%s = %q, want a boolean", coverage.key, value)
		}
		*coverage.incomplete = value == "true"
	}
	want = append(want, "truncated")
	if keys := slices.Sorted(maps.Keys(fields)); !slices.Equal(keys, want) || fields["messages"][0] != '[' {
		t.Fatalf("filtered result keys = %v, want %v, messages %.20s", keys, want, fields["messages"])
	}
	decodeResult(t, result, &page)
	return page, resultText(t, result), senderIncomplete, subjectIncomplete
}

// checkSender is checkFiltered with only a senderContains term.
func checkSender(t *testing.T, session *mcp.ClientSession, args map[string]any, term string) (arrivalsPage, string, bool) {
	t.Helper()
	args["senderContains"] = term
	page, text, incomplete, _ := checkFiltered(t, session, args)
	return page, text, incomplete
}

// arrivalTranscript is the commands Bridge saw after the first from ones. It
// drops the command tags, which never repeat, and the client's random order of
// FETCH items.
func arrivalTranscript(server *testkit.Server, from int) []string {
	var commands []string
	for _, command := range server.Commands()[from:] {
		_, raw, _ := strings.Cut(command.Raw, " ")
		commands = append(commands, strings.Replace(raw, "RFC822.SIZE FLAGS", "FLAGS RFC822.SIZE", 1))
	}
	return commands
}

// requireArrivalCounts calls check_inbox_arrivals with countsOnly, requires
// exactly the five count fields with these values and returns nextCursor.
func requireArrivalCounts(t *testing.T, session *mcp.ClientSession, args map[string]any, read, unread, unknown int, truncated bool) string {
	t.Helper()
	args["countsOnly"] = true
	result := callTool(t, session, checkInboxArrivalsTool, args)
	var page arrivalsPage
	decodeResult(t, result, &page)
	want := fmt.Sprintf(`{"read":%d,"unread":%d,"unknown":%d,"truncated":%t,"nextCursor":%q}`, read, unread, unknown, truncated, page.NextCursor)
	if text := resultText(t, result); text != want || page.NextCursor == "" {
		t.Fatalf("counts = %.300s, want %s", text, want)
	}
	return page.NextCursor
}

// requireHeaderReads requires that Bridge saw no write and no body read.
func requireHeaderReads(t *testing.T, server *testkit.Server) {
	t.Helper()
	if err := server.AssertReadOnlyCommands(); err != nil {
		t.Fatal(err)
	}
	for _, command := range server.Commands() {
		if testkit.ParseTranscriptCommand(command).Verb == "UID FETCH" && (!strings.Contains(command.Raw, "BODY.PEEK[HEADER") || strings.Count(command.Raw, "BODY") != 1) {
			t.Fatalf("arrivals fetched more than headers: %s", command.Raw)
		}
	}
}

func TestInboxArrivals(t *testing.T) {
	// The adapter's own bounds admit every page here, so only the tool
	// output cap shrinks it, and each shrunk page resumes just above its
	// last message.
	t.Run("Shrink", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor

		// Six arrivals of about 30000 bytes each fill no tool result alone.
		var want []uint32
		for index := range 6 {
			want = append(want, deliver(t, server, fmt.Sprintf("Synthetic arrival %d %s", index, strings.Repeat("s", 30000))))
		}
		var got []uint32
		shrunk := false
		for calls := 0; len(got) < len(want); calls++ {
			if calls == len(want) {
				t.Fatalf("arrivals stopped at %v, want %v", got, want)
			}
			page := checkArrivals(t, session, map[string]any{"cursor": cursor, "limit": 6})
			if len(page.Messages) == 0 {
				t.Fatalf("empty page after %v, want %v", got, want)
			}
			shrunk = shrunk || page.Truncated
			for _, message := range page.Messages {
				got = append(got, message.UID)
			}
			cursor = page.NextCursor
		}
		if fmt.Sprint(got) != fmt.Sprint(want) || !shrunk {
			t.Fatalf("arrivals = %v (shrunk %v), want %v each once", got, shrunk, want)
		}
		if page := checkArrivals(t, session, map[string]any{"cursor": cursor}); len(page.Messages) != 0 || page.Truncated {
			t.Fatalf("caught-up page = %+v", page)
		}

		// One arrival whose subject alone overflows is kept with its subject
		// halved, and the next call resumes at the arrival after it. Each
		// '<' is escaped to six JSON bytes.
		big := "Synthetic oversized " + strings.Repeat("<", 20000)
		oversized := deliver(t, server, big)
		after := deliver(t, server, "Synthetic after")
		page := checkArrivals(t, session, map[string]any{"cursor": cursor})
		if len(page.Messages) != 1 || page.Messages[0].UID != oversized || !page.Truncated {
			t.Fatalf("oversized page = %d messages, truncated %v", len(page.Messages), page.Truncated)
		}
		if kept := page.Messages[0]; !kept.MetadataTruncated || len(kept.Subject) >= len(big) || len(kept.Subject) == 0 || !strings.HasPrefix(big, kept.Subject) {
			t.Fatalf("oversized subject of %d bytes, metadataTruncated %v", len(kept.Subject), kept.MetadataTruncated)
		}
		page = checkArrivals(t, session, map[string]any{"cursor": page.NextCursor})
		if len(page.Messages) != 1 || page.Messages[0].UID != after || page.Messages[0].MetadataTruncated || page.Truncated {
			t.Fatalf("page after oversized = %+v", page)
		}
		if page = checkArrivals(t, session, map[string]any{"cursor": page.NextCursor}); len(page.Messages) != 0 {
			t.Fatalf("caught-up page = %+v", page)
		}

		// Alternating read and unread arrivals: a filtered page the output
		// cap shrinks resumes above its last unread message, neither at the
		// adapter's final cursor nor above a read message's place in the
		// unfiltered page.
		cursor, want, got, shrunk = page.NextCursor, nil, nil, false
		for index := range 12 {
			subject := fmt.Sprintf("Synthetic alternating %d %s", index, strings.Repeat("s", 30000))
			if index%2 == 0 {
				deliverRead(t, server, subject)
				continue
			}
			want = append(want, deliver(t, server, subject))
		}
		for calls, more := 0, true; more; calls++ {
			if calls == 12 {
				t.Fatalf("filtered arrivals stopped at %v, want %v", got, want)
			}
			page := checkArrivals(t, session, map[string]any{"cursor": cursor, "limit": 12, "excludeRead": true})
			got = append(got, arrivalUIDs(page)...)
			cursor, more = page.NextCursor, page.Truncated
			shrunk = shrunk || more
		}
		if !slices.Equal(got, want) || !shrunk {
			t.Fatalf("filtered arrivals = %v (shrunk %v), want %v each once", got, shrunk, want)
		}
		if page := checkArrivals(t, session, map[string]any{"cursor": cursor}); len(page.Messages) != 0 || page.Truncated {
			t.Fatalf("caught-up page after filtering = %+v", page)
		}
	})

	// excludeRead drops read arrivals from the page limit bounds, and the
	// checkpoint still moves past them.
	t.Run("ExcludeRead", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		start := checkArrivals(t, session, map[string]any{"excludeRead": true}).NextCursor
		arrivals := []uint32{deliverRead(t, server, "Synthetic read one"), deliverRead(t, server, "Synthetic read two"), deliver(t, server, "Synthetic unread")}

		cursor := start
		for _, want := range []struct {
			uids      []uint32
			truncated bool
		}{{nil, true}, {arrivals[2:], false}, {nil, false}} {
			page := checkArrivals(t, session, map[string]any{"cursor": cursor, "limit": 2, "excludeRead": true})
			if !slices.Equal(arrivalUIDs(page), want.uids) || page.Truncated != want.truncated {
				t.Fatalf("filtered page = %+v, want %v truncated %v", page, want.uids, want.truncated)
			}
			cursor = page.NextCursor
		}
		for _, args := range []map[string]any{{"cursor": start}, {"cursor": start, "excludeRead": false}} {
			if page := checkArrivals(t, session, args); !slices.Equal(arrivalUIDs(page), arrivals) || page.Truncated {
				t.Fatalf("unfiltered page for %v = %+v", args, page)
			}
		}

		requireHeaderReads(t, server)
	})

	// Only a known read state is dropped, and only when asked, each kept row
	// with its own resume cursor. An omitted flag decodes to false. The fake
	// server always answers FLAGS, so the unknown state is projected from an
	// adapter page.
	t.Run("ReadStates", func(t *testing.T) {
		for excludeRead, want := range map[bool][]uint32{false: {2, 3, 4}, true: {3, 4}} {
			page := bridge.InboxArrivalsPage{NextCursor: "end", Truncated: true, Resume: []string{"after 2", "after 3", "after 4"}}
			for index, state := range []bridge.ReadState{bridge.ReadStateRead, bridge.ReadStateUnknown, bridge.ReadStateUnread} {
				page.Messages = append(page.Messages, bridge.MessageMetadata{ID: "synthetic", Mailbox: "INBOX", UIDValidity: 7101, UID: uint32(index + 2), ReadState: state})
			}
			projected, code := projectArrivals(page, 3, excludeRead)
			if code != "" {
				t.Fatal(code)
			}
			result := projected.(*inboxArrivalsResult)
			var uids []uint32
			var resume []string
			for _, message := range result.Messages {
				uids = append(uids, message.UID)
				resume = append(resume, fmt.Sprintf("after %d", message.UID))
			}
			if !slices.Equal(uids, want) || !slices.Equal(result.resume, resume) || result.NextCursor != "end" || !result.Truncated {
				t.Fatalf("excludeRead %v = UIDs %v, want %v; result %+v", excludeRead, uids, want, result)
			}
		}
	})

	// Without limit, a count covers every arrival within the default limit.
	t.Run("Counts", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := requireArrivalCounts(t, session, map[string]any{}, 0, 0, 0, false)
		deliverRead(t, server, "Synthetic read")
		deliver(t, server, "Synthetic unread one")
		deliver(t, server, "Synthetic unread two")
		requireArrivalCounts(t, session, map[string]any{"cursor": cursor}, 1, 2, 0, false)
		requireHeaderReads(t, server)
	})

	// Each read arrival is counted, and a page that limit cuts resumes just
	// above its last counted one. The fake server always answers FLAGS, so the
	// unknown state is counted from an adapter page.
	t.Run("CountResume", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := requireArrivalCounts(t, session, map[string]any{}, 0, 0, 0, false)
		deliverRead(t, server, "Synthetic read one")
		deliverRead(t, server, "Synthetic read two")
		deliver(t, server, "Synthetic unread")
		cursor = requireArrivalCounts(t, session, map[string]any{"cursor": cursor, "limit": 2}, 2, 0, 0, true)
		requireArrivalCounts(t, session, map[string]any{"cursor": cursor, "limit": 2}, 0, 1, 0, false)

		page := bridge.InboxArrivalsPage{NextCursor: "end", Truncated: true, Messages: []bridge.MessageMetadata{
			{ID: "synthetic", Mailbox: "INBOX", UIDValidity: 7101, UID: 2, ReadState: bridge.ReadStateUnknown},
		}}
		if counts, code := countArrivals(page); code != "" || counts != (inboxArrivalCountsResult{Unknown: 1, Truncated: true, NextCursor: "end"}) {
			t.Fatalf("unknown counts = %+v, %q", counts, code)
		}
		page.Messages[0].ID = ""
		if counts, code := countArrivals(page); code != errUnavailable {
			t.Fatalf("counts without a read identity = %+v, %q", counts, code)
		}
	})

	// Counts cover the whole adapter page where the tool output cap shortens
	// the messages of the same page.
	t.Run("CountSize", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := requireArrivalCounts(t, session, map[string]any{}, 0, 0, 0, false)
		for index := range 5 {
			deliver(t, server, fmt.Sprintf("Synthetic arrival %d %s", index, strings.Repeat("s", 30000)))
		}
		deliverRead(t, server, "Synthetic read "+strings.Repeat("s", 30000))
		deliver(t, server, "Synthetic after")

		if page := checkArrivals(t, session, map[string]any{"cursor": cursor, "limit": 6}); len(page.Messages) >= 6 || !page.Truncated {
			t.Fatalf("message page = %d messages, truncated %v, want it shrunk", len(page.Messages), page.Truncated)
		}
		cursor = requireArrivalCounts(t, session, map[string]any{"cursor": cursor, "limit": 6}, 1, 5, 0, true)
		requireArrivalCounts(t, session, map[string]any{"cursor": cursor, "limit": 6}, 0, 1, 0, false)
	})

	// Refused arguments carry a valid cursor, so only countsOnly can refuse
	// them, and an explicit false answers with the bytes an omitted one does.
	t.Run("CountInput", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor
		uid := deliver(t, server, "Synthetic arrival")

		_, other := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		stale := checkArrivals(t, connectTestClient(t, Options{Mail: other}), map[string]any{}).NextCursor

		commands := len(server.Commands())
		for _, args := range []map[string]any{
			{"cursor": cursor, "countsOnly": nil},
			{"cursor": cursor, "countsOnly": 1},
			{"cursor": cursor, "CountsOnly": true},
			{"cursor": cursor, "countsOnly": true, "excludeRead": true},
		} {
			requireToolError(t, callTool(t, session, checkInboxArrivalsTool, args), errInvalidArgument)
		}
		for _, countsOnly := range []bool{false, true} {
			requireToolError(t, callTool(t, session, checkInboxArrivalsTool, map[string]any{"cursor": stale, "countsOnly": countsOnly}), errStaleID)
		}
		if got := server.Commands()[commands:]; len(got) != 0 {
			t.Fatalf("refused counts reached Bridge: %v", got)
		}

		omitted := checkArrivals(t, session, map[string]any{"cursor": cursor})
		if !slices.Equal(arrivalUIDs(omitted), []uint32{uid}) {
			t.Fatalf("arrivals = %+v, want UID %d", omitted, uid)
		}
		want := resultText(t, callTool(t, session, checkInboxArrivalsTool, map[string]any{"cursor": cursor}))
		if got := resultText(t, callTool(t, session, checkInboxArrivalsTool, map[string]any{"cursor": cursor, "countsOnly": false})); got != want {
			t.Fatalf("countsOnly false = %s, want %s", got, want)
		}
	})

	// senderContains filters the displayed From of the page an ordinary call
	// returns, never its subjects, and sends Bridge nothing else.
	t.Run("Sender", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		start, _, incomplete := checkSender(t, session, map[string]any{}, "awaited")
		if len(start.Messages) != 0 || start.Truncated || incomplete {
			t.Fatalf("baseline = %+v, incomplete %v", start, incomplete)
		}
		deliverFrom(t, server, "Other One <one@other.test>", "Re: Élodie Awaited wrote")
		deliverFrom(t, server, "Other Two <two@other.test>", "élodie awaited <elodie@awaited.test>")
		match := deliverFrom(t, server, "=?utf-8?Q?=C3=89lodie_Awaited?= <elodie@awaited.test>", "Synthetic reply")

		cursor := start.NextCursor
		for _, want := range [][]uint32{nil, {match}} {
			args := map[string]any{"cursor": cursor, "limit": 2}
			before := len(server.Commands())
			ordinary := checkArrivals(t, session, args)
			commands := arrivalTranscript(server, before)

			before = len(server.Commands())
			page, text, incomplete := checkSender(t, session, args, "éLODIE awaited <")
			if !slices.Equal(arrivalUIDs(page), want) || page.Truncated != (want == nil) || incomplete || strings.Contains(text, "other.test") {
				t.Fatalf("filtered page = %s, want %v", text, want)
			}
			if page.Truncated != ordinary.Truncated || page.NextCursor != ordinary.NextCursor {
				t.Fatalf("filtered page = %+v, ordinary page %+v", page, ordinary)
			}
			if got := arrivalTranscript(server, before); len(got) == 0 || !slices.Equal(got, commands) {
				t.Fatalf("filtered commands = %q, want %q", got, commands)
			}
			cursor = page.NextCursor
		}
		requireHeaderReads(t, server)
	})

	// The output cap shortens the ordinary excludeRead page before the filter
	// sees it, so both walk the same cursors. Each sender has read and unread
	// arrivals.
	t.Run("SenderShrink", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor

		var want, got []uint32
		for index := range 12 {
			from := []string{"Awaited <awaited@example.test>", "Unrelated <unrelated@example.test>"}[index%2]
			uid := deliverFrom(t, server, from, fmt.Sprintf("Synthetic by %s %d %s", from, index, strings.Repeat("s", 30000)))
			if index%6 < 2 {
				if err := server.SetMessageFlag("INBOX", uid, `\Seen`, true); err != nil {
					t.Fatal(err)
				}
			} else if index%2 == 0 {
				want = append(want, uid)
			}
		}
		shrunk := false
		for calls, more := 0, true; more; calls++ {
			if calls == 12 {
				t.Fatalf("filtered arrivals stopped at %v, want %v", got, want)
			}
			args := map[string]any{"cursor": cursor, "limit": 12, "excludeRead": true}
			ordinary := checkArrivals(t, session, args)
			page, text, incomplete := checkSender(t, session, args, "awaited@")
			if page.Truncated != ordinary.Truncated || page.NextCursor != ordinary.NextCursor || incomplete || strings.Contains(strings.ToLower(text), "unrelated") {
				t.Fatalf("filtered page of %v left the ordinary page of %v, incomplete %v", arrivalUIDs(page), arrivalUIDs(ordinary), incomplete)
			}
			got = append(got, arrivalUIDs(page)...)
			cursor, more = page.NextCursor, page.Truncated
			shrunk = shrunk || more
		}
		if !slices.Equal(got, want) || !shrunk {
			t.Fatalf("filtered arrivals = %v (shrunk %v), want %v each once", got, shrunk, want)
		}

		// An ordinary page that exactly fills the cap has no room for the
		// filtered key, and is refused rather than shrunk past a match.
		full := &inboxArrivalsResult{Messages: []messageResult{{UID: 2, From: "awaited@example.test"}, {UID: 3, From: "awaited@example.test", Subject: "s"}}, NextCursor: "end", resume: []string{"after 2", "end"}}
		encoded, _, err := encodeBounded(full)
		if err != nil {
			t.Fatal(err)
		}
		full.Messages[1].Subject += strings.Repeat("s", maxToolResultBytes-len(encoded))
		filtered, code := filterArrivals(full, new("awaited"), nil)
		if code != "" || len(full.Messages) != 2 {
			t.Fatalf("full page = %d messages, %q", len(full.Messages), code)
		}
		if _, _, err := encodeBounded(filtered); !errors.Is(err, errOutputExceeded) {
			t.Fatalf("overflowing filtered page = %v, want it refused", err)
		}
	})

	// A missing or clipped From is reported as incomplete coverage, never as
	// a match, and only when the ordinary page holds it.
	t.Run("SenderCoverage", func(t *testing.T) {
		clipped := "From: " + strings.Repeat("x", 600) + " <awaited@example.test>\r\n" + senderlessBody("Synthetic clipped")
		for _, tc := range []struct {
			name, body       string
			read, incomplete bool
		}{
			{name: "complete miss", body: arrivalBody("awaited")},
			{name: "missing", body: senderlessBody("awaited"), incomplete: true},
			{name: "clipped", body: clipped, incomplete: true},
			{name: "missing but excluded", body: senderlessBody("awaited"), read: true},
		} {
			server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
			session := connectTestClient(t, Options{Mail: adapter})
			cursor := checkArrivals(t, session, map[string]any{}).NextCursor
			deliver(t, server, "Synthetic known sender")
			uid := deliverBody(t, server, tc.body)
			if err := server.SetMessageFlag("INBOX", uid, `\Seen`, tc.read); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{"cursor": cursor, "excludeRead": true}
			if page, text, incomplete := checkSender(t, session, args, "awaited"); len(page.Messages) != 0 || page.Truncated || incomplete != tc.incomplete {
				t.Fatalf("%s: filtered page = %s, want incomplete %v", tc.name, text, tc.incomplete)
			}
		}
	})

	// Refused terms carry a valid cursor, so only senderContains can refuse
	// them, and the longest term reaches Bridge, even beside countsOnly false.
	t.Run("SenderInput", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor
		uid := deliverFrom(t, server, strings.Repeat("é", 127)+"m <awaited@example.test>", "Synthetic arrival")

		_, other := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		stale := checkArrivals(t, connectTestClient(t, Options{Mail: other}), map[string]any{}).NextCursor

		commands := len(server.Commands())
		for _, args := range []map[string]any{
			{"cursor": cursor, "senderContains": nil},
			{"cursor": cursor, "SenderContains": "awaited"},
			{"cursor": cursor, "senderContains": " \t"},
			{"cursor": cursor, "senderContains": strings.Repeat("é", 128)},
			{"cursor": cursor, "senderContains": "awaited", "countsOnly": true},
		} {
			requireToolError(t, callTool(t, session, checkInboxArrivalsTool, args), errInvalidArgument)
		}
		if _, code := runCheckInboxArrivals(t.Context(), Options{Mail: adapter}, json.RawMessage("{\"senderContains\":\"\xff\"}")); code != errInvalidArgument {
			t.Fatalf("malformed term = %q, want %q", code, errInvalidArgument)
		}
		requireToolError(t, callTool(t, session, checkInboxArrivalsTool, map[string]any{"cursor": stale, "senderContains": "awaited"}), errStaleID)
		if got := server.Commands()[commands:]; len(got) != 0 {
			t.Fatalf("refused terms reached Bridge: %v", got)
		}

		if page, text, _ := checkSender(t, session, map[string]any{"cursor": cursor, "countsOnly": false}, strings.Repeat("é", 127)+"m"); !slices.Equal(arrivalUIDs(page), []uint32{uid}) {
			t.Fatalf("255-byte term = %s, want UID %d", text, uid)
		}
	})

	// subjectContains filters the displayed subject of the page an ordinary
	// call returns, never its From, and with senderContains only a message
	// matching both stays. Bridge sees the same commands and keeps its flags.
	t.Run("Subject", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor
		deliverFrom(t, server, "Your Receipt <service@example.test>", "Synthetic sign-in notice")
		other := deliverFrom(t, server, "Other <other@other.test>", "Your receipt from Other")
		match := deliverFrom(t, server, "Service <service@example.test>", "Your RECEIPT #12")
		if err := server.SetMessageFlag("INBOX", match, `\Flagged`, true); err != nil {
			t.Fatal(err)
		}
		inbox, _ := server.MailboxSnapshot("INBOX")

		before := len(server.Commands())
		ordinary := checkArrivals(t, session, map[string]any{"cursor": cursor})
		commands := arrivalTranscript(server, before)
		for _, tc := range []struct {
			args map[string]any
			want []uint32
		}{
			{map[string]any{"cursor": cursor, "subjectContains": "yOUR rECEIPT"}, []uint32{other, match}},
			{map[string]any{"cursor": cursor, "subjectContains": "yOUR rECEIPT", "senderContains": "SERVICE@"}, []uint32{match}},
		} {
			before = len(server.Commands())
			page, text, senderIncomplete, subjectIncomplete := checkFiltered(t, session, tc.args)
			if !slices.Equal(arrivalUIDs(page), tc.want) || senderIncomplete || subjectIncomplete || strings.Contains(text, "sign-in") {
				t.Fatalf("filtered page = %s, want %v", text, tc.want)
			}
			if page.Truncated != ordinary.Truncated || page.NextCursor != ordinary.NextCursor {
				t.Fatalf("filtered page = %+v, ordinary page %+v", page, ordinary)
			}
			if got := arrivalTranscript(server, before); len(got) == 0 || !slices.Equal(got, commands) {
				t.Fatalf("filtered commands = %q, want %q", got, commands)
			}
		}
		requireHeaderReads(t, server)
		if got, _ := server.MailboxSnapshot("INBOX"); !reflect.DeepEqual(got, inbox) {
			t.Fatalf("INBOX after filtering = %+v, want %+v", got, inbox)
		}
	})

	// The output cap shortens the ordinary excludeRead page before the subject
	// filter sees it, so both walk the same cursors, through a page that is
	// empty and truncated too.
	t.Run("SubjectShrink", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor

		// Each arrival fills most of a tool result, and the first matches are
		// read or behind unread misses.
		var want, got []uint32
		for index, tc := range []struct{ awaited, read bool }{{true, true}, {}, {}, {}, {true, false}, {true, true}, {}, {true, false}, {true, false}} {
			subject := fmt.Sprintf("Synthetic unrelated %d ", index)
			if tc.awaited {
				subject = fmt.Sprintf("Synthetic awaited %d ", index)
			}
			subject += strings.Repeat("s", 30000)
			if tc.read {
				deliverRead(t, server, subject)
			} else if uid := deliver(t, server, subject); tc.awaited {
				want = append(want, uid)
			}
		}
		empty, shrunk := false, false
		for calls, more := 0, true; more; calls++ {
			if calls == 9 {
				t.Fatalf("filtered arrivals stopped at %v, want %v", got, want)
			}
			ordinary := checkArrivals(t, session, map[string]any{"cursor": cursor, "limit": 9, "excludeRead": true})
			var matches []uint32
			for _, message := range ordinary.Messages {
				if strings.Contains(message.Subject, "awaited") {
					matches = append(matches, message.UID)
				}
			}
			page, text, _, incomplete := checkFiltered(t, session, map[string]any{"cursor": cursor, "limit": 9, "excludeRead": true, "subjectContains": "AWAITED"})
			if !slices.Equal(arrivalUIDs(page), matches) || page.Truncated != ordinary.Truncated || page.NextCursor != ordinary.NextCursor || incomplete || strings.Contains(text, "unrelated") {
				t.Fatalf("filtered page of %v left the ordinary page of %v, incomplete %v", arrivalUIDs(page), arrivalUIDs(ordinary), incomplete)
			}
			got = append(got, matches...)
			cursor, more = page.NextCursor, page.Truncated
			shrunk = shrunk || more
			empty = empty || more && len(matches) == 0
		}
		if !slices.Equal(got, want) || !shrunk || !empty {
			t.Fatalf("filtered arrivals = %v (shrunk %v, empty page %v), want %v each once", got, shrunk, empty, want)
		}

		// An ordinary page that exactly fills the cap has no room for the
		// filtered key, and is refused with both matches whole.
		full := &inboxArrivalsResult{Messages: []messageResult{{UID: 2, Subject: "awaited"}, {UID: 3, Subject: "awaited"}}, NextCursor: "end", resume: []string{"after 2", "end"}}
		encoded, _, err := encodeBounded(full)
		if err != nil {
			t.Fatal(err)
		}
		full.Messages[1].Subject += strings.Repeat("s", maxToolResultBytes-len(encoded))
		whole := slices.Clone(full.Messages)
		filtered, code := filterArrivals(full, nil, new("awaited"))
		if code != "" {
			t.Fatal(code)
		}
		if _, _, err := encodeBounded(filtered); !errors.Is(err, errOutputExceeded) || !slices.Equal(filtered.(*filteredArrivalsResult).Messages, whole) {
			t.Fatalf("overflowing filtered page = %v, want it refused whole", err)
		}
	})

	// Each coverage warning covers the whole ordinary page, whatever the other
	// filter matches, and comes only with its own filter.
	t.Run("SubjectCoverage", func(t *testing.T) {
		awaited, other := "From: awaited@example.test\r\n", "From: other@other.test\r\n"
		for _, tc := range []struct {
			name, body      string
			read            bool
			sender, subject bool
		}{
			{name: "complete", body: other + senderlessBody("Synthetic notice")},
			{name: "missing subject, other sender", body: other + "\r\nreceipt\r\n", subject: true},
			{name: "missing subject, awaited sender", body: awaited + "\r\nreceipt\r\n", subject: true},
			{name: "blank subject, other sender", body: other + senderlessBody("\u00a0"), subject: true},
			{name: "missing sender, other subject", body: senderlessBody("Synthetic notice"), sender: true},
			{name: "missing sender, awaited subject", body: senderlessBody("Synthetic receipt"), sender: true},
			{name: "cut sender, other subject", body: "From: " + strings.Repeat("x", 600) + " <awaited@example.test>\r\n" + senderlessBody("Synthetic notice"), sender: true, subject: true},
			{name: "cut subject, other sender", body: other + senderlessBody(strings.Repeat("<", 20000)+" receipt"), sender: true, subject: true},
			{name: "missing both but excluded", body: "To: other@other.test\r\n\r\nreceipt\r\n", read: true},
		} {
			server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()}, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536), MaxOutputBytes: bridge.Int(400000)})
			session := connectTestClient(t, Options{Mail: adapter})
			cursor := checkArrivals(t, session, map[string]any{}).NextCursor
			uid := deliverBody(t, server, tc.body)
			if err := server.SetMessageFlag("INBOX", uid, `\Seen`, tc.read); err != nil {
				t.Fatal(err)
			}
			// A complete row after the tested one never clears its warning.
			deliverFrom(t, server, "other@other.test", "Synthetic complete")
			args := func(filters ...string) map[string]any {
				args := map[string]any{"cursor": cursor, "excludeRead": true}
				for index := 0; index < len(filters); index += 2 {
					args[filters[index]] = filters[index+1]
				}
				return args
			}
			page, text, sender, subject := checkFiltered(t, session, args("senderContains", "awaited", "subjectContains", "receipt"))
			if len(page.Messages) != 0 || sender != tc.sender || subject != tc.subject {
				t.Fatalf("%s: filtered page = %.300s, want sender %v, subject %v incomplete", tc.name, text, tc.sender, tc.subject)
			}
			if _, _, _, subject := checkFiltered(t, session, args("subjectContains", "absent")); subject != tc.subject {
				t.Fatalf("%s: subject-only coverage incomplete = %v, want %v", tc.name, subject, tc.subject)
			}
			if _, _, sender, _ := checkFiltered(t, session, args("senderContains", "absent")); sender != tc.sender {
				t.Fatalf("%s: sender-only coverage incomplete = %v, want %v", tc.name, sender, tc.sender)
			}
			checkArrivals(t, session, args())
		}
	})

	// Refused terms carry a valid cursor, so only subjectContains can refuse
	// them, and the longest term reaches Bridge, even beside countsOnly false.
	t.Run("SubjectInput", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor
		longest := strings.Repeat("s", 255)
		uid := deliver(t, server, "Synthetic "+longest)

		commands := len(server.Commands())
		for _, args := range []map[string]any{
			{"cursor": cursor, "subjectContains": nil},
			{"cursor": cursor, "subjectContains": 1},
			{"cursor": cursor, "SubjectContains": "receipt"},
			{"cursor": cursor, "subjectContains": ""},
			{"cursor": cursor, "subjectContains": " \t"},
			{"cursor": cursor, "subjectContains": longest + "s"},
			{"cursor": cursor, "subjectContains": strings.Repeat("é", 128)},
			{"cursor": cursor, "subjectContains": "receipt", "countsOnly": true},
			{"cursor": cursor, "subjectContains": " ", "senderContains": "sender"},
		} {
			requireToolError(t, callTool(t, session, checkInboxArrivalsTool, args), errInvalidArgument)
		}
		for _, term := range []string{"\xff", `\ud800`} {
			if _, code := runCheckInboxArrivals(t.Context(), Options{Mail: adapter}, json.RawMessage(`{"subjectContains":"`+term+`"}`)); code != errInvalidArgument {
				t.Fatalf("malformed term %q = %q, want %q", term, code, errInvalidArgument)
			}
		}
		if got := server.Commands()[commands:]; len(got) != 0 {
			t.Fatalf("refused terms reached Bridge: %v", got)
		}

		if page, text, _, _ := checkFiltered(t, session, map[string]any{"cursor": cursor, "countsOnly": false, "subjectContains": longest}); !slices.Equal(arrivalUIDs(page), []uint32{uid}) {
			t.Fatalf("255-byte term = %s, want UID %d", text, uid)
		}
	})

	// A subject the adapter halved to its own output bound is marked
	// metadataTruncated even when the message has no sender.
	t.Run("Bound", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()}, bridge.BoundsPatch{MaxOutputBytes: bridge.Int(1024)})
		session := connectTestClient(t, Options{Mail: adapter})
		cursor := checkArrivals(t, session, map[string]any{}).NextCursor
		subject := strings.Repeat("s", 5000)
		deliverBody(t, server, senderlessBody(subject))
		page := checkArrivals(t, session, map[string]any{"cursor": cursor})
		if len(page.Messages) != 1 || page.Truncated {
			t.Fatalf("bounded page = %+v", page)
		}
		if kept := page.Messages[0]; !kept.MetadataTruncated || kept.Subject == "" || len(kept.Subject) >= len(subject) || !strings.HasPrefix(subject, kept.Subject) {
			t.Fatalf("bounded subject of %d bytes, metadataTruncated %v", len(kept.Subject), kept.MetadataTruncated)
		}
	})

	// Over HTTP with writes on or off, a mail.read bearer lists and runs the
	// read; an organize-only bearer and invalid arguments are refused before
	// any IMAP command.
	t.Run("HTTP", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: arrivalsInbox()})
		for _, writes := range []bool{false, true} {
			endpoint := seenEndpoint(t, adapter, writes, nil, authorizeGroupToken)
			reader := seenClient(t, endpoint, "reader.test", "2026-07-28")
			if hints := listedTool(t, reader, checkInboxArrivalsTool).Annotations; !hints.ReadOnlyHint || hints.OpenWorldHint == nil || *hints.OpenWorldHint {
				t.Fatalf("arrivals hints = %+v, want closed-world read-only", hints)
			}
			baseline := checkArrivals(t, reader, map[string]any{})
			if len(baseline.Messages) != 0 || baseline.Truncated {
				t.Fatalf("baseline = %+v, want no messages", baseline)
			}
			uid := deliver(t, server, "Synthetic remote arrival")
			if page := checkArrivals(t, reader, map[string]any{"cursor": baseline.NextCursor}); len(page.Messages) != 1 || page.Messages[0].UID != uid {
				t.Fatalf("arrivals = %+v, want UID %d", page, uid)
			}

			commands := len(server.Commands())
			organizer := seenClient(t, endpoint, "organize.test", "2026-07-28")
			requireToolError(t, callTool(t, organizer, checkInboxArrivalsTool, map[string]any{"cursor": baseline.NextCursor}), errAccessDenied)
			for _, args := range []map[string]any{
				{"cursor": ""},
				{"limit": 0},
				{"cursor": nil},
				{"limit": nil},
				{"cursor": baseline.NextCursor, "excludeRead": "true"},
				{"excludeRead": nil},
				{"unknown": 1},
				{"Cursor": baseline.NextCursor},
				{"cursor": baseline.NextCursor, "Limit": 5},
			} {
				requireToolError(t, callTool(t, reader, checkInboxArrivalsTool, args), errInvalidArgument)
			}
			// A request that omits its arguments object reaches the handler
			// as nil and is valid; a null object is not.
			if _, code := runCheckInboxArrivals(t.Context(), Options{Mail: &fakeMail{}}, nil); code != errUnavailable {
				t.Fatalf("omitted arguments = %q, want the adapter check's %q", code, errUnavailable)
			}
			if _, code := runCheckInboxArrivals(t.Context(), Options{Mail: adapter}, json.RawMessage("null")); code != errInvalidArgument {
				t.Fatalf("null arguments = %q, want %q", code, errInvalidArgument)
			}
			if got := server.Commands()[commands:]; len(got) != 0 {
				t.Fatalf("refused arrivals reached Bridge with writes %v: %v", writes, got)
			}
		}
	})

	// A check queued behind the only session whose bearer is revoked before
	// it gets one is refused without an IMAP command, on a public or private
	// listener.
	for name, public := range map[string]bool{"RevokedQueuedPublic": true, "RevokedQueuedPrivate": false} {
		t.Run(name, func(t *testing.T) {
			examined := make(chan struct{}, 4)
			gate := make(chan struct{})
			seeds := arrivalsInbox()
			seeds.BeforeExamine = func() {
				examined <- struct{}{}
				<-gate
			}
			server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: seeds})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)

			var mu sync.Mutex
			checks, revoked := map[string]int{}, map[string]bool{}
			access := func(token string) (owneroauth.BearerAccess, bool) {
				mu.Lock()
				defer mu.Unlock()
				checks[token]++
				return owneroauth.BearerAccess{Client: "arrivals-client.test", Scopes: []string{owneroauth.ScopeRead}}, !revoked[token]
			}
			checked := func(token string) int {
				mu.Lock()
				defer mu.Unlock()
				return checks[token]
			}
			_, endpoint := serveReads(t, server, public, bridge.BoundsPatch{ReadSessions: bridge.Int(1)}, nil, 0, access)
			holder := seenClient(t, endpoint, "holder.test", "2026-07-28")
			waiting := seenClient(t, endpoint, "waiting.test", "2026-07-28")

			call := func(session *mcp.ClientSession) <-chan *mcp.CallToolResult {
				done := make(chan *mcp.CallToolResult, 1)
				go func() {
					result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: checkInboxArrivalsTool, Arguments: map[string]any{}})
					if err != nil {
						result = nil
					}
					done <- result
				}()
				return done
			}
			held := call(holder)
			receiveWithin(t, examined, "holder EXAMINE")

			// The waiting call has passed HTTP admission and MCP dispatch once
			// its bearer has been checked twice more.
			base := checked("waiting.test")
			queued := call(waiting)
			for deadline := time.Now().Add(5 * time.Second); checked("waiting.test") < base+2; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("waiting check was not dispatched")
				}
			}
			mu.Lock()
			revoked["waiting.test"] = true
			mu.Unlock()
			release()

			if result := receiveWithin(t, held, "holder result"); result == nil || result.IsError {
				t.Fatal("holder call failed")
			}
			commands := len(server.Commands())
			if result := receiveWithin(t, queued, "waiting result"); result == nil {
				t.Fatal("waiting call failed")
			} else {
				requireToolError(t, result, errAccessDenied)
			}
			if got := server.Commands()[commands:]; len(got) != 0 || len(examined) != 0 {
				t.Fatalf("a revoked queued check reached Bridge: %v", got)
			}
		})
	}
}
