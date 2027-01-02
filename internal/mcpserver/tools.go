package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Input ceilings mirror the bridge layer's authoritative limits. The server
// enforces them itself; the published schemas merely advertise them.
const (
	maxMailboxArgumentBytes   = 512
	maxSearchTermBytes        = 1024
	maxSearchSizeBytes        = math.MaxInt32
	maxAttachmentNameBytes    = 255
	maxAttachmentTypeBytes    = 255
	maxSearchAlternativeBytes = 255
	minSearchAlternatives     = 2
	maxSearchAlternatives     = 4
	maxMessageIDArgumentBytes = 1366
	maxTimestampArgumentBytes = 64

	minCountedFolders     = 2
	maxCountedFolders     = 5
	maxSearchLimit        = 250
	defaultSearchLimit    = 50
	maxThreadMessages     = 20
	defaultThreadMessages = 10
	maxDigestLimit        = 50
	defaultDigestLimit    = 20
	maxDigestSinceHours   = 168
	defaultDigestHours    = 24
	maxDigestSenders      = 10
)

// Stable, secret-free tool error codes.
const (
	errInvalidArgument   = "invalid_argument"
	errSenderNotApproved = "sender_not_approved"
	errNotFound          = "not_found"
	errStaleID           = "stale_id"
	errBoundsExceeded    = "bounds_exceeded"
	errTimedOut          = "timed_out"
	errCanceled          = "canceled"
	errUnavailable       = "unavailable"
	errUnsupported       = "unsupported"
	errHTMLOnly          = "html_only"
	errInternal          = "internal"
	errAccessDenied      = "access_denied"
	errBusy              = "busy"
	errCleanupFailed     = "cleanup_failed"
)

// toolFunc validates raw arguments authoritatively and returns either a
// JSON-marshalable result or a stable error code.
type toolFunc func(ctx context.Context, deps Options, arguments json.RawMessage) (any, string)

type toolDefinition struct {
	name        string
	description string
	schema      json.RawMessage
	run         toolFunc
}

