package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/kokovial/croton-mcp/bridge"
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

// filteredArrivalsResult is the senderContains or subjectContains result, with
// the coverage field of each filter given. It cannot shrink for output:
// dropping a match here would leave NextCursor past it.
type filteredArrivalsResult struct {
	Messages                  []messageResult `json:"messages"`
	Truncated                 bool            `json:"truncated"`
	NextCursor                string          `json:"nextCursor"`
	SenderCoverageIncomplete  *bool           `json:"senderCoverageIncomplete,omitempty"`
	SubjectCoverageIncomplete *bool           `json:"subjectCoverageIncomplete,omitempty"`
}

// inboxArrivalIDsResult is the idsOnly result: the ordinary page, filtered or
// not, with only its IDs.
type inboxArrivalIDsResult struct {
	MessageIDs                []string `json:"messageIds"`
	Truncated                 bool     `json:"truncated"`
	NextCursor                string   `json:"nextCursor"`
	SenderCoverageIncomplete  *bool    `json:"senderCoverageIncomplete,omitempty"`
	SubjectCoverageIncomplete *bool    `json:"subjectCoverageIncomplete,omitempty"`
}

// inboxArrivalsToolDefinition is check_inbox_arrivals on both transports, a
// read over a Bridge adapter only.
func inboxArrivalsToolDefinition() toolDefinition {
	return toolDefinition{
		name:        checkInboxArrivalsTool,
		description: "Check INBOX for messages that took a UID since the last call, on demand; nothing watches in the background. Without cursor it records where INBOX ends now and returns no messages. Pass nextCursor back as cursor to get the messages added since, oldest UID first, with the same metadata search_mail returns; nextCursor is returned even when nothing is new. A move into INBOX, a restore or any other new UID counts too, so this is not proof of delivery, and a message that left INBOX before the call is skipped. When truncated, call again with nextCursor for the rest. excludeRead true drops messages already marked read and keeps those whose readState is unknown; limit still counts the messages examined, so a page can be empty and truncated. A dropped message that nextCursor has moved past does not come back in a later call without excludeRead; when the output limit shortens a page, nextCursor can stop before some dropped messages, and those can still come back. countsOnly true returns no messages, senders, subjects or IDs, only how many messages of this page are read, unread and unknown, with truncated and nextCursor; it cannot be combined with excludeRead true. The counts cover only this page: truncated true means more arrivals may remain uncounted, so they are not a total. nextCursor moves past the counted messages; keep the cursor you passed if their details may be wanted later. senderContains returns only the messages of this page whose displayed from contains that text, ignoring case; it is a literal substring, never matched against subjects, and cannot be combined with countsOnly true. subjectContains does the same with the displayed subject, never matched against from; a subject displayed in encoded form (=?...?=) is compared in that form, so its readable text may not match. With both, a message must match both. limit still counts the messages examined. senderCoverageIncomplete, returned only with senderContains, is true when an examined message has no usable from or has metadataTruncated, so a match may be missing; subjectCoverageIncomplete, returned only with subjectContains, is the same for a missing or blank subject. Each covers every message left after excludeRead and the output limit, whether or not it matches the other filter. An empty page covers only the arrivals it examined: with truncated true, senderCoverageIncomplete true or subjectCoverageIncomplete true, or with excludeRead true leaving out read mail, it does not mean no such message arrived. nextCursor passes unmatched arrivals too, so keep a separate cursor for each sender, subject or other interest. The displayed from and subject are supplied by the sender and can be forged; a match proves neither who wrote nor that the content is genuine. idsOnly true returns only message IDs for the same page: messageIds, in the same order, in place of messages, so no sender, subject or other message field, beside the same truncated, nextCursor and coverage fields; it cannot be combined with countsOnly true. An ID is a private reference to one message, not approval to act on it. A cursor from another login, restart or INBOX generation is refused as stale_id; start again without cursor. Reusing a cursor may repeat messages.",
		schema: objectSchema(map[string]json.RawMessage{
			"cursor":          json.RawMessage(`{"type":"string","minLength":1,"maxLength":` + itoa(maxMessageIDArgumentBytes) + `,"x-maxBytes":` + itoa(maxMessageIDArgumentBytes) + `}`),
			"limit":           integerSchema(1, maxArrivalsLimit),
			"excludeRead":     booleanSchema(),
			"countsOnly":      booleanSchema(),
			"idsOnly":         booleanSchema(),
			"senderContains":  searchTermSchema(maxSearchAlternativeBytes),
			"subjectContains": searchTermSchema(maxSearchAlternativeBytes),
		}, nil),
		run: runCheckInboxArrivals,
	}
}

