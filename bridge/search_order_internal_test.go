package bridge

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/kokovial/croton-mcp/internal/testkit"
)

// orderedSearchSession answers each UID window from a fixed membership in
// ascending or shuffled wire order and replies to metadata FETCH in reverse
// request order, recording every searched window, its reply budget and every
// fetched UID.
type orderedSearchSession struct {
	boundedSearchSession
	members   []uint32
	ascending bool

	windows []uidWindow
	budgets []int
	fetched [][]uint32
}

func newOrderedSearchAdapter(snapshot mailboxSnapshot, members []uint32, budget int) (*Adapter, *orderedSearchSession) {
	session := &orderedSearchSession{members: members}
	session.snapshot = snapshot
	adapter := newBoundedSearchAdapter(session, defaultMaxOutputBytes)
	adapter.config.Bounds.MaxSearchResults = budget

	return adapter, session
}

func (session *orderedSearchSession) UIDSearchWindow(_ context.Context, query SearchQuery, window uidWindow, _ int) ([]uint32, error) {
	session.windows = append(session.windows, window)
	session.budgets = append(session.budgets, query.replyBudget)

	uids := make([]uint32, 0)
	for _, uid := range session.members {
		if uid >= window.Start && uid <= window.End {
			uids = append(uids, uid)
		}
	}
	if !session.ascending {
		random := rand.New(rand.NewSource(int64(window.End)))
		random.Shuffle(len(uids), func(i, j int) { uids[i], uids[j] = uids[j], uids[i] })
	}
	return uids, nil
}

func (session *orderedSearchSession) UIDFetchMetadata(_ context.Context, _ string, uids []uint32, _ int) ([]MessageMetadata, error) {
	session.fetched = append(session.fetched, append([]uint32(nil), uids...))

	metadata := make([]MessageMetadata, 0, len(uids))
	for index := len(uids) - 1; index >= 0; index-- {
		metadata = append(metadata, MessageMetadata{Subject: syntheticOrderSubject(uids[index]), Size: int64(uids[index]), uid: uids[index]})
	}
	return metadata, nil
}

func syntheticOrderSubject(uid uint32) string {
	return fmt.Sprintf("Synthetic order fixture %d", uid)
}

func uidRange(start, end uint32) []uint32 {
	uids := make([]uint32, 0, end-start+1)
	for uid := start; uid <= end; uid++ {
		uids = append(uids, uid)
	}
	return uids
}

// requireDescendingUIDs checks that the page lists want in strictly descending
// order and that every item's opaque ID, public tuple and fetched fields belong
// to its own UID rather than its position.
func requireDescendingUIDs(t *testing.T, adapter *Adapter, page SearchPage, uidValidity uint32, want []uint32) {
	t.Helper()

	if len(page.Messages) != len(want) {
		t.Fatalf("page has %d messages, want %d", len(page.Messages), len(want))
	}
	for index, message := range page.Messages {
		requireBoundIdentity(t, adapter, message, messageIDPayload{Mailbox: "INBOX", UIDValidity: uidValidity, UID: want[index]})
		if message.uid != message.UID {
			t.Fatalf("message %d fetched UID = %d, want %d", index, message.uid, message.UID)
		}
		if message.Subject != syntheticOrderSubject(message.UID) || message.Size != int64(message.UID) {
			t.Fatalf("message %d fields %q/%d belong to another UID than %d", index, message.Subject, message.Size, message.UID)
		}
	}
}