func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			name:        "list_folders",
			description: "List the mailboxes available through the local Proton Mail Bridge. Each entry carries the exact name other tools take, its delimiter and its kind: folder for Folders and every mailbox under it, where moving mail removes it from its old place; label for Labels and every mailbox under it, where labelling keeps mail where it is and labels stack; system for INBOX, Drafts, Sent, Starred, Archive, All Mail, Spam, Trash and any other top-level mailbox. With countsFor, an exact name from that list (only INBOX matches in any case), it returns that one mailbox alone with its totalMessages and unseenCount, read by one STATUS without opening the mailbox; a folder and a label of the same leaf name each keep their own counts. countsForMany instead takes 2 to 5 such names, each a different mailbox, and returns those mailboxes with their counts in request order, or an error and no counts when any one is missing or cannot be read; it cannot be combined with countsFor. The counts are read one after another, not as one snapshot, and one message can be counted under several labels, so do not add them up. nameContains instead returns, without counts, only the mailboxes whose full name contains that text, ignoring case, in listing order; it is a literal substring, not a pattern, and cannot be combined with countsFor or countsForMany. It searches only a complete listing: an empty result means no listed name matched, a listing over the server's bound is a bounds_exceeded error, and truncated true means some matches were left out, so use a longer term.",
			schema: objectSchema(map[string]json.RawMessage{
				"countsFor":     stringSchema(maxMailboxArgumentBytes),
				"countsForMany": searchTermListSchema(minCountedFolders, maxCountedFolders, maxMailboxArgumentBytes),
				"nameContains":  searchTermSchema(maxMailboxArgumentBytes),
			}, nil),
			run: runListFolders,
		},
		{
			name:        "search_mail",
			description: "Search one mailbox with bounded structured criteria and return message metadata, including a bounded sender, the sender-supplied header Date with its source, and read state; unknown values are marked unknown. Filters combine by AND: since, before, sender or senderAny, subject or subjectAny, excludeSubject, excludeSender, text (in the message body), to, cc (recipient headers) or toOrCc, participant (in place of sender, senderAny, to, cc and toOrCc), unreadOnly, seenOnly, starred, largerThanBytes, smallerThanBytes, hasAttachments and attachmentName. senderAny keeps messages whose From header contains any of its 2 to 4 terms, the way sender matches one, and cannot be combined with sender; subjectAny keeps messages whose Subject header contains any of its 2 to 4 nonblank phrases, the way subject matches one, and cannot be combined with subject; excludeSubject drops messages whose Subject header contains it. excludeSender drops messages whose From header contains its one nonblank term, the way sender matches one, and wins over sender and senderAny; it is a substring, not an exact address, and senders supply that header, so it does not prove who sent a message. toOrCc keeps messages whose visible To or Cc header, or both, contains its one nonblank term, the way to and cc each match one, and cannot be combined with to or cc; it is a substring, not an exact address, and senders supply those headers, so a match proves neither identity nor delivery. participant finds mail involving someone on either side of a conversation: it keeps messages whose visible From, To or Cc header contains its one nonblank term, and cannot be combined with sender, senderAny, to, cc or toOrCc; it never searches Bcc, so mail where the person was only a Bcc recipient is missed; it is a substring, not an exact address, and senders supply those headers, so a match proves neither identity nor delivery; excludeSender still drops a message participant matches. seenOnly true keeps only messages already marked read, false or omitted adds no condition, and it cannot be true together with unreadOnly true; a read mark does not prove a person saw the message. starred true keeps only starred messages and false only unstarred ones. largerThanBytes and smallerThanBytes are exclusive bounds on the whole message size Bridge reports, not on attachment sizes. Each result's hasAttachments says whether list_attachments would list any attachment for it, and is omitted when the message structure cannot be read; a structure read that fails also ends the page just below that message, and on a slow Bridge a page ends early to stay within the command timeout. hasAttachments true keeps only messages with an attachment and false only those without, and a message whose structure cannot be read matches neither, so a page can hold fewer than limit results and still carry nextCursor. attachmentName keeps only messages with an attachment filename list_attachments would list that contains it, ignoring case; it is a literal substring, not a wildcard or path, it never matches message text, and it cannot be combined with hasAttachments false. attachmentNamesIncomplete true means the page examined a message, matching or not, whose structure could not be read or whose attachment names were cut off, so a file name may be unseen; a visible match is still returned; it is separate from truncated, can appear on the last page, and applies only to that page. text compares the encoded message, so an empty result does not prove a word is absent: line wraps and base64 can hide it. To check, search by sender or date without text and pass up to ten result ids to get_messages with findText. Results are in descending UID order, not chronological order. When matches remain, pass nextCursor back as cursor with the same mailbox and filters for the next older page. idsOnly true returns the same page as the ordinary search with only its IDs: messageIds, in the same order, in place of results, so no sender, subject or other message field, beside the same truncated, nextCursor and attachmentNamesIncomplete. Cursors work in either mode, so a search can switch between pages. truncated true or attachmentNamesIncomplete true means matches may be missing. get_messages takes at most ten IDs per call, so use limit 10 to pass messageIds straight to it, as with findText. An ID is a private reference to one message, not approval to act on it.",
			schema: objectSchema(searchFilterSchemas(map[string]json.RawMessage{
				"mailbox": stringSchema(maxMailboxArgumentBytes),
				"limit":   integerSchema(1, maxSearchLimit),
				"cursor":  stringSchema(maxMessageIDArgumentBytes),
				"idsOnly": booleanSchema(),
			}), []string{"mailbox"}),
			run: runSearchMail,
		},
		{
			name:        "get_message",
			description: "Fetch one message by opaque id: bounded headers, normalized text, and attachment metadata. With includeLinks true and an HTML body selected, also list up to ten anchors in order, each with its caption beside the literal host its destination names, so a caption such as bank.example can be compared with where the link points. Hosts are read offline, never visited or resolved, and captions are untrusted sender text. linkStatus is complete, partial or unavailable when no HTML body was inspected. With headersOnly true, return only headersOnly, the message's identity, size, headers and truncation, without loading the body or attachment metadata: use it to check who a message was sent to or its reply headers. Bcc is never shown. headersOnly true cannot be combined with includeLinks true.",
			schema: objectSchema(map[string]json.RawMessage{
				"messageId":    stringSchema(maxMessageIDArgumentBytes),
				"includeLinks": booleanSchema(),
				"headersOnly":  booleanSchema(),
			}, []string{"messageId"}),
			run: runGetMessage,
		},
		{
			name:        "get_thread",
			description: "Resolve the local conversation thread around one message using bounded read-only fetches. By default it gathers same-subject messages in the message's own mailbox. With includeSent true or extraFolders it instead gathers only messages linked to it by Message-ID, In-Reply-To or References, never by subject: in its own mailbox, then with includeSent in the mailbox the server marks as Sent, so a reply whose subject changed is found, then in each of extraFolders, 1 to 3 exact mailbox names from list_folders, such as a folder where replies were filed. sentStatus and extraFolderStatuses, in request order, say whether each was searched, skipped, unavailable or timed_out. With includeReadState true, each returned node also carries readState, read, unread or unknown, from its own copy's flags; nothing is marked read. countsOnly true returns no messages, senders, subjects or IDs, only how many messages are read, unread and unknown, with truncated, always present, and sentStatus, extraFolderStatuses and unavailableMembers when they apply; includeReadState is not needed. The counts cover only the messages get_thread would have listed in this call, normally the target too, so they are not conversation totals: unread 0 does not mean the conversation has no unread mail when truncated is true, a folder was not searched or unknown is not 0. Without includeSent or extraFolders, only same-subject messages in the target's own mailbox are counted, some of which may be unrelated. A message stored in several searched folders counts once in each. Counting marks nothing as read. idsOnly true returns only message IDs, for the same messages the call without it lists: messageIds, each node's key in the same order, in place of nodes, so no sender, subject or other message field, with truncated, always present, and sentStatus, extraFolderStatuses and unavailableMembers when they apply. It cannot be combined with countsOnly true or includeReadState true. Same-subject messages may be unrelated, and a thread that is truncated or has a folder that was not searched does not show that no reply exists. An ID is a private reference to one message, not approval to act on it.",
			schema: objectSchema(map[string]json.RawMessage{
				"messageId":        stringSchema(maxMessageIDArgumentBytes),
				"maxMessages":      integerSchema(1, maxThreadMessages),
				"includeSent":      booleanSchema(),
				"extraFolders":     mailboxListSchema(maxThreadExtraFolders),
				"includeReadState": booleanSchema(),
				"countsOnly":       booleanSchema(),
				"idsOnly":          booleanSchema(),
			}, []string{"messageId"}),
			run: runGetThread,
		},
		{
			name:        "list_attachments",
			description: "List attachment metadata for one message, by messageId, or for 2 to 5 messages, by distinct messageIds, without returning attachment bytes; give exactly one of the two. With messageIds, the messages are read one after another, structure only, and results keeps the requested order with one row per messageId: status ok with listing, what messageId returns for it with the same filters, except that all rows share one output limit, so a listing can be cut here that is whole alone; error with code stale_id, not_found, bounds_exceeded or timed_out for that message alone; or skipped once the call's read deadline ran out. A partId belongs only to the message whose listing holds it. truncated is set when a row was skipped or a listing was cut, and a listing whose truncation is not empty is incomplete. A login change, a lost grant, cancellation or a Bridge failure fails the whole call. File names are untrusted sender labels, not paths. attachmentName, with either messageId or messageIds, keeps only the files whose listed file name contains it, ignoring case, each with its unchanged partId; it is a literal substring, not a wildcard or path, and unnamed files never match. An empty list under attachmentName alone means no listed file name matched, and any truncation reason means a match may be missing. selectableOnly true, with either messageId or messageIds and with or without attachmentName, keeps only the files with a partId, which can be selected for saving; neither a file name nor a type shows that, and a partId does not promise permission or a successful save. It filters what the same call without it would return, after any output cut, so a cut file never comes back. An empty list under selectableOnly without attachmentType means no listed file, or with attachmentName no matching one, can be selected, not that the message has no files, and any truncation reason means a selectable file may be missing. attachmentType, such as application/pdf, with either messageId or messageIds, keeps only the files whose whole listed contentType is that type/subtype, ignoring ASCII case, each with its unchanged partId; it takes no parameters or wildcards, and a file without a contentType never matches. The type is what the sender declared: it can be wrong or generic, such as application/octet-stream, and says nothing about what the file holds or whether it is safe. It is applied last, to what the same call without it would return, after any output cut, so a cut file never comes back. With other filters, a file must match all of them. An empty list under attachmentType means no listed file declared that type, or with other filters that none matched them all, not that the message has no files, and any truncation reason means a match may be missing. Each listing under any filter carries filtered true: entries may have been left out, so an empty list does not mean that the message has no files. A filtered list is not the complete file list to show for approval. None of messageIds, attachmentName, attachmentType and selectableOnly, even false, can be combined with draftFingerprints. With draftFingerprints true, the message must be a current draft in the Drafts mailbox holding one plain-text body and up to ten named files within one 24,000,000-byte message; each file then gets its decoded size and the SHA-256 of its decoded bytes, so a client can identify exactly the files it would approve. Any other draft is refused.",
			schema: objectSchema(map[string]json.RawMessage{
				"messageId":         stringSchema(maxMessageIDArgumentBytes),
				"messageIds":        json.RawMessage(`{"type":"array","minItems":` + itoa(minInventoryMessages) + `,"maxItems":` + itoa(maxInventoryMessages) + `,"uniqueItems":true,"items":` + string(searchTermSchema(maxMessageIDArgumentBytes)) + `}`),
				"attachmentName":    searchTermSchema(maxAttachmentNameBytes),
				"selectableOnly":    booleanSchema(),
				"attachmentType":    json.RawMessage(`{"type":"string","minLength":3,"maxLength":` + itoa(maxAttachmentTypeBytes) + `,"x-maxBytes":` + itoa(maxAttachmentTypeBytes) + `,"pattern":"` + attachmentTypeForm.String() + `"}`),
				"draftFingerprints": booleanSchema(),
			}, nil),
			run: runListAttachments,
		},
		{
			name:        "select_digest_candidates",
			description: "Select bounded, metadata-first digest candidates from recent mail in one mailbox, with a bounded sender, the sender-supplied header Date with its source, and read state; unknown values are marked unknown. Candidates are in descending UID order, not chronological order, and may be an incomplete sample; mailbox counters do not count examined matches. excludeSubject drops messages whose Subject header contains its one nonblank term, and excludeSender those whose From header contains its one nonblank term, both before limit applies, so other mail can fill the sample. With both, a message matching either is left out; a message without that header is kept unless the other exclusion matches it. Each term is a substring, not an exact subject or address, and senders supply both headers, so a reworded subject can still appear and a match does not prove who sent a message. totalMessages and unseenCount still cover the whole mailbox, excluded mail included, so they are not the number of matches, and an empty sample does not mean the mailbox has no recent mail. The result does not name or count what was excluded. With senderSummaryOnly true, it makes the same reads but returns no candidates, only how many messages were sampled and up to ten senders ranked by how many of those messages carry exactly that From text; ungrouped counts sampled messages whose sender is missing, blank or cut off. This ranks sender-supplied labels in the sample, not verified people or the whole mailbox.",
			schema: objectSchema(map[string]json.RawMessage{
				"mailbox":           stringSchema(maxMailboxArgumentBytes),
				"sinceHours":        integerSchema(1, maxDigestSinceHours),
				"limit":             integerSchema(1, maxDigestLimit),
				"unreadOnly":        booleanSchema(),
				"senderSummaryOnly": booleanSchema(),
				"excludeSubject":    searchTermSchema(maxSearchAlternativeBytes),
				"excludeSender":     searchTermSchema(maxSearchAlternativeBytes),
			}, []string{"mailbox"}),
			run: runSelectDigestCandidates,
		},
	}
}

