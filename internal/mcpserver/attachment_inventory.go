package mcpserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
)

// list_attachments messageIds bounds; messageId selects one message.
const (
	minInventoryMessages = 2
	maxInventoryMessages = 5
)

// attachmentTypeForm matches a whole attachmentType: type/subtype, each 1 to
// 127 bytes, without parameters, whitespace or wildcards.
var attachmentTypeForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]{0,126}/[A-Za-z0-9][A-Za-z0-9!#$&^_.+-]{0,126}$`)

// attachmentInventoryRow is one requested ID's row under the get_messages
// statuses. Only an ok row carries a listing, whose part IDs select that
// message's files alone, and only an error row a code.
type attachmentInventoryRow struct {
	MessageID string                 `json:"messageId"`
	Status    string                 `json:"status"`
	Code      string                 `json:"code,omitempty"`
	Listing   *listAttachmentsResult `json:"listing,omitempty"`
}

type attachmentInventoryResult struct {
	Results   []attachmentInventoryRow `json:"results"`
	Truncated bool                     `json:"truncated"`
}

// entryFilter reports whether a listing keeps an entry.
type entryFilter func(attachmentResult) bool

// selectableEntry keeps the entries with a partId, for selectableOnly.
func selectableEntry(entry attachmentResult) bool { return entry.PartID != "" }

// declaredType keeps the entries whose whole contentType is attachmentType in
// any ASCII case. EqualFold also folds longer non-ASCII text onto ASCII, which
// the length rules out.
func declaredType(attachmentType string) entryFilter {
	return func(entry attachmentResult) bool {
		return len(entry.ContentType) == len(attachmentType) && strings.EqualFold(entry.ContentType, attachmentType)
	}
}

// filteredResult is a listing or inventory under selectableOnly, attachmentType
// or both, in that order. It shrinks as the whole result does, and each filter
// applies only once the result without it fits, so no entry that result loses
// comes back. If the filtered keys alone then take it past the limit, the whole
// result is cut once more.
type filteredResult struct {
	shrinkable
	filters []entryFilter
}

func (result filteredResult) MarshalJSON() ([]byte, error) {
	listed := result.shrinkable
	encoded, err := json.Marshal(listed)
	for _, keep := range result.filters {
		if err != nil || len(encoded) > maxToolResultBytes {
			return encoded, err
		}
		switch whole := listed.(type) {
		case *listAttachmentsResult:
			listed = whole.filter(keep)
		case *attachmentInventoryResult:
			rows := slices.Clone(whole.Results)
			for index := range rows {
				if rows[index].Listing != nil {
					rows[index].Listing = rows[index].Listing.filter(keep)
				}
			}
			listed = &attachmentInventoryResult{Results: rows, Truncated: whole.Truncated}
		default:
			return nil, errors.New("mcpserver: result has no attachment entries")
		}
		encoded, err = json.Marshal(listed)
	}
	return encoded, err
}

// filter copies the listing with only the entries keep reports, marked filtered
// even when that drops none.
func (result *listAttachmentsResult) filter(keep entryFilter) *listAttachmentsResult {
	listing := *result
	listing.Filtered = true
	listing.Attachments = slices.DeleteFunc(slices.Clone(result.Attachments), func(entry attachmentResult) bool { return !keep(entry) })
	return &listing
}

// runAttachmentInventory lists each selected message's attachments, only those
// a nonempty attachmentName matches, one structure read after another, under
// the get_messages time caps, one login and failure rules: a message's stale,
// missing, oversized or timed-out read fails its row alone, the call's read
// deadline or budget running out skips every later row, and any other failure
// fails the call. Any filters then apply in order, as filteredResult does.
func runAttachmentInventory(ctx context.Context, deps Options, identifiers []string, attachmentName string, filters []entryFilter) (any, string) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cmp.Or(deps.messagesDeadline, defaultMessagesDeadline))
		defer cancel()
	}
	// A read cut at the deadline can return before ctx reports it, so the
	// clock, not ctx.Err, says whether the deadline has passed.
	deadline, _ := ctx.Deadline()
	ctx = bridge.WithSelection(ctx)
	timeout := cmp.Or(deps.messageReadTimeout, defaultMessageReadTimeout)
	result := &attachmentInventoryResult{Results: make([]attachmentInventoryRow, 0, len(identifiers))}
	for _, identifier := range identifiers {
		if !time.Now().Before(deadline) || bridge.ReadBudgetSpent(ctx) {
			result.Results = append(result.Results, attachmentInventoryRow{MessageID: identifier, Status: selectedMessageSkipped})
			result.Truncated = true
			continue
		}

		listing, err := listAttachments(bridge.WithReadCap(ctx, timeout), deps, identifier, attachmentName)
		row := attachmentInventoryRow{MessageID: identifier, Status: selectedMessageError}
		var failure *bridge.Error
		switch code := bridge.CodeOf(err); {
		case err == nil && listing == nil:
			return nil, errUnavailable
		case err == nil:
			row.Status, row.Listing = selectedMessageOK, listing
			result.Truncated = result.Truncated || listing.Truncated
		case errors.Is(ctx.Err(), context.Canceled):
			return nil, errCanceled
		case errors.As(err, &failure) && failure.Gone:
			row.Code = errNotFound
		case code == bridge.CodeStaleMessageID || code == bridge.CodeBoundsExceeded || code == bridge.CodeCommandTimedOut:
			row.Code = mapAdapterError(err)
		default:
			return nil, mapAdapterError(err)
		}
		result.Results = append(result.Results, row)
	}

	if code := recheckSelection(ctx); code != "" {
		return nil, code
	}
	if len(filters) > 0 {
		return filteredResult{result, filters}, ""
	}
	return result, ""
}

// recheckSelection returns the code that fails a call whose reads ran under
// ctx's bridge.WithSelection, or none when its rows may still be returned. It
// runs after the last row and sends no Bridge command.
func recheckSelection(ctx context.Context) string {
	// A grant lost after the last lease, even one a skipped row never
	// rechecked, fails the call without the rows read under it.
	if !bridge.ReadAdmitted(ctx) {
		return errAccessDenied
	}
	// The caller can cancel while that check waits. A deadline that passes
	// keeps the rows, the unread ones skipped.
	if errors.Is(ctx.Err(), context.Canceled) {
		return errCanceled
	}
	// Another connection can have logged in as another login since the last
	// lease, which makes every ID and cursor read here stale.
	if !bridge.SelectionCurrent(ctx) {
		return errStaleID
	}
	return ""
}

// Inventory shrinking halves the longest attachment list by whole entries,
// marking that listing's output truncation. Once every list is empty it
// replaces the listing with the longest mailbox name with a bounds_exceeded
// row, so every requested ID keeps its row in order.
func (result *attachmentInventoryResult) shrinkForOutput() bool {
	longest := func(size func(*listAttachmentsResult) int) *attachmentInventoryRow {
		var chosen *attachmentInventoryRow
		for index := range result.Results {
			row := &result.Results[index]
			if row.Listing != nil && size(row.Listing) > 0 && (chosen == nil || size(row.Listing) > size(chosen.Listing)) {
				chosen = row
			}
		}
		return chosen
	}

	result.Truncated = true
	if row := longest(func(listing *listAttachmentsResult) int { return len(listing.Attachments) }); row != nil {
		return row.Listing.shrinkForOutput()
	}
	row := longest(func(listing *listAttachmentsResult) int { return len(listing.Mailbox) })
	if row == nil {
		return false
	}
	*row = attachmentInventoryRow{MessageID: row.MessageID, Status: selectedMessageError, Code: errBoundsExceeded}
	return true
}
