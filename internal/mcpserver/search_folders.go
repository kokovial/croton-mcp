package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
)

const (
	searchFoldersTool = "search_folders"

	maxSearchFolders         = 5
	maxFolderSearchLimit     = 50
	defaultFolderSearchLimit = 10
)

// defaultFolderSearchCap caps each folder search_folders searches, from its
// first lease, inside the call's one read deadline.
const defaultFolderSearchCap = 4 * time.Second

// defaultFoldersDeadline is the one read deadline of a search_folders call
// whose transport sets none, as stdio does not.
const defaultFoldersDeadline = 10 * time.Second

// folderSearchResult is one requested folder's row, by its requested name.
// Only a searched row carries results and its own truncated, nextCursor and
// attachmentNamesIncomplete, as search_mail returns them. An unavailable,
// skipped, timed_out or bounds_exceeded row returns the cursor it was given
// as nextCursor, unchanged.
type folderSearchResult struct {
	Mailbox string `json:"mailbox"`
	Status  string `json:"status"`
	searchMailResult
}

// searchFoldersResult keeps one row per requested folder, in request order.
// Incomplete is set when any row was not searched.
type searchFoldersResult struct {
	Folders    []folderSearchResult `json:"folders"`
	Incomplete bool                 `json:"incomplete"`
}

// folderCountResult is one requested folder's countsOnly row. PageCount is how
// many results a searched row's page holds, zero included, and is absent from
// any other row, which was not counted.
type folderCountResult struct {
	Mailbox                   string `json:"mailbox"`
	Status                    string `json:"status"`
	PageCount                 *int   `json:"pageCount,omitempty"`
	Truncated                 bool   `json:"truncated,omitempty"`
	NextCursor                string `json:"nextCursor,omitempty"`
	AttachmentNamesIncomplete bool   `json:"attachmentNamesIncomplete,omitempty"`
}

// folderCountsResult is the countsOnly result. It counts all of each adapter
// page and has nothing for output shrinking to drop, so every Truncated and
// NextCursor is the page's own.
type folderCountsResult struct {
	Folders    []folderCountResult `json:"folders"`
	Incomplete bool                `json:"incomplete"`
}

// searchFoldersToolDefinition is search_folders on both transports, a read
// over a Bridge adapter only.
func searchFoldersToolDefinition() toolDefinition {
	cursor := itoa(maxMessageIDArgumentBytes)
	return toolDefinition{
		name:        searchFoldersTool,
		description: "Search 1 to 5 named mailboxes, exact names from list_folders, one after another with the search_mail filters, and return one row per mailbox in request order. No other mailbox is searched. toOrCc finds mail addressed or copied to someone, by a term in the sender-supplied To or Cc header. participant finds mail involving someone on either side of a conversation, by a term in the visible From, To or Cc header, and cannot be combined with sender, senderAny, to, cc or toOrCc; it never searches Bcc, so mail where the person was only a Bcc recipient is missed; it is a substring, not an exact address, and senders supply those headers, so a match proves neither identity nor delivery. text compares the encoded message, so an empty result does not prove a word is absent: line wraps and base64 can hide it. To check, search by sender or date without text and pass up to ten result ids to get_messages with findText. Each row has status searched, with up to limitPerFolder results, newest UID first, and its own truncated, nextCursor and attachmentNamesIncomplete as search_mail returns them; unavailable when the mailbox is missing or not selectable; stale_id when its cursor's mailbox generation or login has changed, so start that mailbox again without cursor; timed_out when its time ran out before its page made progress; bounds_exceeded when a result or Bridge answer cannot fit its bounds; or skipped once the call's read deadline ran out. incomplete is set when any row is not searched. To continue, pass each nextCursor back in cursors as {mailbox, cursor} with the same filters; naming only some mailboxes continues those alone. An unavailable, timed_out, bounds_exceeded or skipped row returns the cursor it was given as nextCursor. countsOnly true returns no results, subjects, senders or IDs: each searched row has pageCount, how many results its page holds, zero included, in place of results, and any other row has neither. pageCount covers only this page of that mailbox: truncated true means more matches may remain uncounted, so it is not a total. A row without pageCount was not counted, not empty. attachmentNamesIncomplete means a match may be missing from the count. One message can count in several mailboxes, so do not add the counts up. nextCursor moves past the counted messages; keep the cursor you passed if their details may be wanted later. To see them, repeat the call without countsOnly and with that original cursor, or with none for a first page. A login change, a lost grant, cancellation or a Bridge failure fails the whole call.",
		schema: objectSchema(searchFilterSchemas(map[string]json.RawMessage{
			"mailboxes":      mailboxListSchema(maxSearchFolders),
			"limitPerFolder": integerSchema(1, maxFolderSearchLimit),
			"cursors": json.RawMessage(`{"type":"array","minItems":1,"maxItems":` + itoa(maxSearchFolders) + `,"items":{"type":"object","additionalProperties":false,"required":["mailbox","cursor"],"properties":{` +
				`"mailbox":` + string(stringSchema(maxMailboxArgumentBytes)) + `,"cursor":{"type":"string","minLength":1,"maxLength":` + cursor + `,"x-maxBytes":` + cursor + `}}}}`),
			"countsOnly": booleanSchema(),
		}), []string{"mailboxes"}),
		run: runSearchFolders,
	}
}