func runCheckInboxArrivals(ctx context.Context, deps Options, arguments json.RawMessage) (any, string) {
	var input struct {
		Cursor          *string `json:"cursor"`
		Limit           *int    `json:"limit"`
		ExcludeRead     bool    `json:"excludeRead"`
		CountsOnly      bool    `json:"countsOnly"`
		IDsOnly         bool    `json:"idsOnly"`
		SenderContains  *string `json:"senderContains"`
		SubjectContains *string `json:"subjectContains"`
	}
	// A call may omit its arguments object, which the SDK passes as nil.
	if !decodeArguments(arguments, &input) || len(arguments) > 0 && !exactFields(arguments, "cursor", "limit", "excludeRead", "countsOnly", "idsOnly", "senderContains", "subjectContains") {
		return nil, errInvalidArgument
	}
	// Filtered counts would show no read mail even when some arrived, and a
	// count has no IDs.
	if input.CountsOnly && (input.ExcludeRead || input.IDsOnly) {
		return nil, errInvalidArgument
	}
	// Counts cover the whole page, not one sender or subject.
	for _, term := range []*string{input.SenderContains, input.SubjectContains} {
		if term != nil && (input.CountsOnly || strings.TrimSpace(*term) == "" || len(*term) > maxSearchAlternativeBytes || repaired(arguments, *term)) {
			return nil, errInvalidArgument
		}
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
	result, errCode := projectArrivals(page, limit, input.ExcludeRead)
	if errCode != "" || input.SenderContains == nil && input.SubjectContains == nil && !input.IDsOnly {
		return result, errCode
	}
	result, errCode = filterArrivals(result.(*inboxArrivalsResult), input.SenderContains, input.SubjectContains)
	if errCode != "" || !input.IDsOnly {
		return result, errCode
	}
	return arrivalIDs(result.(*filteredArrivalsResult))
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

// filterArrivals keeps the messages whose displayed From contains sender and
// whose displayed subject contains subject, ignoring case; a nil term matches
// every message. The ordinary page is bounded for output first, so NextCursor
// and Truncated are the ones a call without either term returns. Each coverage
// field covers that whole page, whatever the other term matches.
func filterArrivals(page *inboxArrivalsResult, sender, subject *string) (any, string) {
	if _, _, err := encodeBounded(page); err != nil {
		return nil, errBoundsExceeded
	}

	senderIncomplete, subjectIncomplete := false, false
	matches := slices.DeleteFunc(page.Messages, func(message messageResult) bool {
		senderIncomplete = senderIncomplete || message.MetadataTruncated || strings.TrimSpace(message.From) == ""
		subjectIncomplete = subjectIncomplete || message.MetadataTruncated || strings.TrimSpace(message.Subject) == ""
		return sender != nil && !strings.Contains(strings.ToLower(message.From), strings.ToLower(*sender)) ||
			subject != nil && !strings.Contains(strings.ToLower(message.Subject), strings.ToLower(*subject))
	})

	result := &filteredArrivalsResult{Messages: matches, Truncated: page.Truncated, NextCursor: page.NextCursor}
	if sender != nil {
		result.SenderCoverageIncomplete = &senderIncomplete
	}
	if subject != nil {
		result.SubjectCoverageIncomplete = &subjectIncomplete
	}
	return result, ""
}

// arrivalIDs keeps only the IDs of page, which filterArrivals has bounded for
// output. A filtered page that still does not fit is refused, as it is without
// idsOnly.
func arrivalIDs(page *filteredArrivalsResult) (any, string) {
	if _, _, err := encodeBounded(page); err != nil {
		return nil, errBoundsExceeded
	}

	result := inboxArrivalIDsResult{MessageIDs: make([]string, 0, len(page.Messages)), Truncated: page.Truncated, NextCursor: page.NextCursor, SenderCoverageIncomplete: page.SenderCoverageIncomplete, SubjectCoverageIncomplete: page.SubjectCoverageIncomplete}
	for _, message := range page.Messages {
		result.MessageIDs = append(result.MessageIDs, message.ID)
	}
	return result, ""
}