// searchFilterSchemas adds the search_mail filters to properties.
func searchFilterSchemas(properties map[string]json.RawMessage) map[string]json.RawMessage {
	maps.Copy(properties, map[string]json.RawMessage{
		"since":            stringSchema(maxTimestampArgumentBytes),
		"before":           stringSchema(maxTimestampArgumentBytes),
		"sender":           stringSchema(maxSearchTermBytes),
		"senderAny":        searchTermListSchema(minSearchAlternatives, maxSearchAlternatives, maxSearchAlternativeBytes),
		"subject":          stringSchema(maxSearchTermBytes),
		"subjectAny":       searchTermListSchema(minSearchAlternatives, maxSearchAlternatives, maxSearchAlternativeBytes),
		"excludeSubject":   searchTermSchema(maxSearchAlternativeBytes),
		"excludeSender":    searchTermSchema(maxSearchAlternativeBytes),
		"text":             searchTermSchema(maxSearchTermBytes),
		"to":               searchTermSchema(maxSearchTermBytes),
		"cc":               searchTermSchema(maxSearchTermBytes),
		"toOrCc":           searchTermSchema(maxSearchTermBytes),
		"participant":      searchTermSchema(maxSearchTermBytes),
		"unreadOnly":       booleanSchema(),
		"seenOnly":         booleanSchema(),
		"starred":          booleanSchema(),
		"largerThanBytes":  integerSchema(1, maxSearchSizeBytes),
		"smallerThanBytes": integerSchema(1, maxSearchSizeBytes),
		"hasAttachments":   booleanSchema(),
		"attachmentName":   searchTermSchema(maxAttachmentNameBytes),
	})
	return properties
}