// runSearchFolders searches each named folder with one SearchMailPage under
// its own time cap, from its first lease, inside the call's one read
// deadline, all under the login of the first search. Every name, filter and
// cursor is checked before any IMAP. A missing folder, a stale cursor, a
// search that timed out before any result or one past its bounds fails its
// row alone; the call's read deadline or budget running out skips every
// later row. The caller's cancellation, a login changed or a grant lost
// before the call returns and any other failure fail the call.
func runSearchFolders(ctx context.Context, deps Options, arguments json.RawMessage) (any, string) {
	var input struct {
		Mailboxes []string `json:"mailboxes"`
		searchFilterArguments
		LimitPerFolder *int              `json:"limitPerFolder"`
		Cursors        []json.RawMessage `json:"cursors"`
		CountsOnly     bool              `json:"countsOnly"`
	}
	if !decodeArguments(arguments, &input) || !exactFields(arguments, append([]string{"mailboxes", "limitPerFolder", "cursors", "countsOnly"}, searchFilterFields...)...) ||
		!validFolderNames(arguments, input.Mailboxes, maxSearchFolders) {
		return nil, errInvalidArgument
	}
	query, ok := input.query()
	if !ok {
		return nil, errInvalidArgument
	}
	limit, ok := clampLimit(input.LimitPerFolder, defaultFolderSearchLimit, maxFolderSearchLimit)
	if !ok {
		return nil, errInvalidArgument
	}
	cursors, ok := folderCursors(input.Cursors, input.Mailboxes)
	if !ok {
		return nil, errInvalidArgument
	}
	mail, ok := deps.Mail.(*bridge.Adapter)
	if !ok {
		return nil, errUnavailable
	}
	queries := make([]bridge.SearchQuery, 0, len(input.Mailboxes))
	lookup := query.Subject != "" || query.Sender != "" || len(query.SenderAny) > 0 || len(query.SubjectAny) > 0
	for _, mailbox := range input.Mailboxes {
		folder := query
		folder.Mailbox, folder.Cursor, folder.Limit, folder.SkipEmptyMailbox, folder.EndBeforeOverflow = mailbox, cursors[mailbox], limit, true, true
		// Only a sender or subject lookup's first page searches wide
		// windows, so continuations never repeat a dense wide reply.
		folder.NarrowWindows = !lookup || folder.Cursor != ""
		// A forged cursor, or one issued for another mailbox or other
		// filters, is refused before any folder is searched.
		if mail.CheckSearch(folder) != nil {
			return nil, errInvalidArgument
		}
		queries = append(queries, folder)
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cmp.Or(deps.foldersDeadline, defaultFoldersDeadline))
		defer cancel()
	}
	ctx = bridge.WithSelection(ctx)
	// The transport deadline can expire before the context's timer
	// updates Err, so the deadline itself decides a skip.
	deadline, _ := ctx.Deadline()
	timeout := cmp.Or(deps.folderSearchTimeout, defaultFolderSearchCap)
	result := &searchFoldersResult{Folders: make([]folderSearchResult, 0, len(queries))}
	for _, folder := range queries {
		row := folderSearchResult{Mailbox: folder.Mailbox, searchMailResult: searchMailResult{Results: []messageResult{}}}
		if !time.Now().Before(deadline) || bridge.ReadBudgetSpent(ctx) {
			row.Status, row.NextCursor = threadFolderSkipped, folder.Cursor
			result.Folders, result.Incomplete = append(result.Folders, row), true
			continue
		}

		page, err := mail.SearchMailPage(bridge.WithReadCap(ctx, timeout), folder)
		switch code := bridge.CodeOf(err); {
		case err == nil:
			var errCode string
			if row.searchMailResult, errCode = newSearchMailResult(page, limit); errCode != "" {
				return nil, errCode
			}
			for index := range row.Results {
				// A subject the adapter halved to its output bound is
				// marked even without a sender.
				row.Results[index].MetadataTruncated = row.Results[index].MetadataTruncated || page.Messages[index].MetadataTruncated
			}
			row.Status = threadFolderSearched
		case errors.Is(ctx.Err(), context.Canceled):
			return nil, errCanceled
		case code == bridge.CodeMailboxNotFound:
			row.Status, row.NextCursor = threadFolderUnavailable, folder.Cursor
		case code == bridge.CodeStaleMessageID:
			row.Status = errStaleID
		case code == bridge.CodeCommandTimedOut:
			row.Status, row.NextCursor = threadFolderTimedOut, folder.Cursor
		case code == bridge.CodeBoundsExceeded:
			// A result whose identity alone passes the output bound, or a
			// Bridge answer past its bounds, fails this folder alone.
			row.Status, row.NextCursor = errBoundsExceeded, folder.Cursor
		default:
			return nil, mapAdapterError(err)
		}
		result.Incomplete = result.Incomplete || row.Status != threadFolderSearched
		result.Folders = append(result.Folders, row)
	}

	if code := recheckSelection(ctx); code != "" {
		return nil, code
	}
	if input.CountsOnly {
		return countFolders(result), ""
	}
	return result, ""
}

