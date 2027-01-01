package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/wevial/croton-mcp/bridge"
)

const (
	checkInboxArrivalsTool = "check_inbox_arrivals"

	maxArrivalsLimit     = 50
	defaultArrivalsLimit = 20
)

type inboxArrivalsResult struct {
	Messages   []messageResult `json:"messages"`
	Truncated  bool            `json:"truncated"`
	NextCursor string          `json:"nextCursor"`

	resume []string
}

// inboxArrivalCountsResult is the countsOnly result. It counts every message
// of the adapter's page and has nothing for output shrinking to drop, so
// Truncated and NextCursor are the adapter's own.
type inboxArrivalCountsResult struct {
	Read       int    `json:"read"`
	Unread     int    `json:"unread"`
	Unknown    int    `json:"unknown"`
	Truncated  bool   `json:"truncated"`
	NextCursor string `json:"nextCursor"`
}

// inboxArrivalsToolDefinition is check_inbox_arrivals on both transports, a
// read over a Bridge adapter only.
func inboxArrivalsToolDefinition() toolDefinition {
	return toolDefinition{
		name:        checkInboxArrivalsTool,
		description: "Check INBOX for messages that took a UID since the last call, on demand; nothing watches in the background. Without cursor it records where INBOX ends now and returns no messages. Pass nextCursor back as cursor to get the messages added since, oldest UID first, with the same metadata search_mail returns; nextCursor is returned even when nothing is new. A move into INBOX, a restore or any other new UID counts too, so this is not proof of delivery, and a message that left INBOX before the call is skipped. When truncated, call again with nextCursor for the rest. excludeRead true drops messages already marked read and keeps those whose readState is unknown; limit still counts the messages examined, so a page can be empty and truncated. A dropped message that nextCursor has moved past does not come back in a later call without excludeRead; when the output limit shortens a page, nextCursor can stop before some dropped messages, and those can still come back. countsOnly true returns no messages, senders, subjects or IDs, only how many messages of this page are read, unread and unknown, with truncated and nextCursor; it cannot be combined with excludeRead true. The counts cover only this page: truncated true means more arrivals may remain uncounted, so they are not a total. nextCursor moves past the counted messages; keep the cursor you passed if their details may be wanted later. A cursor from another login, restart or INBOX generation is refused as stale_id; start again without cursor. Reusing a cursor may repeat messages.",
		schema: objectSchema(map[string]json.RawMessage{
			"cursor":      json.RawMessage(`{"type":"string","minLength":1,"maxLength":` + itoa(maxMessageIDArgumentBytes) + `,"x-maxBytes":` + itoa(maxMessageIDArgumentBytes) + `}`),
			"limit":       integerSchema(1, maxArrivalsLimit),
			"excludeRead": booleanSchema(),
			"countsOnly":  booleanSchema(),
		}, nil),
		run: runCheckInboxArrivals,
	}
}

func runCheckInboxArrivals(ctx context.Context, deps Options, arguments json.RawMessage) (any, string) {
	var input struct {
		Cursor      *string `json:"cursor"`
		Limit       *int    `json:"limit"`
		ExcludeRead bool    `json:"excludeRead"`
		CountsOnly  bool    `json:"countsOnly"`
	}
	// A call may omit its arguments object, which the SDK passes as nil.
	if !decodeArguments(arguments, &input) || len(arguments) > 0 && !exactFields(arguments, "cursor", "limit", "excludeRead", "countsOnly") {
		return nil, errInvalidArgument
	}
	// Filtered counts would show no read mail even when some arrived.
	if input.CountsOnly && input.ExcludeRead {
		return nil, errInvalidArgument
	}
	cursor := ""
	if input.Cursor != nil {
		if *input.Cursor == "" || len(*input.Cursor) > maxMessageIDArgumentBytes {
			return nil, errInvalidArgument
		}
		cursor = *input.Cursor
	}
	limit, ok := clampLimit(input.Limit, defaultArrivalsLimit, maxArrivalsLimit)
	if !ok {
		return nil, errInvalidArgument
	}
	mail, ok := deps.Mail.(*bridge.Adapter)
	if !ok {
		return nil, errUnavailable
	}

	page, err := mail.InboxArrivals(ctx, cursor, limit)
	if err != nil {
		return nil, mapAdapterError(err)
	}
	if input.CountsOnly {
		return countArrivals(page)
	}
	return projectArrivals(page, limit, input.ExcludeRead)
}

// countArrivals counts one adapter page by read state, refusing the whole page
// when any message lacks its read identity.
func countArrivals(page bridge.InboxArrivalsPage) (any, string) {
	counts := inboxArrivalCountsResult{Truncated: page.Truncated, NextCursor: page.NextCursor}
	for _, item := range page.Messages {
		if !validReadIdentity(item) {
			return nil, errUnavailable
		}
		switch item.ReadState {
		case bridge.ReadStateRead:
			counts.Read++
		case bridge.ReadStateUnread:
			counts.Unread++
		default:
			counts.Unknown++
		}
	}
	return counts, ""
}

// projectArrivals maps one adapter page. excludeRead drops only rows known to
// be read, with their resume entries, so NextCursor still passes every
// examined arrival and output shrinking resumes above the last row kept.
func projectArrivals(page bridge.InboxArrivalsPage, limit int, excludeRead bool) (any, string) {
	messages, _, errCode := flatMessageResults(page.Messages, limit)
	if errCode != "" {
		return nil, errCode
	}
	kept := 0
	for index, item := range page.Messages {
		if excludeRead && item.ReadState == bridge.ReadStateRead {
			continue
		}
		messages[kept], page.Resume[kept] = messages[index], page.Resume[index]
		// A subject the adapter halved to its output bound is marked even
		// without a sender.
		messages[kept].MetadataTruncated = messages[kept].MetadataTruncated || item.MetadataTruncated
		kept++
	}

	return &inboxArrivalsResult{Messages: messages[:kept], Truncated: page.Truncated, NextCursor: page.NextCursor, resume: page.Resume[:kept]}, ""
}