func registerTools(server *mcp.Server, options Options) {
	server.AddReceivingMiddleware(allowlistMiddleware())

	falseHint := false
	reads := toolDefinitions()
	if _, ok := options.Mail.(*bridge.Adapter); ok {
		reads = append(reads, previewCleanupToolDefinition(), inboxArrivalsToolDefinition(), checkSentToolDefinition(), getMessagesToolDefinition(), searchFoldersToolDefinition())
	}
	for _, definition := range reads {
		server.AddTool(&mcp.Tool{
			Name:        definition.name,
			Description: definition.description,
			InputSchema: definition.schema,
			Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:  true,
				OpenWorldHint: &falseHint,
			},
		}, makeHandler(definition, options))
	}

	// Stdio lists only the writers the owner's groups grant. HTTP registers
	// the Seen and Flagged writers, the folder-only move_mail, the explicitly
	// enabled archive_mail and trash_mail, restore_from_trash, mark_spam,
	// unmark_spam, apply_label, remove_label, create_mailbox, rename_mailbox
	// and delete_mailbox and checks each bearer's grant at dispatch. Both
	// register apply_cleanup only with the plans preview_cleanup issues.
	var definitions []triageTool
	if options.Triage != nil {
		for _, definition := range slices.Concat(seenToolDefinitions(), starToolDefinitions(), moveToolDefinitions(), spamToolDefinitions(), []triageTool{applyLabelToolDefinition(), removeLabelToolDefinition()}, mailboxToolDefinitions()) {
			if options.localWrite(definition.name) {
				definitions = append(definitions, definition)
			}
		}
	} else {
		if options.seen != nil {
			definitions = seenToolDefinitions()
		}
		if options.starrer != nil {
			definitions = append(definitions, starToolDefinitions()...)
		}
		if options.folders != nil {
			definitions = append(definitions, folderMoveToolDefinition())
		}
		if options.archiver != nil {
			definitions = append(definitions, archiveToolDefinition())
		}
		if options.trasher != nil {
			definitions = append(definitions, trashToolDefinition())
		}
		if options.restorer != nil {
			definitions = append(definitions, restoreToolDefinition())
		}
		if options.spammer != nil {
			definitions = append(definitions, spamToolDefinitions()...)
		}
		if options.labeler != nil {
			definitions = append(definitions, applyLabelToolDefinition())
		}
		if options.labelRemover != nil {
			definitions = append(definitions, removeLabelToolDefinition())
		}
		if options.mailboxes != nil {
			definitions = append(definitions, mailboxToolDefinitions()...)
		}
	}
	if options.cleanupPlans != nil {
		definitions = append(definitions, applyCleanupToolDefinition())
	}

	// Annotations describe the tools to clients; they neither prompt for nor
	// prove human approval.
	for _, definition := range definitions {
		destructive := definition.destructive
		server.AddTool(&mcp.Tool{
			Name:        definition.name,
			Description: definition.description,
			InputSchema: definition.schema,
			Annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: &destructive,
				IdempotentHint:  definition.idempotent,
				OpenWorldHint:   &falseHint,
			},
		}, makeHandler(definition.toolDefinition, options))
	}
}