// countFolders keeps each row's place, status and page state and replaces a
// searched row's results with their number.
func countFolders(result *searchFoldersResult) folderCountsResult {
	counts := folderCountsResult{Folders: make([]folderCountResult, 0, len(result.Folders)), Incomplete: result.Incomplete}
	for _, row := range result.Folders {
		count := folderCountResult{Mailbox: row.Mailbox, Status: row.Status, Truncated: row.Truncated, NextCursor: row.NextCursor, AttachmentNamesIncomplete: row.AttachmentNamesIncomplete}
		if row.Status == threadFolderSearched {
			count.PageCount = new(len(row.Results))
		}
		counts.Folders = append(counts.Folders, count)
	}
	return counts
}

// folderCursors maps each requested mailbox to its cursor. Each entry must
// be exactly {mailbox, cursor}, name a requested mailbox exactly and carry a
// cursor of 1 to maxMessageIDArgumentBytes bytes, and no two may name one
// mailbox.
func folderCursors(entries []json.RawMessage, mailboxes []string) (map[string]string, bool) {
	cursors := map[string]string{}
	if entries == nil {
		return cursors, true
	}
	if len(entries) == 0 || len(entries) > len(mailboxes) {
		return nil, false
	}
	for _, raw := range entries {
		var entry struct {
			Mailbox string `json:"mailbox"`
			Cursor  string `json:"cursor"`
		}
		if !decodeArguments(raw, &entry) || !exactFields(raw, "mailbox", "cursor") || !slices.Contains(mailboxes, entry.Mailbox) ||
			entry.Cursor == "" || len(entry.Cursor) > maxMessageIDArgumentBytes {
			return nil, false
		}
		if _, duplicate := cursors[entry.Mailbox]; duplicate {
			return nil, false
		}
		cursors[entry.Mailbox] = entry.Cursor
	}
	return cursors, true
}

// Folder search shrinking keeps every row. It halves the results of the
// folder with the most, keeping at least one, and resumes that folder just
// below its last retained result, so no match is skipped or repeated. Once
// no folder keeps more than one, it halves the longest retained subject,
// marking only that result.
func (result *searchFoldersResult) shrinkForOutput() bool {
	var widest *folderSearchResult
	for index := range result.Folders {
		row := &result.Folders[index]
		if len(row.Results) > 1 && (widest == nil || len(row.Results) > len(widest.Results)) {
			widest = row
		}
	}
	if widest != nil {
		retained := len(widest.Results) / 2
		if retained > len(widest.resume) {
			return false
		}
		widest.Results, widest.Truncated, widest.NextCursor = widest.Results[:retained], true, widest.resume[retained-1]
		return true
	}

	var longest *messageResult
	for index := range result.Folders {
		for item := range result.Folders[index].Results {
			candidate := &result.Folders[index].Results[item]
			if candidate.Subject != "" && (longest == nil || len(candidate.Subject) > len(longest.Subject)) {
				longest = candidate
			}
		}
	}
	if longest == nil {
		return false
	}
	longest.Subject, longest.MetadataTruncated = halveRunes(longest.Subject), true
	return true
}
