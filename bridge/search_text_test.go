package bridge_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/testkit"
)

func TestSearchTextAndRecipients(t *testing.T) {
	t.Parallel()

	inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7101}
	for _, seed := range []struct {
		uid          uint32
		from, to, cc string
		body         string
		seen         bool
		arrived      time.Time
	}{
		{101, "alice@croton.test", "bob@croton.test", "carol@croton.test", "Quarterly budget attached.", false, time.Time{}},
		{102, "alice@croton.test", "bob@croton.test", "dave@croton.test", "The quarterly budget again.", true, time.Time{}},
		{103, "erin@croton.test", "frank@croton.test", "carol@croton.test", "Holiday plans.", false, time.Time{}},
		{104, "alice@croton.test", "bob@croton.test", "carol@croton.test", "Holiday budget.", false, time.Time{}},
		{105, "alice@croton.test", "bob@croton.test", "carol@croton.test", "Quarterly budget, early.", false, time.Date(2025, time.December, 1, 12, 0, 0, 0, time.UTC)},
		{106, "alice@croton.test", "bob@croton.test", "carol@croton.test", "Quarterly budget, late.", false, time.Date(2026, time.February, 1, 12, 0, 0, 0, time.UTC)},
	} {
		message := testkit.MessageSeed{UID: seed.uid, InternalDate: seed.arrived, Body: fmt.Sprintf("From: %s\r\nTo: %s\r\nCc: %s\r\nSubject: Synthetic %d\r\n\r\n%s\r\n", seed.from, seed.to, seed.cc, seed.uid, seed.body)}
		if seed.seen {
			message.Flags = []string{`\Seen`}
		}
		inbox.Messages = append(inbox.Messages, message)
	}
	server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}}})
	if err != nil {
		t.Fatalf("start fake server: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	adapter, err := bridge.NewAdapter(fakeServerConfig(t, server.Addr(), bridge.TLSModeImplicit, bridge.TLSConfig{SPKISHA256: server.SPKISHA256()}))
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	for _, tc := range []struct {
		name     string
		query    bridge.SearchQuery
		criteria []string
		want     []uint32
	}{
		{"text", bridge.SearchQuery{Text: "quarterly"}, []string{`BODY "quarterly"`}, []uint32{106, 105, 102, 101}},
		{"to", bridge.SearchQuery{To: "bob@"}, []string{`TO "bob@"`}, []uint32{106, 105, 104, 102, 101}},
		{"cc", bridge.SearchQuery{Cc: "carol"}, []string{`CC "carol"`}, []uint32{106, 105, 104, 103, 101}},
		{
			"combined",
			bridge.SearchQuery{Sender: "alice", Text: "budget", To: "bob", Cc: "carol", Unread: true},
			[]string{`FROM "alice"`, `TO "bob"`, `CC "carol"`, `BODY "budget"`, "UNSEEN"},
			[]uint32{106, 105, 104, 101},
		},
		{
			"dated",
			bridge.SearchQuery{Since: time.Date(2025, time.December, 15, 0, 0, 0, 0, time.UTC), Before: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC), Text: "quarterly", To: "bob", Cc: "carol"},
			[]string{`SINCE "15-Dec-2025"`, `BEFORE "15-Jan-2026"`, `TO "bob"`, `CC "carol"`, `BODY "quarterly"`},
			[]uint32{101},
		},
		{"subject and text", bridge.SearchQuery{Subject: "Synthetic 10", Text: "holiday", Cc: "carol"}, []string{`SUBJECT "Synthetic 10"`, `BODY "holiday"`, `CC "carol"`}, []uint32{104, 103}},
		{"no match", bridge.SearchQuery{Text: "budget", To: "frank"}, []string{`BODY "budget"`, `TO "frank"`}, nil},
		{
			"sender alternatives without a subject",
			bridge.SearchQuery{SenderAny: []string{"erin", "alice@"}, ExcludeSubject: "synthetic 104"},
			[]string{`OR (FROM "erin") (FROM "alice@")`, `NOT (SUBJECT "synthetic 104")`},
			[]uint32{106, 105, 103, 102, 101},
		},
		{
			"overlapping sender alternatives",
			bridge.SearchQuery{SenderAny: []string{"alice", "croton.test", "erin"}, Unread: true},
			[]string{`OR (FROM "alice") (OR (FROM "croton.test") (FROM "erin"))`, "UNSEEN"},
			[]uint32{106, 105, 104, 103, 101},
		},
		{
			"overlapping subject alternatives beside sender alternatives",
			bridge.SearchQuery{SenderAny: []string{"erin", "alice@"}, SubjectAny: []string{"thetic 101", "synthetic 10", "absent"}, ExcludeSubject: "synthetic 104", Unread: true},
			[]string{`OR (FROM "erin") (FROM "alice@")`, `OR (SUBJECT "thetic 101") (OR (SUBJECT "synthetic 10") (SUBJECT "absent"))`, `NOT (SUBJECT "synthetic 104")`, "UNSEEN"},
			[]uint32{106, 105, 103, 101},
		},
		{
			"excluded sender beside sender alternatives and an excluded subject",
			bridge.SearchQuery{SenderAny: []string{"erin", "alice@"}, ExcludeSubject: "synthetic 104", ExcludeSender: "alice@"},
			[]string{`OR (FROM "erin") (FROM "alice@")`, `NOT (SUBJECT "synthetic 104")`, `NOT (FROM "alice@")`},
			[]uint32{103},
		},
	} {
		before := len(server.Commands())
		tc.query.Mailbox = "INBOX"
		page, err := adapter.SearchMailPage(context.Background(), tc.query)
		if err != nil {
			t.Fatalf("%s: SearchMailPage: %v", tc.name, err)
		}
		var got []uint32
		for _, message := range page.Messages {
			got = append(got, message.UID)
		}
		if !slices.Equal(got, tc.want) || page.Truncated {
			t.Fatalf("%s: UIDs %v, truncated %v; want %v", tc.name, got, page.Truncated, tc.want)
		}

		var search string
		for _, command := range server.Commands()[before:] {
			if strings.Contains(strings.ToUpper(command.Raw), "UID SEARCH") {
				search = command.Raw
			}
		}
		for _, criterion := range tc.criteria {
			if !strings.Contains(search, criterion) {
				t.Fatalf("%s: UID SEARCH %q lacks %s", tc.name, search, criterion)
			}
		}
	}

	// The adapter refuses an exclusion over 255 bytes itself.
	if _, err := adapter.SearchMailPage(context.Background(), bridge.SearchQuery{Mailbox: "INBOX", ExcludeSender: strings.Repeat("s", 256)}); bridge.CodeOf(err) != bridge.CodeBoundsExceeded {
		t.Fatalf("SearchMailPage with a 256-byte ExcludeSender = %v", err)
	}

	// The adapter holds Participant to 1024 bytes itself, before any command.
	t.Run("ParticipantInput", func(t *testing.T) {
		if _, err := adapter.SearchMailPage(context.Background(), bridge.SearchQuery{Mailbox: "INBOX", Participant: strings.Repeat("s", 1024)}); err != nil {
			t.Fatalf("SearchMailPage with a 1024-byte Participant = %v", err)
		}
		before := len(server.Commands())
		if _, err := adapter.SearchMailPage(context.Background(), bridge.SearchQuery{Mailbox: "INBOX", Participant: strings.Repeat("s", 1025)}); bridge.CodeOf(err) != bridge.CodeBoundsExceeded {
			t.Fatalf("SearchMailPage with a 1025-byte Participant = %v", err)
		}
		if commands := server.Commands()[before:]; len(commands) != 0 {
			t.Fatalf("a 1025-byte Participant reached the wire: %+v", commands)
		}
	})
}