func TestSearchOrderAdapter(t *testing.T) {
	t.Run("dense_window", func(t *testing.T) {
		for _, budget := range []int{1, 50} {
			t.Run(fmt.Sprintf("budget_%d", budget), func(t *testing.T) {
				adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: 101, UIDValidity: 9001}, uidRange(1, 100), budget)

				page, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX"})
				if err != nil {
					t.Fatalf("SearchMailPage: %v", err)
				}

				want := uidRange(uint32(101-budget), 100)
				slices.Reverse(want)
				requireDescendingUIDs(t, adapter, page, 9001, want)
				if !page.Truncated {
					t.Fatal("dense bottom window with omitted matches reported truncated=false")
				}
				if len(session.windows) != 1 || len(session.fetched) != 1 || !slices.Equal(session.fetched[0], want) {
					t.Fatalf("windows = %#v fetched = %v, want one window fetching only %v", session.windows, session.fetched, want)
				}
			})
		}
	})

	t.Run("search_fetch_order", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			ascending bool
		}{
			{name: "ascending", ascending: true},
			{name: "shuffled", ascending: false},
		} {
			t.Run(test.name, func(t *testing.T) {
				members := []uint32{3, 7, 40, 9249, 9250, 9251, 19950, 19999, 20000}
				adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: 20001, UIDValidity: 7007}, members, 20)
				session.ascending = test.ascending

				page, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX"})
				if err != nil {
					t.Fatalf("SearchMailPage: %v", err)
				}

				requireDescendingUIDs(t, adapter, page, 7007, []uint32{20000, 19999, 19950, 9251, 9250, 9249, 40, 7, 3})
				if page.Truncated {
					t.Fatal("complete two-window traversal reported truncated=true")
				}
				if len(session.windows) != 2 || len(session.fetched) != 2 {
					t.Fatalf("windows = %#v fetched = %v, want two windows and two FETCHes", session.windows, session.fetched)
				}
			})
		}
	})

	t.Run("bounds_and_completion", func(t *testing.T) {
		// One match at the top of each of ten six-digit windows, above an
		// unmatched range that keeps every one of them six digits.
		width := searchWidth(999999, maxWideSearchResponseBytes)
		sparse := make([]uint32, 0, 10)
		for uid := 100000 + 10*width; uid > 100000; uid -= width {
			sparse = append([]uint32{uid}, sparse...)
		}

		for _, test := range []struct {
			name          string
			uidNext       uint32
			members       []uint32
			budget        int
			wantCount     int
			wantTruncated bool
			wantSearches  int
		}{
			{name: "empty_membership", uidNext: 101, budget: 50, wantCount: 0, wantTruncated: false, wantSearches: 1},
			{name: "exactly_complete_bottom_window", uidNext: 101, members: uidRange(51, 100), budget: 50, wantCount: 50, wantTruncated: false, wantSearches: 1},
			{name: "omitted_within_bottom_window", uidNext: 101, members: uidRange(50, 100), budget: 50, wantCount: 50, wantTruncated: true, wantSearches: 1},
			{name: "budget_met_with_one_unsearched_uid", uidNext: searchWidth(99999, maxWideSearchResponseBytes) + 2, members: []uint32{2}, budget: 1, wantCount: 1, wantTruncated: true, wantSearches: 1},
			{name: "unsearched_older_range", uidNext: 100000 + 10*width + 1, members: sparse, budget: 250, wantCount: 8, wantTruncated: true, wantSearches: maxSearchWindows},
			{name: "dense_hard_budget", uidNext: 1001, members: uidRange(1, 1000), budget: hardMaxSearchResults, wantCount: hardMaxSearchResults, wantTruncated: true, wantSearches: 3},
		} {
			t.Run(test.name, func(t *testing.T) {
				adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: test.uidNext, UIDValidity: 9001}, test.members, test.budget)

				page, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX"})
				if err != nil {
					t.Fatalf("SearchMailPage: %v", err)
				}

				want := make([]uint32, 0, test.wantCount)
				for index := len(test.members) - 1; index >= 0 && len(want) < test.wantCount; index-- {
					want = append(want, test.members[index])
				}
				requireDescendingUIDs(t, adapter, page, 9001, want)
				if page.Truncated != test.wantTruncated {
					t.Fatalf("truncated = %v, want %v", page.Truncated, test.wantTruncated)
				}
				if len(session.windows) != test.wantSearches || len(session.windows) > maxSearchWindows {
					t.Fatalf("SEARCH windows = %d, want %d (at most %d)", len(session.windows), test.wantSearches, maxSearchWindows)
				}
				fetched := 0
				for _, uids := range session.fetched {
					if len(uids) > 100 {
						t.Fatalf("metadata FETCH named %d UIDs, want at most 100", len(uids))
					}
					fetched += len(uids)
				}
				if fetched != test.wantCount || fetched > test.budget {
					t.Fatalf("fetched %d metadata entries, want %d within budget %d", fetched, test.wantCount, test.budget)
				}
			})
		}

		// The first window below UIDNEXT 20001 spans UIDs 9251 to 20000.
		for _, test := range []struct {
			name    string
			members []uint32
			want    string
		}{
			{name: "uid_above_window", members: []uint32{20000, 20001}, want: CodeBoundsExceeded},
			{name: "uid_below_window", members: []uint32{9250, 20000}, want: CodeBoundsExceeded},
			{name: "duplicate_uid", members: []uint32{9251, 20000, 9251}, want: CodeIMAPProtocol},
			{name: "zero_uid", members: []uint32{0, 20000}, want: CodeIMAPProtocol},
		} {
			t.Run(test.name, func(t *testing.T) {
				session := &boundedSearchSession{snapshot: mailboxSnapshot{UIDNext: 20001, UIDValidity: 9001}, uids: test.members}
				adapter := newBoundedSearchAdapter(session, defaultMaxOutputBytes)

				page, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX"})
				if CodeOf(err) != test.want {
					t.Fatalf("SearchMailPage error = %v, want %q", err, test.want)
				}
				if page.Messages != nil || page.Truncated {
					t.Fatalf("refusal returned partial page %#v", page)
				}
			})
		}
	})
}

