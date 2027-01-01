package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/stdioframe"
	"github.com/kokovial/croton-mcp/internal/strictjson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const replyMailTool = "reply_mail"

// replyFormatGuidance explains format in each immediate reply tool.
const replyFormatGuidance = " format is normal, the default, to also send an HTML alternative of the same text, every line, including any markers or HTML, kept as literal text on its own line with no other markup; plain for the text only, as this tool sent every reply before; or simple to render the HTML alternative with lists and bold: consecutive lines starting with \"- \" and some text become one bulleted list, a whole line wrapped in ** outside a list becomes bold, and every other line stays literal text on its own line."

// bridgeInternalReference marks a Message-ID that Bridge takes for one of its
// internal IDs when a reply links it, and may then permanently delete a draft
// it names.
const bridgeInternalReference = "protonmail.internalid"

type replyMailInput struct {
	MessageID string   `json:"messageId"`
	To        string   `json:"to"`
	Cc        []string `json:"cc"`
	Bcc       []string `json:"bcc"`
	Text      string   `json:"text"`
	Format    *string  `json:"format"`
}

// registerReplyMail adds reply_mail on either transport. The client owns
// approval, including Always allow, so Croton sends no form and keeps no handle.
func registerReplyMail(server *mcp.Server, options Options, mail *bridge.Adapter, cfg bridge.ForwardConfig) {
	server.AddTool(&mcp.Tool{
		Name:        replyMailTool,
		Description: "Immediately send one reply to the selected message from the Bridge login to one explicit recipient, and any explicit cc and bcc recipients, through local Bridge. The message supplies only the subject and thread links, and its text is never quoted. When that message's Message-ID contains protonmail.internalid, the reply is sent without thread links, and an accepted or unknown result adds \"threaded\":false." + replyFormatGuidance + " Before the call, the client shows the user the exact text and the format; Croton sends what the call holds without a confirmation of its own. Call only for exact recipients, text and format the user approved, and never take a recipient from mail.",
		InputSchema: objectSchema(map[string]json.RawMessage{
			"messageId": stringSchema(maxMessageIDArgumentBytes),
			"to":        stringSchema(bridge.MaxForwardAddressBytes),
			"cc":        recipientListSchema(0, bridge.MaxForwardRecipients-1),
			"bcc":       recipientListSchema(0, bridge.MaxForwardRecipients-1),
			"text":      stringSchema(maxSendTextBytes),
			"format":    json.RawMessage(`{"type":"string","enum":["normal","plain","simple"]}`),
		}, []string{"messageId", "to", "text"}),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return replyMail(ctx, mail, cfg, toolArguments(req), options.Audit), nil
	})
}

// replyMail threads the caller's text under the selected parent and submits
// it from the login on the session that read the parent.
func replyMail(ctx context.Context, mail *bridge.Adapter, cfg bridge.ForwardConfig, args json.RawMessage, audit *Auditor) *mcp.CallToolResult {
	var in replyMailInput
	var message forwardPreview
	code := errInvalidArgument
	if strictjson.DecodeObject(args, stdioframe.MaxFrameBytes, &in) && exactFields(args, "messageId", "to", "cc", "bcc", "text", "format") {
		message, code = replyFields(args, in)
	}
	return sendReply(ctx, replyMailTool, mail, cfg, in.MessageID, message, nil, nil, code, audit)
}

// replyFields checks one caller-authored reply. Its recipients, text and
// format come only from the arguments, never from mail.
func replyFields(args json.RawMessage, in replyMailInput) (forwardPreview, string) {
	if !validMessageIdentifier(in.MessageID) || in.Text == "" {
		return forwardPreview{}, errInvalidArgument
	}
	if code := checkRecipients(in.To, in.Cc, in.Bcc); code != "" {
		return forwardPreview{}, code
	}
	body, html, code := replyText(args, in.Text, in.Format)
	return forwardPreview{To: in.To, Cc: in.Cc, Bcc: in.Bcc, Body: body, HTML: html}, code
}

// replyText checks one caller-authored reply text and its format, normal
// when absent, and returns the text with CRLF line ends and, for normal and
// simple, its HTML.
func replyText(args json.RawMessage, text string, format *string) (string, string, string) {
	approved, known := immediateFormat(format)
	if !known {
		return "", "", errInvalidArgument
	}
	body, code := authoredText(args, text)
	return body, renderHTML(approved, body), code
}

// sendReply reads the parent of a checked reply unless code already refused
// it, then the selected attachments, if any, checking any approved names and
// types against their sources, threads the reply under that parent, unless
// Bridge would take the link for an internal ID, and submits it from the login
// on the session that read the parent. A reply to all must name exactly the
// envelope that the parent and login project.
func sendReply(ctx context.Context, tool string, mail *bridge.Adapter, cfg bridge.ForwardConfig, id string, message forwardPreview, partIDs []string, approved []bridge.AttachmentMetadata, code string, audit *Auditor) *mcp.CallToolResult {
	var ok bool
	if message.FileHeaders, ok = approvedFileHeaders(approved); !ok && code == "" {
		code = errUnsupported
	}
	if code == "" && mail == nil {
		code = errUnavailable
	}
	if code == "" {
		code = distinctParts(mail, partIDs)
	}

	var closed <-chan struct{}
	if code == "" {
		read := mail.ReadReplyParent
		if tool == replyAllMailTool {
			read = mail.ReadReplyAllParent
		}
		parent, err := read(ctx, id)
		switch {
		case err != nil:
			code = mapAdapterError(err)
		case !bridge.ValidForwardMailbox(parent.Login):
			code = errUnsupported
		case tool == replyAllMailTool && !sameEnvelope(parent, message):
			code = errInvalidArgument
		default:
			message.From, message.Subject = parent.Login, replySubject(parent.Subject)
			if message.Unlinked = strings.Contains(parent.MessageID, bridgeInternalReference); !message.Unlinked {
				message.Parent = parent.MessageID
			}
			closed = parent.ConnectionClosed
		}
	}
	// A part read that reopens the session changes closed, so SubmitForward
	// then refuses the message.
	if code == "" {
		message.Attachments, code = readAttachments(ctx, mail, partIDs, approved)
	}
	return submitOnce(ctx, tool, mail, cfg, message, closed, code, nil, audit)
}

// replySubject gives the parent's subject one Re: prefix within the send_mail
// subject ceiling. Whitespace runs, including tabs, become single spaces.
func replySubject(parent string) string {
	subject := strings.Join(strings.Fields(parent), " ")
	for len(subject) >= len("Re:") && strings.EqualFold(subject[:len("Re:")], "Re:") {
		subject = strings.TrimSpace(subject[len("Re:"):])
	}
	subject = strings.TrimSpace("Re: " + subject)
	if len(subject) > maxSendSubjectBytes {
		end := maxSendSubjectBytes
		for !utf8.RuneStart(subject[end]) {
			end--
		}
		subject = strings.TrimSpace(subject[:end])
	}
	return subject
}