// allowlistMiddleware fails closed: only the negotiation, discovery, and tool
// methods Croton intentionally serves are reachable.
func allowlistMiddleware() mcp.Middleware {
	allowed := map[string]bool{
		"initialize":                true,
		"ping":                      true,
		"server/discover":           true,
		"tools/list":                true,
		"tools/call":                true,
		"notifications/initialized": true,
		"notifications/cancelled":   true,
		"notifications/progress":    true,
	}

	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if !allowed[method] {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not supported"}
			}

			return next(ctx, method, req)
		}
	}
}

// toolArguments returns the raw arguments of a call, nil when it has none.
func toolArguments(request *mcp.CallToolRequest) json.RawMessage {
	if request == nil || request.Params == nil {
		return nil
	}
	return request.Params.Arguments
}

// exactFields reports whether args names only the given keys, spelled
// exactly: encoding/json matches field names case-insensitively.
func exactFields(args json.RawMessage, keys ...string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil {
		return false
	}
	for key := range fields {
		if !slices.Contains(keys, key) {
			return false
		}
	}
	return true
}

func makeHandler(definition toolDefinition, options Options) mcp.ToolHandler {
	return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result, errCode := runTool(ctx, definition, options, toolArguments(request))
		if errCode != "" {
			options.Audit.ToolCall(ctx, definition.name, "error", errCode, false)
			return errorResult(errCode), nil
		}

		encoded, truncated, encodeErr := encodeBounded(result)
		if errors.Is(encodeErr, errOutputExceeded) {
			options.Audit.ToolCall(ctx, definition.name, "error", errBoundsExceeded, false)
			return errorResult(errBoundsExceeded), nil
		}
		if encodeErr != nil {
			options.Audit.ToolCall(ctx, definition.name, "error", errInternal, false)
			return errorResult(errInternal), nil
		}

		options.Audit.ToolCall(ctx, definition.name, "ok", "", truncated)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
		}, nil
	}
}

