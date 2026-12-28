package bridge

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// orderedSearchSession answers each UID window from a fixed membership in
// ascending or shuffled wire order and replies to metadata FETCH in reverse
// request order, recording every searched window and fetched UID.
type orderedSearchSession struct {
	boundedSearchSession
	members   []uint32
	ascending bool

	windows []uidWindow
	fetched [][]uint32
}

func newOrderedSearchAdapter(snapshot mailboxSnapshot, members []uint32, budget int) (*Adapter, *orderedSearchSession) {
	session := &orderedSearchSession{members: members}
	session.snapshot = snapshot
	adapter := newBoundedSearchAdapter(session, defaultMaxOutputBytes)
	adapter.config.Bounds.MaxSearchResults = budget

	return adapter, session
}

func (session *orderedSearchSession) UIDSearchWindow(_ context.Context, _ SearchQuery, window uidWindow, _ int) ([]uint32, error) {
	session.windows = append(session.windows, window)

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
				members := []uint32{3, 7, 40, 588, 589, 610, 1150, 1199, 1200}
				adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: 1201, UIDValidity: 7007}, members, 20)
				session.ascending = test.ascending

				page, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX"})
				if err != nil {
					t.Fatalf("SearchMailPage: %v", err)
				}

				requireDescendingUIDs(t, adapter, page, 7007, []uint32{1200, 1199, 1150, 610, 589, 588, 40, 7, 3})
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
		// One match at the top of each of ten four-digit windows.
		width := searchWidth(9999)
		sparse := make([]uint32, 0, 10)
		for uid := 10 * width; uid > 0; uid -= width {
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
			{name: "budget_met_with_one_unsearched_uid", uidNext: searchWidth(999) + 2, members: []uint32{2}, budget: 1, wantCount: 1, wantTruncated: true, wantSearches: 1},
			{name: "unsearched_older_range", uidNext: 10*width + 1, members: sparse, budget: 250, wantCount: 8, wantTruncated: true, wantSearches: maxSearchWindows},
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
					fetched += len(uids)
				}
				if fetched != test.wantCount || fetched > test.budget {
					t.Fatalf("fetched %d metadata entries, want %d within budget %d", fetched, test.wantCount, test.budget)
				}
			})
		}

		for _, test := range []struct {
			name    string
			members []uint32
			want    string
		}{
			{name: "out_of_window_uid", members: []uint32{100, 101}, want: CodeBoundsExceeded},
			{name: "duplicate_uid", members: []uint32{100, 100}, want: CodeIMAPProtocol},
			{name: "zero_uid", members: []uint32{0, 100}, want: CodeIMAPProtocol},
		} {
			t.Run(test.name, func(t *testing.T) {
				session := &boundedSearchSession{snapshot: mailboxSnapshot{UIDNext: 101, UIDValidity: 9001}, uids: test.members}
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
	t.Run("Sparse", func(t *testing.T) {
		members := []uint32{1, 19, 20, 787, 2630, 2645, 2646, 5000, 7541}
		adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: 7542, UIDValidity: 9001}, members, 50)

		query := SearchQuery{Mailbox: "INBOX"}
		var walk SearchPage
		pages := 0
		for ; pages == 0 || query.Cursor != ""; pages++ {
			page, err := adapter.SearchMailPage(context.Background(), query)
			if err != nil {
				t.Fatalf("SearchMailPage page %d: %v", pages, err)
			}
			walk.Messages = append(walk.Messages, page.Messages...)
			query.Cursor = page.NextCursor
		}

		want := slices.Clone(members)
		slices.Reverse(want)
		requireDescendingUIDs(t, adapter, walk, 9001, want)
		if pages != 2 || len(session.windows) > 13 {
			t.Fatalf("walk sent %d SEARCH commands over %d pages, want at most 13 over 2", len(session.windows), pages)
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
		for _, end := range ends {
			lowest := uint32(1)
			if end > 2000 {
				lowest = end - 2000
			}
			adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: end + 1, UIDValidity: 9001}, uidRange(lowest, end), 1)
			if _, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX"}); err != nil {
				t.Fatalf("SearchMailPage below UIDNEXT %d: %v", end+1, err)
			}

			window := session.windows[0]
			if window.End != end {
				t.Fatalf("first window = %+v, want End %d", window, end)
			}
			var line strings.Builder
			line.WriteString("* SEARCH")
			for _, uid := range uidRange(window.Start, window.End) {
				fmt.Fprintf(&line, " %d", uid)
			}
			line.WriteString("\r\n")
			if free := 4096 - line.Len(); free < 1024 {
				t.Fatalf("a full reply for %+v leaves %d of 4096 bytes free, want at least 1024", window, free)
			}
			if end >= 1000 && end <= 9999 && window.width() <= 600 {
				t.Fatalf("window %+v spans %d UIDs, want more than 600", window, window.width())
			}
		}
	})

	t.Run("Dense", func(t *testing.T) {
		adapter, session := newOrderedSearchAdapter(mailboxSnapshot{UIDNext: 1001, UIDValidity: 9001}, uidRange(1, 1000), hardMaxSearchResults)

		page, err := adapter.SearchMailPage(context.Background(), SearchQuery{Mailbox: "INBOX", Limit: 250})
		if err != nil || !page.Truncated {
			t.Fatalf("SearchMailPage = truncated %v, %v; want a truncated page", page.Truncated, err)
		}

		want := uidRange(751, 1000)
		slices.Reverse(want)
		requireDescendingUIDs(t, adapter, page, 9001, want)
		if len(session.windows) > 3 {
			t.Fatalf("page sent %d SEARCH commands, want at most 3", len(session.windows))
		}
		for _, uids := range session.fetched {
			if len(uids) > 100 {
				t.Fatalf("metadata FETCH named %d UIDs, want at most 100", len(uids))
			}
		}
	})
}
