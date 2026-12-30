package bridge

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
)

// inboxArrivalsDomain separates arrival cursor MACs from message-ID and
// search cursor MACs under the same key, so none is accepted as another.
const inboxArrivalsDomain = "inbox-arrivals\x00"

const arrivalsMailbox = "INBOX"

// InboxArrivalsPage is bounded metadata for INBOX messages whose UIDs were
// assigned since a cursor, in ascending UID order. NextCursor is always set:
// it resumes at the first UID not yet checked, which is UIDNEXT once the
// page caught up. Truncated reports a UID range below UIDNEXT left unchecked.
// Resume[i] resumes just above Messages[i], for callers that keep only a
// prefix of Messages.
type InboxArrivalsPage struct {
	Messages   []MessageMetadata
	Truncated  bool
	NextCursor string
	Resume     []string
}

// InboxArrivals reports the INBOX messages that took a UID at or above the
// cursor, which binds INBOX, the login generation, UIDVALIDITY and the next
// unchecked UID. Without a cursor it only records UIDNEXT and returns no
// messages. A delivery, move into INBOX, restore or any other new UID counts,
// so a result is not proof of delivery, and a message that left INBOX before
// the call is not seen; replaying an intact cursor may repeat observations.
// It runs one EXAMINE, then at most maxSearchWindows ascending UID SEARCH
// windows of [cursor, UIDNEXT), each followed by metadata FETCHes of the
// lowest UIDs that fit limit, itself capped by Bounds.MaxSearchResults. A
// window spans searchWindowWidth UIDs, or searchWidth's when the one before it
// on the page was empty. A command that fails, unless canceled, in a later
// stretch of maxSearchWindows*searchWindowWidth UIDs, counted from the cursor,
// than the page's first message ends the page below the UIDs it asked for
// instead of failing the call. No SEARCH is sent when UIDNEXT has not moved or
// INBOX is empty. A cursor this adapter did not issue, or one issued under
// another login or generation, is refused as stale; a UIDNEXT below the cursor
// fails as a protocol error, never as a new baseline.
func (adapter *Adapter) InboxArrivals(ctx context.Context, cursor string, limit int) (InboxArrivalsPage, error) {
	if limit < 1 || limit > hardMaxSearchResults || adapter.config.Bounds.MaxOutputBytes < 2 {
		return InboxArrivalsPage{}, errorCode(CodeBoundsExceeded)
	}
	budget := min(limit, adapter.config.Bounds.MaxSearchResults)

	var from messageIDPayload
	if cursor != "" {
		var ok bool
		from, ok = adapter.openPayload([]byte(inboxArrivalsDomain), cursor)
		if !ok || from.Mailbox != arrivalsMailbox {
			return InboxArrivalsPage{}, errorCode(CodeStaleMessageID)
		}
	}

	var page InboxArrivalsPage
	err := adapter.execute(ctx, "inbox_arrivals", func(operationContext context.Context, worker *bridgeWorker) error {
		session := worker.session
		if cursor != "" && from.Account != worker.account {
			return errorCode(CodeStaleMessageID)
		}
		snapshot, err := session.Examine(operationContext, arrivalsMailbox)
		if err != nil {
			return err
		}
		if cursor != "" && from.UIDValidity != snapshot.UIDValidity {
			return errorCode(CodeStaleMessageID)
		}
		if cursor != "" && snapshot.UIDNext < from.UID {
			return errorCode(CodeIMAPProtocol)
		}

		seal := func(next uint32) (string, error) {
			return adapter.sealPayload([]byte(inboxArrivalsDomain), messageIDPayload{Mailbox: arrivalsMailbox, UIDValidity: snapshot.UIDValidity, UID: next, Account: worker.account})
		}
		next := snapshot.UIDNext
		if cursor != "" && snapshot.Messages > 0 {
			next = from.UID
		}

		messages := make([]MessageMetadata, 0)
		resume := make([]string, 0)
		bytesLeft := adapter.config.Bounds.MaxOutputBytes - 2 // JSON array brackets.
		first, width, ended := next, searchWindowWidth, false
		// endAt reports whether err, from a command on UIDs from uid up, ends
		// the page there. Windows of searchWindowWidth would have ended it
		// within the stretch that holds its first message, so a failure past
		// that keeps the messages, and the next call starts at uid.
		endAt := func(uid uint32, err error) bool {
			const stretch = maxSearchWindows * searchWindowWidth
			if len(messages) == 0 || (uid-first)/stretch == (messages[0].uid-first)/stretch || CodeOf(err) == CodeOperationCanceled {
				return false
			}
			adapter.invalidate(session)
			next, ended = uid, true
			return true
		}
		for windows := 0; next < snapshot.UIDNext && windows < maxSearchWindows && len(messages) < budget && !ended; windows++ {
			end := min(uint64(next)+uint64(width)-1, uint64(snapshot.UIDNext)-1)
			window := uidWindow{Start: next, End: uint32(end)}
			uids, err := session.UIDSearchWindow(operationContext, SearchQuery{}, window, window.width())
			if err != nil && endAt(window.Start, err) {
				break
			}
			if err != nil {
				return err
			}
			found, err := selectHighestUIDs(uids, window, len(uids))
			if err != nil {
				return err
			}
			width = searchWindowWidth
			if len(found) == 0 {
				width = searchWidth(snapshot.UIDNext-1, maxSearchResponseBytes)
			}
			slices.Reverse(found)
			selected := found[:min(len(found), budget-len(messages))]
			next = window.End + 1
			if len(selected) < len(found) {
				next = selected[len(selected)-1] + 1
			}

			// Each FETCH stays within one searchWindowWidth span counted from
			// the page's first UID, however wide the window, so a page the
			// output budget cuts never fetches a later span, and a failed
			// FETCH that ends the page costs it only that span.
			for len(selected) > 0 && !ended {
				count := 1
				for count < len(selected) && (selected[count]-first)/searchWindowWidth == (selected[0]-first)/searchWindowWidth {
					count++
				}
				batch := selected[:count]
				selected = selected[count:]

				metadata, err := session.UIDFetchMetadata(operationContext, arrivalsMailbox, batch, adapter.config.Bounds.MaxHeaderBytes)
				if err != nil && endAt(batch[0], err) {
					break
				}
				if err != nil {
					return err
				}
				if err := validateFetchedMetadataUIDs(batch, metadata); err != nil {
					return err
				}
				sort.Slice(metadata, func(i, j int) bool { return metadata[i].uid < metadata[j].uid })

				for _, item := range metadata {
					payload := messageIDPayload{Mailbox: arrivalsMailbox, UIDValidity: snapshot.UIDValidity, UID: item.uid, Account: worker.account}
					identifier, err := adapter.encodeMessageID(payload)
					if err != nil {
						return err
					}
					item.setIdentity(identifier, payload)

					size, err := encodedSize(item, len(messages) > 0)
					if err != nil {
						return err
					}
					if size > bytesLeft && len(messages) > 0 {
						// The page ends just above the last message that fits.
						next, ended = messages[len(messages)-1].uid+1, true
						break
					}
					// The first message is kept with its subject, then its
					// sender, halved until it fits, so a sender cannot hold the
					// cursor in place.
					for size > bytesLeft {
						switch {
						case item.Subject != "":
							item.Subject, _ = truncateUTF8(item.Subject, len(item.Subject)/2)
						case item.From != "":
							item.From, _ = truncateUTF8(item.From, len(item.From)/2)
						default:
							return errorCode(CodeBoundsExceeded)
						}
						item.MetadataTruncated = true
						if size, err = encodedSize(item, false); err != nil {
							return err
						}
					}
					bytesLeft -= size
					messages = append(messages, item)

					after, err := seal(item.uid + 1)
					if err != nil {
						return err
					}
					resume = append(resume, after)
				}
			}
		}

		page = InboxArrivalsPage{Messages: messages, Truncated: next < snapshot.UIDNext, Resume: resume}
		page.NextCursor, err = seal(next)
		return err
	})
	if err != nil {
		return InboxArrivalsPage{}, err
	}

	return page, nil
}

// encodedSize is item's JSON size, with the comma before it unless it is
// the first.
func encodedSize(item MessageMetadata, comma bool) (int, error) {
	encoded, err := json.Marshal(item)
	if err != nil {
		return 0, errorCode(CodeIMAPProtocol)
	}
	if comma {
		return len(encoded) + 1, nil
	}
	return len(encoded), nil
}
