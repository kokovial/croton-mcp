package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/wevial/croton-mcp/bridge"
)

const previewCleanupTool = "preview_cleanup"

// previewSummary is the preview_cleanup action that only counts flags. It
// names no write, so it stays out of previewActions, which apply_cleanup
// shares.
const previewSummary = "summary"

// Per-UID preview outcomes, reported in input order.
const (
	previewWouldApply = "would_apply"
	previewNoOp       = "no_op"
	previewNotFound   = "not_found"
)

// previewActions maps each previewable action to whether it would change a
// UID with the observed flags.
var previewActions = map[string]func(bridge.FlagState) bool{
	markReadTool:   func(state bridge.FlagState) bool { return !state.Seen },
	markUnreadTool: func(state bridge.FlagState) bool { return state.Seen },
	starMailTool:   func(state bridge.FlagState) bool { return !state.Flagged },
	unstarMailTool: func(state bridge.FlagState) bool { return state.Flagged },
}

type previewCleanupInput struct {
	triageInput
	Action string `json:"action"`
}

// previewCleanupResult carries planHandle only to a caller that may apply it,
// and only when some UID would change.
type previewCleanupResult struct {
	triageResult
	PlanHandle string `json:"planHandle,omitempty"`
}

// previewSummaryResult counts each present UID once as read or unread and once
// as starred or unstarred, and each missing one only in NotFound.
type previewSummaryResult struct {
	Read      int `json:"read"`
	Unread    int `json:"unread"`
	Starred   int `json:"starred"`
	Unstarred int `json:"unstarred"`
	NotFound  int `json:"notFound"`
}

// previewCleanupToolDefinition is preview_cleanup on both transports. It is a
// read: it takes the same exact payload as the flag writers and reports what
// one of them would change, or only counts the flags, without a write or
// approval. Only a server that registers apply_cleanup issues a plan handle,
// over HTTP only to a paired client that may call it.
func previewCleanupToolDefinition() toolDefinition {
	return toolDefinition{
		name:        previewCleanupTool,
		description: "Preview what one of mark_read, mark_unread, star_mail or unstar_mail would do to the given UIDs of one mailbox generation, without changing mail. Reads only each UID's flags with EXAMINE and reports, in input order, would_apply, no_op or not_found. Where apply_cleanup is listed and some UID would change, it also returns a planHandle for that exact selection. Action summary instead returns only the counts read, unread, starred, unstarred and notFound, never a planHandle, and leaves an earlier one usable. The preview is not approval and a later write may find other flags; approve the exact write separately.",
		schema: objectSchema(map[string]json.RawMessage{
			"mailbox":     stringSchema(maxMailboxArgumentBytes),
			"uidvalidity": json.RawMessage(uidSchema),
			"uids":        triageUIDsSchema(),
			"action":      json.RawMessage(`{"type":"string","enum":["` + markReadTool + `","` + markUnreadTool + `","` + starMailTool + `","` + unstarMailTool + `","` + previewSummary + `"]}`),
		}, []string{"mailbox", "uidvalidity", "uids", "action"}),
		run: runPreviewCleanup,
	}
}

func runPreviewCleanup(ctx context.Context, deps Options, arguments json.RawMessage) (any, string) {
	var input previewCleanupInput
	if !decodeArguments(arguments, &input) || !exactFields(arguments, "mailbox", "uidvalidity", "uids", "action") || !validTriageInput(input.triageInput) {
		return nil, errInvalidArgument
	}
	changes, ok := previewActions[input.Action]
	if !ok && input.Action != previewSummary {
		return nil, errInvalidArgument
	}
	mail, ok := deps.Mail.(*bridge.Adapter)
	if !ok {
		return nil, errUnavailable
	}

	var epoch uint64
	if deps.cleanupPlans != nil {
		epoch = deps.cleanupPlans.observe()
	}
	states, generation, err := mail.ObserveFlags(ctx, input.Mailbox, input.UIDValidity, input.UIDs)
	if err != nil {
		return nil, mapAdapterError(err)
	}

	if input.Action == previewSummary {
		return summarizeFlags(states), ""
	}

	result := previewCleanupResult{triageResult: triageResult{Results: make([]triageResultRow, 0, len(states))}}
	var changed []uint32
	for _, state := range states {
		row := triageResultRow{UID: state.UID, Outcome: previewNoOp}
		switch {
		case !state.Present:
			row.Outcome = previewNotFound
		case changes(state):
			row.Outcome = previewWouldApply
			changed = append(changed, state.UID)
		}
		result.Results = append(result.Results, row)
	}
	if deps.cleanupPlans == nil || len(changed) == 0 {
		return &result, ""
	}
	// Over HTTP, the bearer is checked once the read ends.
	if client, ok := deps.cleanupPlans.client(ctx); ok {
		var code string
		result.PlanHandle, code = deps.cleanupPlans.issue(epoch, client, cleanupPlan{generation: generation, mailbox: input.Mailbox, uidValidity: input.UIDValidity, action: input.Action, uids: changed})
		if code != "" {
			return nil, code
		}
	}

	return &result, ""
}

func summarizeFlags(states []bridge.FlagState) *previewSummaryResult {
	var summary previewSummaryResult
	for _, state := range states {
		if !state.Present {
			summary.NotFound++
			continue
		}
		if state.Seen {
			summary.Read++
		} else {
			summary.Unread++
		}
		if state.Flagged {
			summary.Starred++
		} else {
			summary.Unstarred++
		}
	}
	return &summary
}
