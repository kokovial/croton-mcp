package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/internal/testkit"
)

func arrivalSeed(uid uint32) testkit.MessageSeed {
	return testkit.MessageSeed{UID: uid, Body: fmt.Sprintf("From: Sender <sender@croton.test>\r\nSubject: Arrival %d\r\n\r\nsynthetic\r\n", uid)}
}

func arrivalsInbox(uids ...uint32) testkit.StatefulOptions {
	inbox := testkit.MailboxSeed{Name: "INBOX", UIDValidity: 7001}
	for _, uid := range uids {
		inbox.Messages = append(inbox.Messages, arrivalSeed(uid))
	}
	return testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{inbox}, RefuseEmptyUIDSearch: true}
}

func insertArrival(t *testing.T, server *testkit.Server, uid uint32) uint32 {
	t.Helper()
	if state, _ := server.MailboxSnapshot("INBOX"); uid == 0 {
		uid = state.UIDNext
	}
	inserted, err := server.InsertMessage("INBOX", arrivalSeed(uid))
	if err != nil {
		t.Fatal(err)
	}
	return inserted
}

func arrivalUIDs(page InboxArrivalsPage) []uint32 {
	uids := make([]uint32, 0, len(page.Messages))
	for _, item := range page.Messages {
		uids = append(uids, item.UID)
	}
	return uids
}

func verbsSince(server *testkit.Server, mark int) map[string]int {
	verbs := map[string]int{}
	for _, command := range server.Commands()[mark:] {
		verbs[testkit.ParseTranscriptCommand(command).Verb]++
	}
	return verbs
}