func TestSearchWindows(t *testing.T) {
	// walk follows cursors from query to exhaustion over a few matches spread
	// below UIDNEXT 7542 and requires each once, newest first.
	walk := func(t *testing.T, query SearchQuery) (*orderedSearchSession, int) {
		t.Helper()
		members := []uint32{1, 19, 20, 787, 2630, 2645, 2646, 5000, 7541}
		adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: 7542, UIDValidity: 9001}, members, 50)

		var all SearchPage
		pages := 0
		for ; pages == 0 || query.Cursor != ""; pages++ {
			page, err := adapter.SearchMailPage(context.Background(), query)
			if err != nil {
				t.Fatalf("SearchMailPage page %d: %v", pages, err)
			}
			all.Messages = append(all.Messages, page.Messages...)
			query.Cursor = page.NextCursor
		}

		want := slices.Clone(members)
		slices.Reverse(want)
		requireDescendingUIDs(t, adapter, all, 9001, want)
		return session, pages
	}

	t.Run("Sparse", func(t *testing.T) {
		session, pages := walk(t, SearchQuery{Mailbox: "INBOX"})
		if pages != 1 || !slices.Equal(session.windows, []uidWindow{{Start: 1, End: 7541}}) {
			t.Fatalf("walk searched %+v over %d pages, want UIDs 1 to 7541 once on one page", session.windows, pages)
		}
	})

	t.Run("BodyText", func(t *testing.T) {
		session, pages := walk(t, SearchQuery{Mailbox: "INBOX", Text: "invoice"})
		want := []uidWindow{
			{6930, 7541}, {6318, 6929}, {5706, 6317}, {5094, 5705}, {4482, 5093}, {3870, 4481}, {3258, 3869},
			{2646, 3257}, {2034, 2645}, {1422, 2033}, {810, 1421}, {45, 809}, {1, 44},
		}
		if pages != 2 || !slices.Equal(session.windows, want) {
			t.Fatalf("walk searched %+v over %d pages, want %+v over 2", session.windows, pages, want)
		}
		if slices.ContainsFunc(session.budgets, func(budget int) bool { return budget != 4096 }) {
			t.Fatalf("reply budgets = %v, want 4096 bytes each", session.budgets)
		}
	})

	t.Run("ReplyFits", func(t *testing.T) {
		ends := []uint32{4294967294}
		for power := uint32(10); ; power *= 10 {
			ends = append(ends, power-1, power)
			if power == 1000000000 {
				break
			}
		}
		for _, test := range []struct {
			name   string
			query  SearchQuery
			budget int
			// A window ending at wideEnd spans more than wide UIDs.
			wideEnd uint32
			wide    int
		}{
			{name: "headers", query: SearchQuery{Mailbox: "INBOX"}, budget: 65536, wideEnd: 99999, wide: 10000},
			{name: "text", query: SearchQuery{Mailbox: "INBOX", Text: "invoice"}, budget: 4096, wideEnd: 9999, wide: 600},
			{name: "narrow", query: SearchQuery{Mailbox: "INBOX", NarrowWindows: true}, budget: 4096, wideEnd: 9999, wide: 600},
		} {
			t.Run(test.name, func(t *testing.T) {
				for _, end := range ends {
					lowest := uint32(1)
					if end > 40000 {
						lowest = end - 40000
					}
					adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: end + 1, UIDValidity: 9001}, uidRange(lowest, end), 1)
					session.ascending = true
					if _, err := adapter.SearchMailPage(context.Background(), test.query); err != nil {
						t.Fatalf("SearchMailPage below UIDNEXT %d: %v", end+1, err)
					}

					window := session.windows[0]
					if window.End != end || session.budgets[0] != test.budget {
						t.Fatalf("first window = %+v with a %d-byte budget, want End %d with %d", window, session.budgets[0], end, test.budget)
					}
					var line strings.Builder
					line.WriteString("* SEARCH")
					listed := 0
					for _, uid := range session.members {
						if uid >= window.Start && uid <= window.End {
							fmt.Fprintf(&line, " %d", uid)
							listed++
						}
					}
					line.WriteString("\r\n")
					if listed != window.width() {
						t.Fatalf("window %+v lists %d of its %d UIDs", window, listed, window.width())
					}
					if free := test.budget - line.Len(); free < 1024 {
						t.Fatalf("a full reply for %+v leaves %d of %d bytes free, want at least 1024", window, free, test.budget)
					}
					if end == test.wideEnd && window.width() <= test.wide {
						t.Fatalf("window %+v spans %d UIDs, want more than %d", window, window.width(), test.wide)
					}

					// A lone UID 1 leaves the rest of the folder one gap.
					adapter, session = newOrderedSearchAdapter(mailboxSnapshot{UIDNext: end + 1, UIDValidity: 9001}, []uint32{1}, 1)
					if _, err := adapter.SearchMailPage(context.Background(), test.query); err != nil {
						t.Fatalf("SearchMailPage over a gap below UIDNEXT %d: %v", end+1, err)
					}
					for _, window := range session.windows {
						if window.width() > 33000 {
							t.Fatalf("window %+v spans %d UIDs, want at most 33000", window, window.width())
						}
					}
				}
			})
		}
	})
}