// runTool isolates tool execution so that a panicking handler can never leak
// stack or state details onto the protocol stream.
func runTool(ctx context.Context, definition toolDefinition, options Options, arguments json.RawMessage) (result any, errCode string) {
	defer func() {
		if recover() != nil {
			result, errCode = nil, errInternal
		}
	}()

	if options.Mail == nil {
		return nil, errUnavailable
	}

	return definition.run(ctx, options, arguments)
}

func errorResult(code string) *mcp.CallToolResult {
	encoded, err := json.Marshal(map[string]any{"error": map[string]string{"code": code}})
	if err != nil {
		encoded = []byte(`{"error":{"code":"internal"}}`)
	}

	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}},
	}
}

func objectSchema(properties map[string]json.RawMessage, required []string) json.RawMessage {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
	}
	if len(properties) > 0 {
		schema["properties"] = properties
	}
	if len(required) > 0 {
		schema["required"] = required
	}

	encoded, err := json.Marshal(schema)
	if err != nil {
		panic("mcpserver: static schema must marshal: " + err.Error())
	}

	return encoded
}

func stringSchema(maxLength int) json.RawMessage {
	maximum := itoa(maxLength)
	return json.RawMessage([]byte(`{"type":"string","maxLength":` + maximum + `,"x-maxBytes":` + maximum + `}`))
}

// searchTermSchema is a search filter that, when given, is 1 to maxBytes
// bytes.
func searchTermSchema(maxBytes int) json.RawMessage {
	maximum := itoa(maxBytes)
	return json.RawMessage([]byte(`{"type":"string","minLength":1,"maxLength":` + maximum + `,"x-maxBytes":` + maximum + `}`))
}

// searchTermListSchema is minItems to maxItems search terms of 1 to maxBytes
// bytes each.
func searchTermListSchema(minItems, maxItems, maxBytes int) json.RawMessage {
	return json.RawMessage(`{"type":"array","minItems":` + itoa(minItems) + `,"maxItems":` + itoa(maxItems) + `,"items":` + string(searchTermSchema(maxBytes)) + `}`)
}

func mailboxListSchema(maxItems int) json.RawMessage {
	maximum := itoa(maxMailboxArgumentBytes)
	return json.RawMessage(`{"type":"array","minItems":1,"maxItems":` + itoa(maxItems) +
		`,"items":{"type":"string","minLength":1,"maxLength":` + maximum + `,"x-maxBytes":` + maximum + `}}`)
}

func integerSchema(minimum, maximum int) json.RawMessage {
	return json.RawMessage([]byte(`{"type":"integer","minimum":` + itoa(minimum) + `,"maximum":` + itoa(maximum) + `}`))
}

func booleanSchema() json.RawMessage {
	return json.RawMessage(`{"type":"boolean"}`)
}

func itoa(value int) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic("mcpserver: static integer must marshal")
	}

	return string(encoded)
}