// TestInboxArrivals pins check_inbox_arrivals' Bridge contract: a cursor
// baselines at UIDNEXT, pages new INBOX UIDs once in ascending order through
// at most eight windows per call, wider after an empty one, and resumes only
// under the login, adapter and INBOX generation that issued it.
func TestInboxArrivals(t *testing.T) {
	ctx := context.Background()

	t.Run("Paging", func(t *testing.T) {
		server, adapter := startReadPool(t, BoundsPatch{}, arrivalsInbox(1, 2, 3))
		mark := len(server.Commands())
		baseline, err := adapter.InboxArrivals(ctx, "", 1)
		if err != nil || len(baseline.Messages) != 0 || baseline.Truncated || baseline.NextCursor == "" {
			t.Fatalf("baseline = %+v, %v; want no messages and a cursor", baseline, err)
		}
		unchanged, err := adapter.InboxArrivals(ctx, baseline.NextCursor, 1)
		if err != nil || len(unchanged.Messages) != 0 || unchanged.Truncated || unchanged.NextCursor == "" {
			t.Fatalf("unchanged = %+v, %v; want no messages and a cursor", unchanged, err)
		}
		if searches := verbsSince(server, mark)["UID SEARCH"]; searches != 0 {
			t.Fatalf("baseline and unchanged UIDNEXT sent %d UID SEARCH commands, want 0", searches)
		}

		insertArrival(t, server, 0)
		insertArrival(t, server, 0)
		cursor := unchanged.NextCursor
		var seen []uint32
		for _, want := range []struct {
			uids      []uint32
			truncated bool
		}{{[]uint32{4}, true}, {[]uint32{5}, false}, {[]uint32{}, false}} {
			page, err := adapter.InboxArrivals(ctx, cursor, 1)
			if err != nil || !slices.Equal(arrivalUIDs(page), want.uids) || page.Truncated != want.truncated || page.NextCursor == "" {
				t.Fatalf("page = %v truncated %v, %v; want %v truncated %v", arrivalUIDs(page), page.Truncated, err, want.uids, want.truncated)
			}
			for index, item := range page.Messages {
				payload, err := adapter.decodeMessageID(item.ID)
				if err != nil || payload != (messageIDPayload{Mailbox: "INBOX", UIDValidity: 7001, UID: item.UID}) || item.Subject != fmt.Sprintf("Arrival %d", item.UID) {
					t.Fatalf("arrival %+v has identity %+v, %v", item, payload, err)
				}
				if resumed, ok := adapter.openPayload([]byte(inboxArrivalsDomain), page.Resume[index]); !ok || resumed.UID != item.UID+1 {
					t.Fatalf("resume after UID %d = %+v", item.UID, resumed)
				}
			}
			seen = append(seen, arrivalUIDs(page)...)
			cursor = page.NextCursor
		}
		if !slices.Equal(seen, []uint32{4, 5}) {
			t.Fatalf("observed %v, want 4 then 5 once", seen)
		}

		// An arrival that left INBOX before the call is skipped, and the
		// cursor moves past it, even when INBOX is now empty.
		vanished := insertArrival(t, server, 0)
		if err := server.RemoveMessage("INBOX", vanished); err != nil {
			t.Fatal(err)
		}
		checkpoint := func(page InboxArrivalsPage, want uint32) {
			t.Helper()
			if next, ok := adapter.openPayload([]byte(inboxArrivalsDomain), page.NextCursor); !ok || next.UID != want {
				t.Fatalf("checkpoint = %+v, want UID %d", next, want)
			}
		}
		page, err := adapter.InboxArrivals(ctx, cursor, 1)
		if err != nil || len(page.Messages) != 0 || page.Truncated {
			t.Fatalf("vanished arrival page = %+v, %v", page, err)
		}
		checkpoint(page, 7)
		cursor = page.NextCursor
		for _, uid := range []uint32{1, 2, 3, 4, 5} {
			if err := server.RemoveMessage("INBOX", uid); err != nil {
				t.Fatal(err)
			}
		}
		vanished = insertArrival(t, server, 0)
		if err := server.RemoveMessage("INBOX", vanished); err != nil {
			t.Fatal(err)
		}
		emptied := len(server.Commands())
		if page, err = adapter.InboxArrivals(ctx, cursor, 1); err != nil || len(page.Messages) != 0 || page.Truncated {
			t.Fatalf("empty INBOX page = %+v, %v", page, err)
		}
		checkpoint(page, 8)
		if searches := verbsSince(server, emptied)["UID SEARCH"]; searches != 0 {
			t.Fatalf("empty INBOX sent %d UID SEARCH commands, want 0", searches)
		}
		insertArrival(t, server, 0)
		if page, err = adapter.InboxArrivals(ctx, page.NextCursor, 1); err != nil || !slices.Equal(arrivalUIDs(page), []uint32{8}) {
			t.Fatalf("after vanished arrivals = %v, %v; want only UID 8", arrivalUIDs(page), err)
		}

		for verb := range verbsSince(server, mark) {
			switch verb {
			case "CAPABILITY", "LOGIN", "NOOP", "EXAMINE", "UID SEARCH", "UID FETCH", "LOGOUT":
			default:
				t.Fatalf("arrival checks sent %s", verb)
			}
		}
	})

	t.Run("Windows", func(t *testing.T) {
		// want is one call: its limit, the UIDs it returns, the SEARCH
		// commands it sends and the UID its cursor resumes at.
		type want struct {
			limit    int
			uids     []uint32
			searches int
			next     uint32
		}
		var dense []uint32
		for uid := uint32(250); uid <= 370; uid++ {
			dense = append(dense, uid)
		}
		batches := []want{{1, dense[:1], 2, 251}}
		for batch := range slices.Chunk(dense[1:], 20) {
			batches = append(batches, want{20, batch, 1, batch[len(batch)-1] + 1})
		}
		for _, test := range []struct {
			name     string
			uidNext  uint32
			arrivals []uint32
			pages    []want
		}{
			{"one page", 2, []uint32{1002}, []want{{20, []uint32{1002}, 3, 1003}}},
			{"two pages", 2, []uint32{7550}, []want{{20, nil, 8, 4386}, {20, []uint32{7550}, 7, 7551}}},
			{"dense after empty", 2, dense, batches},
			{"narrow after a match", 2, []uint32{250, 1002}, []want{{20, []uint32{250, 1002}, 4, 1003}}},
			{"matches past 800 UIDs", 2, []uint32{801, 802}, []want{{20, []uint32{801, 802}, 2, 803}}},
			{"highest UIDs", 4294966294, []uint32{4294967294}, []want{{20, []uint32{4294967294}, 5, 4294967295}}},
		} {
			t.Run(test.name, func(t *testing.T) {
				server, adapter := startReadPool(t, BoundsPatch{}, arrivalsInbox(test.uidNext-1))
				page, err := adapter.InboxArrivals(ctx, "", 20)
				if err != nil {
					t.Fatal(err)
				}
				for _, uid := range test.arrivals {
					insertArrival(t, server, uid)
				}
				last := test.arrivals[len(test.arrivals)-1]
				for index, want := range test.pages {
					mark := len(server.Commands())
					page, err = adapter.InboxArrivals(ctx, page.NextCursor, want.limit)
					if err != nil || !slices.Equal(arrivalUIDs(page), want.uids) || page.Truncated != (want.next <= last) {
						t.Fatalf("page %d = %v truncated %v, %v; want %v truncated %v", index, arrivalUIDs(page), page.Truncated, err, want.uids, want.next <= last)
					}
					if searches := verbsSince(server, mark)["UID SEARCH"]; searches != want.searches {
						t.Fatalf("page %d sent %d UID SEARCH commands, want %d", index, searches, want.searches)
					}
					if next, ok := adapter.openPayload([]byte(inboxArrivalsDomain), page.NextCursor); !ok || next.UID != want.next {
						t.Fatalf("page %d resumes at %+v, want UID %d", index, next, want.next)
					}
				}
			})
		}
	})

	t.Run("Bounds", func(t *testing.T) {
		server, adapter := startReadPool(t, BoundsPatch{MaxSearchResults: Int(2)}, arrivalsInbox(1))
		baseline, err := adapter.InboxArrivals(ctx, "", 50)
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			insertArrival(t, server, 0)
		}
		capped, err := adapter.InboxArrivals(ctx, baseline.NextCursor, 50)
		if err != nil || !slices.Equal(arrivalUIDs(capped), []uint32{2, 3}) || !capped.Truncated {
			t.Fatalf("capped page = %v truncated %v, %v; want 2 and 3, truncated", arrivalUIDs(capped), capped.Truncated, err)
		}
		rest, err := adapter.InboxArrivals(ctx, capped.NextCursor, 50)
		if err != nil || !slices.Equal(arrivalUIDs(rest), []uint32{4}) || rest.Truncated {
			t.Fatalf("rest = %v truncated %v, %v; want 4", arrivalUIDs(rest), rest.Truncated, err)
		}

		// A page whose metadata outgrows the output budget ends after the
		// last message that fits.
		encoded, err := json.Marshal(capped.Messages[0])
		if err != nil {
			t.Fatal(err)
		}
		adapter.config.Bounds.MaxOutputBytes = 2 + len(encoded)*3/2
		for range 2 {
			insertArrival(t, server, 0)
		}
		cut, err := adapter.InboxArrivals(ctx, rest.NextCursor, 50)
		if err != nil || !slices.Equal(arrivalUIDs(cut), []uint32{5}) || !cut.Truncated {
			t.Fatalf("output-bound page = %v truncated %v, %v; want 5, truncated", arrivalUIDs(cut), cut.Truncated, err)
		}

		// A first message over the bound keeps its identity with its
		// subject halved to fit, and the cursor moves past it. One whose
		// identity alone exceeds the bound is refused.
		adapter.config.Bounds.MaxOutputBytes = 1024
		small, err := adapter.InboxArrivals(ctx, cut.NextCursor, 50)
		if err != nil || !slices.Equal(arrivalUIDs(small), []uint32{6}) || small.Truncated || small.Messages[0].MetadataTruncated {
			t.Fatalf("small page = %+v, %v; want 6 unclipped", small, err)
		}
		subject := strings.Repeat("s", 5000)
		if _, err := server.InsertMessage("INBOX", testkit.MessageSeed{Body: "From: Sender <sender@croton.test>\r\nSubject: " + subject + "\r\n\r\nsynthetic\r\n"}); err != nil {
			t.Fatal(err)
		}
		clipped, err := adapter.InboxArrivals(ctx, small.NextCursor, 50)
		if err != nil || !slices.Equal(arrivalUIDs(clipped), []uint32{7}) || clipped.Truncated {
			t.Fatalf("clipped page = %v truncated %v, %v; want 7", arrivalUIDs(clipped), clipped.Truncated, err)
		}
		if kept := clipped.Messages[0]; !kept.MetadataTruncated || kept.Subject == "" || len(kept.Subject) >= len(subject) || !strings.HasPrefix(subject, kept.Subject) {
			t.Fatalf("clipped subject of %d bytes, metadataTruncated %v", len(kept.Subject), kept.MetadataTruncated)
		}
		if encoded, err := json.Marshal(clipped.Messages); err != nil || len(encoded) > 1024 {
			t.Fatalf("clipped page of %d bytes, %v; want at most 1024", len(encoded), err)
		}
		if next, ok := adapter.openPayload([]byte(inboxArrivalsDomain), clipped.NextCursor); !ok || next.UID != 8 {
			t.Fatalf("clipped page resumes at %+v, want UID 8", next)
		}
		adapter.config.Bounds.MaxOutputBytes = 64
		insertArrival(t, server, 0)
		if _, err := adapter.InboxArrivals(ctx, clipped.NextCursor, 50); CodeOf(err) != CodeBoundsExceeded {
			t.Fatalf("identity over the bound = %v, want %q", err, CodeBoundsExceeded)
		}
		mark := len(server.Commands())
		for _, limit := range []int{0, hardMaxSearchResults + 1} {
			if _, err := adapter.InboxArrivals(ctx, cut.NextCursor, limit); CodeOf(err) != CodeBoundsExceeded {
				t.Fatalf("limit %d = %v, want %q", limit, err, CodeBoundsExceeded)
			}
		}
		if sent := len(server.Commands()) - mark; sent != 0 {
			t.Fatalf("refused limits sent %d commands", sent)
		}
	})

	// A message over the header bound costs a page no message that 100-UID
	// windows would have returned: it is not fetched past the output budget's
	// cut, whether one widened window holds both or a narrow window after it
	// straddles spans, and it ends the page in a later 800-UID stretch than
	// the first message. In the same stretch it still fails the call, marked
	// by no next UID.
	t.Run("Checkpoint", func(t *testing.T) {
		for _, test := range []struct{ kept, unfit, oversized, next uint32 }{{102, 103, 202, 103}, {650, 801, 802, 651}, {650, 0, 802, 802}, {25, 0, 180, 0}, {1102, 0, 1250, 0}} {
			server, adapter := startReadPool(t, BoundsPatch{MaxHeaderBytes: Int(2 << 10), MaxOutputBytes: Int(1 << 10)}, arrivalsInbox(1))
			baseline, err := adapter.InboxArrivals(ctx, "", 20)
			if err != nil {
				t.Fatal(err)
			}
			insertArrival(t, server, test.kept)
			half := strings.Repeat("s", 600)
			for _, seed := range []testkit.MessageSeed{
				{UID: test.unfit, Body: "From: Sender <sender@croton.test>\r\nSubject: " + half + "\r\n " + half + "\r\n\r\nsynthetic\r\n"},
				{UID: test.oversized, Body: strings.Repeat("X-Filler: "+strings.Repeat("x", 60)+"\r\n", 40) + "\r\nsynthetic\r\n"},
			} {
				if seed.UID == 0 {
					continue
				}
				if _, err := server.InsertMessage("INBOX", seed); err != nil {
					t.Fatal(err)
				}
			}
			insertArrival(t, server, 2002) // Four digits, so a widened window spans 612 UIDs.
			page, err := adapter.InboxArrivals(ctx, baseline.NextCursor, 20)
			if test.next == 0 {
				if CodeOf(err) != CodeBoundsExceeded {
					t.Fatalf("page with UID %d oversized = %v, %v; want %q", test.oversized, arrivalUIDs(page), err, CodeBoundsExceeded)
				}
				continue
			}
			if err != nil || !slices.Equal(arrivalUIDs(page), []uint32{test.kept}) || !page.Truncated {
				t.Fatalf("page = %v truncated %v, %v; want %d, truncated", arrivalUIDs(page), page.Truncated, err, test.kept)
			}
			if next, ok := adapter.openPayload([]byte(inboxArrivalsDomain), page.NextCursor); !ok || next.UID != test.next {
				t.Fatalf("page resumes at %+v, want UID %d", next, test.next)
			}
			if test.next == test.oversized {
				if _, err := adapter.InboxArrivals(ctx, page.NextCursor, 20); CodeOf(err) != CodeBoundsExceeded {
					t.Fatalf("page from the oversized message = %v, want %q", err, CodeBoundsExceeded)
				}
			}
		}
	})

	t.Run("Stale", func(t *testing.T) {
		server, adapter := startReadPool(t, BoundsPatch{}, arrivalsInbox(1))
		switchLogin := useLoginFile(t, adapter)
		baseline, err := adapter.InboxArrivals(ctx, "", 20)
		if err != nil {
			t.Fatal(err)
		}
		insertArrival(t, server, 0)
		payload, _ := adapter.openPayload([]byte(inboxArrivalsDomain), baseline.NextCursor)
		filters, err := searchFilterHash(SearchQuery{})
		if err != nil {
			t.Fatal(err)
		}
		search, _ := adapter.sealPayload(filters, payload)
		messageID, _ := adapter.encodeMessageID(payload)
		modified := []byte(baseline.NextCursor)
		modified[len(modified)/2] ^= 1
		restarted, err := NewAdapter(readPoolConfig(t, server, BoundsPatch{}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = restarted.Close() })

		mark := len(server.Commands())
		for name, refusal := range map[string]func() error{
			"restart":    func() error { _, err := restarted.InboxArrivals(ctx, baseline.NextCursor, 20); return err },
			"modified":   func() error { _, err := adapter.InboxArrivals(ctx, string(modified), 20); return err },
			"search":     func() error { _, err := adapter.InboxArrivals(ctx, search, 20); return err },
			"message ID": func() error { _, err := adapter.InboxArrivals(ctx, messageID, 20); return err },
		} {
			if err := refusal(); CodeOf(err) != CodeStaleMessageID {
				t.Fatalf("%s cursor = %v, want %q", name, err, CodeStaleMessageID)
			}
		}
		if sent := len(server.Commands()) - mark; sent != 0 {
			t.Fatalf("refused cursors sent %d commands", sent)
		}

		// UIDNEXT below the cursor fails rather than baselining again.
		payload.UID = 50
		ahead, err := adapter.sealPayload([]byte(inboxArrivalsDomain), payload)
		if err != nil {
			t.Fatal(err)
		}
		if page, err := adapter.InboxArrivals(ctx, ahead, 20); CodeOf(err) != CodeIMAPProtocol || page.NextCursor != "" {
			t.Fatalf("UIDNEXT regression = %+v, %v; want %q", page, err, CodeIMAPProtocol)
		}

		// The cursor is intact under its own login and generation.
		if page, err := adapter.InboxArrivals(ctx, baseline.NextCursor, 20); err != nil || !slices.Equal(arrivalUIDs(page), []uint32{2}) {
			t.Fatalf("intact cursor = %v, %v; want UID 2", arrivalUIDs(page), err)
		}

		// A fresh session under another login refuses it.
		switchLogin("other-user")
		if _, err := server.InjectFault(testkit.MutationFault{Command: "EXAMINE"}); err != nil {
			t.Fatal(err)
		}
		if _, err := adapter.InboxArrivals(ctx, baseline.NextCursor, 20); CodeOf(err) != CodeStaleMessageID {
			t.Fatalf("other login = %v, want %q", err, CodeStaleMessageID)
		}
		other, err := adapter.InboxArrivals(ctx, "", 20)
		if err != nil {
			t.Fatal(err)
		}

		// So does a new INBOX generation.
		if err := server.ReplaceUIDValidity("INBOX", 7002); err != nil {
			t.Fatal(err)
		}
		if _, err := adapter.InboxArrivals(ctx, other.NextCursor, 20); CodeOf(err) != CodeStaleMessageID {
			t.Fatalf("new generation = %v, want %q", err, CodeStaleMessageID)
		}
	})
}