// sentListedSession lists one \Sent mailbox, which the scripted fake server
// cannot.
type sentListedSession struct{ bridgeSession }

func (sentListedSession) ListMailboxes(context.Context, int) ([]listedMailbox, error) {
	return []listedMailbox{{Name: "Sent", Delimiter: '/', Attributes: []string{`\Sent`}}}, nil
}

// TestAdapterRejectsOversizedSearchResponseBudget answers every SEARCH with
// one reply above 4096 bytes. A search page without body text accepts it; one
// with it, arrivals, the sent check, thread links and an exact-size search
// refuse it.
func TestAdapterRejectsOversizedSearchResponseBudget(t *testing.T) {
	ctx := context.Background()
	server, err := testkit.Start(testkit.Options{
		Mode:     testkit.ImplicitTLS,
		Scenario: testkit.Scenario{SearchResponse: "* OK " + strings.Repeat("X", 4<<10) + "\r\n* SEARCH 101"},
	})
	if err != nil {
		t.Fatalf("start fake server: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	adapter, err := NewAdapter(readPoolConfig(t, server, BoundsPatch{}))
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	adapter.factory = func(ctx context.Context, worker *bridgeWorker) (bridgeSession, error) {
		session, err := adapter.openSession(ctx, worker)
		if err != nil {
			return nil, err
		}
		return sentListedSession{session}, nil
	}

	page, err := adapter.SearchMailPage(ctx, SearchQuery{Mailbox: "INBOX"})
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("SearchMailPage = %#v, %v, want one result", page, err)
	}

	for _, test := range []struct {
		name string
		run  func() error
	}{
		{name: "body text", run: func() error {
			_, err := adapter.SearchMailPage(ctx, SearchQuery{Mailbox: "INBOX", Text: "synthetic"})
			return err
		}},
		{name: "arrivals", run: func() error {
			cursor, err := adapter.sealPayload([]byte(inboxArrivalsDomain), messageIDPayload{Mailbox: "INBOX", UIDValidity: 9001, UID: 101})
			if err != nil {
				t.Fatal(err)
			}
			_, err = adapter.InboxArrivals(ctx, cursor, 10)
			return err
		}},
		{name: "sent check", run: func() error {
			_, err := adapter.CheckSentMessage(ctx, weeklyCheck)
			return err
		}},
		{name: "thread links", run: func() error {
			_, err := adapter.SearchThreadLinks(ctx, ThreadLinkQuery{Mailbox: "INBOX", Seeds: []string{"<root@croton.test>"}, SameLoginAs: page.Messages[0].ID, Limit: 10})
			return err
		}},
		{name: "exact size", run: func() error {
			return adapter.execute(ctx, "exact_size", func(ctx context.Context, worker *bridgeWorker) error {
				if _, err := worker.session.Examine(ctx, "INBOX"); err != nil {
					return err
				}
				_, _, err := worker.session.UIDSearchSize(ctx, 100, 10)
				return err
			})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			mark := len(server.Commands())
			if err := test.run(); CodeOf(err) != CodeBoundsExceeded {
				t.Fatalf("error = %v, want %q", err, CodeBoundsExceeded)
			}
			if searches := verbsSince(server, mark)["UID SEARCH"]; searches != 1 {
				t.Fatalf("sent %d UID SEARCH commands, want 1", searches)
			}
		})
	}
}
