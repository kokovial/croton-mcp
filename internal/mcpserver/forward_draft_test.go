//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// plainSourceRead is the Bridge transcript of a forwarded single-part plain
// source: EXAMINE, the UID check, BODYSTRUCTURE, the header and one
// BODY.PEEK of the complete "Hello" text.
var plainSourceRead = slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])", "UID FETCH 1 (UID BODY.PEEK[1]<0.6>)"})

// forwardQuote is the quote of a source with text, with LF line ends.
func forwardQuote(text string) string {
	return "---------- Forwarded message ----------\nFrom: " + forwardFrom + "\nDate: " + declaredDate + "\nSubject: Original  subject\n\n" + text
}

const forwardDraftAccepted = `{"event":"tool_call","tool":"create_forward_draft","outcome":"accepted","client_id":"o","client_name":""}` + "\n"

// plainDraftText requires literal to be one plain quoted-printable message
// with exactly the To given, if any, and no Cc, and returns its decoded text.
func plainDraftText(t *testing.T, literal string, to ...string) string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(literal))
	requireForwardSetup(t, err)
	if msg.Header.Get("Content-Type") != "text/plain; charset=UTF-8" || !slices.Equal(msg.Header["To"], to) || len(msg.Header["Cc"]) != 0 || len(msg.Header["Bcc"]) != 0 {
		t.Fatalf("draft header = %v, want To %v", msg.Header, to)
	}
	text, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	requireForwardSetup(t, err)
	return string(text)
}

// requireForwardReceipt requires exactly an accepted outcome, a message ID
// and the count of omitted files, and returns the ID.
func requireForwardReceipt(t *testing.T, result *mcp.CallToolResult, files int) string {
	t.Helper()
	var receipt struct {
		MessageID string `json:"messageId"`
	}
	text := resultText(t, result)
	if err := json.Unmarshal([]byte(text), &receipt); err != nil || result.IsError || receipt.MessageID == "" ||
		text != fmt.Sprintf(`{"outcome":"accepted","messageId":%q,"omissions":{"htmlAlternatives":0,"files":%d,"attachedMessages":0}}`, receipt.MessageID, files) {
		t.Fatalf("result = %s, want accepted with a message ID and %d omitted files", text, files)
	}
	return receipt.MessageID
}

// nestedMessage is the BODYSTRUCTURE of an attached message.
const nestedMessage = `("message" "rfc822" NIL NIL NIL "7bit" 423 (NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL) ("text" "plain" NIL NIL NIL "7bit" 10 1) 5 NIL ("attachment" NIL) NIL NIL)`

// forwardMailbox serves source alone in INBOX beside a localized Drafts
// mailbox and a synthetic SMTP peer, and returns a session that may save drafts
// and submit, audited to audit, and source's ID.
func forwardMailbox(t *testing.T, source string, audit *Auditor) (*testkit.Server, *smtpPeer, *mcp.ClientSession, string) {
	t.Helper()
	server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{UIDPlus: true, MaxAppendBytes: 32 << 10, Mailboxes: []testkit.MailboxSeed{
		{Name: "INBOX", Messages: []testkit.MessageSeed{{Body: source}}},
		{Name: "Entw&APw-rfe", Attributes: []string{`\Drafts`}, UIDValidity: 9100},
	}}})
	requireForwardSetup(t, err)
	t.Cleanup(func() { _ = server.Close() })
	// A draft's From needs a login that is a mailbox.
	config := integrationConfig(t, server, bridge.BoundsPatch{})
	config.IMAP.CredentialCommand = plainForwardFixture(t).config.IMAP.CredentialCommand
	adapter, err := bridge.NewAdapter(config)
	requireForwardSetup(t, err)
	t.Cleanup(func() { _ = adapter.Close() })
	peer := newSMTPPeer(t, "", "")
	forward := NewForwardPreviews(adapter)
	forward.Submission = peer.config
	session := connectTestClient(t, Options{Mail: adapter, Forward: forward, Writes: true, Audit: audit})

	var found wireSearch
	callJSON(t, session, "search_mail", map[string]any{"mailbox": "INBOX"}, &found)
	if len(found.Results) != 1 {
		t.Fatal("expected the one synthetic source")
	}
	return server, peer, session, found.Results[0].ID
}

func TestCreateForwardDraft(t *testing.T) {
	// Two of three files, in reverse order, are saved from the approved
	// alternate to explicit To and Cc mailboxes with the intro and the
	// complete quote, and reopen as a normal draft with those files.
	t.Run("Save", func(t *testing.T) {
		f := draftFixture(t)
		f.useDraftSenders(t, aliasSender)
		payloads := [][]byte{exportPayload(3000), []byte("not selected"), exportPayload(57)}
		encoded := f.setForward(payloads...)
		ids := f.partIDs(t)
		p := newSMTPPeer(t, "", "")
		var audit auditLog
		session := seenClient(t, forwardEndpoint(t, f, p.config, audit.Auditor(), authorizeGroupToken), "organize.test", "2026-07-28")
		requireLabelHints(t, session, createForwardDraftTool, false)

		intro := "Please review é\n--=_BOUNDARY\nTo: trap@sender.test"
		args := map[string]any{"messageId": f.id, "text": intro, "to": []string{forwardTo, uploadTo[0]}, "cc": []string{uploadTo[1]},
			"from": "Alias@EXAMPLE.test", "partIds": []string{ids[2], ids[0]}, "omitUnselected": true}
		requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, args), "accepted", 1, 0)

		// One session reads the source and then only the two selected
		// sections, each by PEEK in the order given, and appends once.
		literal, _ := f.requirePartsAppend(t, slices.Concat(sourceRead, []string{sectionPeek("4", len(encoded[2])), sectionPeek("2", len(encoded[0]))}))
		var seen bool
		f.locked(func() { seen = f.seen })
		if seen {
			t.Fatal("reading the source set \\Seen")
		}

		decoded := decodeAttached(t, requireAlias(t, literal))
		requireDraftTo(t, literal, []string{forwardTo, uploadTo[0]}, uploadTo[1])
		subject, err := new(mime.WordDecoder).DecodeHeader(decoded.header.Get("Subject"))
		requireForwardSetup(t, err)
		if decoded.header.Get("Reply-To") != "" || decoded.header.Get("In-Reply-To") != "" ||
			subject != "Fwd: Original subject" || !strings.HasSuffix(decoded.header.Get("Message-ID"), "@croton.invalid>") {
			t.Fatalf("draft header = %v, want the approved addresses and the source subject", decoded.header)
		}
		if top, _, _ := strings.Cut(literal, "\r\n\r\n"); strings.Contains(top, "trap@") || strings.Contains(top, "source@") {
			t.Fatal("the draft header took an address from mail or text")
		}
		quoted := strings.ReplaceAll(intro+"\n\n"+forwardQuote(strings.ReplaceAll(forwardText, "\r\n", "\n")), "\n", "\r\n")
		if decoded.text != quoted {
			t.Fatalf("text = %q, want %q", decoded.text, quoted)
		}
		if len(decoded.attachments) != 2 || !bytes.Equal(decoded.attachments[0], payloads[2]) || !bytes.Equal(decoded.attachments[1], payloads[0]) {
			t.Fatal("draft files differ from the exact selected bytes in order")
		}
		requireNoHostileNames(t, "the draft's MIME headers", decoded.headers)
		if strings.Contains(literal, "not selected") || strings.Contains(literal, base64.StdEncoding.EncodeToString(payloads[1])) {
			t.Fatal("an unselected attachment was saved")
		}
		if p.connections.Load() != 0 {
			t.Fatal("create_forward_draft reached SMTP")
		}
		if audit.String() != forwardDraftAccepted {
			t.Fatalf("unexpected audit fields: %s", audit.String())
		}

		// The draft holds its own copies: with the source gone, its
		// fingerprints are those of both selected files, in order, under
		// generated names.
		f.serveSavedDraft(t, literal)
		octets := "application/octet-stream"
		requireFingerprints(t, f.client, f.draftID(t, f.client), []string{"attachment-1.bin", "attachment-2.bin"}, []string{octets, octets}, payloads[2], payloads[0])
	})

	// With neither to nor partIds, a plain source is saved unaddressed from
	// the login on stdio and HTTP, with no SMTP settings. Without
	// mail.organize, neither transport reaches Bridge.
	t.Run("Unaddressed", func(t *testing.T) {
		f := draftFixture(t)
		organize := bridge.WriteGroups{bridge.WriteGroupOrganize}
		var audit auditLog
		local := connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true, WriteGroups: &organize, Audit: audit.Auditor()})
		remote := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, audit.Auditor(), authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		for _, session := range []*mcp.ClientSession{local, remote} {
			requireLabelHints(t, session, createForwardDraftTool, false)
			requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id}), "accepted", 0, 0)
			literal, _ := f.requirePartsAppend(t, plainSourceRead)
			requireLoginFrom(t, literal)
			if text := plainDraftText(t, literal); text != strings.ReplaceAll(forwardQuote("Hello"), "\n", "\r\n") {
				t.Fatalf("text = %q, want the complete quote alone", text)
			}
		}
		stdioAccepted := strings.Replace(forwardDraftAccepted, `,"client_id":"o","client_name":""`, "", 1)
		if audit.String() != stdioAccepted+forwardDraftAccepted {
			t.Fatalf("unexpected audit fields: %s", audit.String())
		}

		p := newSMTPPeer(t, "", "")
		args := map[string]any{"messageId": f.id, "to": forwardTo}
		for _, token := range []string{"reader.test", "send.test"} {
			denied := seenClient(t, forwardEndpoint(t, f, p.config, nil, authorizeGroupToken), token, "2026-07-28")
			requireToolError(t, callTool(t, denied, createForwardDraftTool, args), errAccessDenied)
		}
		send := bridge.WriteGroups{bridge.WriteGroupSend}
		sendStore := NewForwardPreviews(f.store.adapter)
		sendStore.Submission = p.config
		requireUnknownWriters(t, connectTestClient(t, Options{Mail: f.store.adapter, Forward: sendStore, Writes: true, WriteGroups: &send}), createForwardDraftTool)
		requireUnknownWriters(t, connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter)}), createForwardDraftTool)
		f.requireNoBridge(t, "a client without mail.organize")
		if p.connections.Load() != 0 {
			t.Fatal("create_forward_draft reached SMTP")
		}
	})

	// Over HTTP the save takes the draft APPEND allowance, not the
	// shorter command timeout, for a Bridge that confirms it late.
	t.Run("Deadline", func(t *testing.T) {
		f := draftFixture(t)
		f.locked(func() { f.afterAppend = func() { time.Sleep(time.Second) } })
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, nil, authorizeGroupToken, 300*time.Millisecond), "organize.test", "2026-07-28")
		requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id}), "accepted", 0, 0)
		f.requirePartsAppend(t, plainSourceRead)
	})

	t.Run("Refuse", func(t *testing.T) {
		f := draftFixture(t)
		encoded := f.setForward(exportPayload(600), exportPayload(700), exportPayload(800))
		ids := f.partIDs(t)
		var audit auditLog
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, audit.Auditor(), authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")

		var other wireSearch
		callJSON(t, f.client, "search_mail", map[string]any{"mailbox": "Folders/Other"}, &other)
		if len(other.Results) != 1 {
			t.Fatal("expected the synthetic message under Folders/Other")
		}
		otherParts := listParts(t, f.client, other.Results[0].ID)
		f.takeLog()

		with := func(change func(map[string]any)) map[string]any {
			args := map[string]any{"messageId": f.id, "to": forwardTo, "partIds": []string{ids[0]}, "omitUnselected": true}
			change(args)
			return args
		}
		// Foreign, duplicate or malformed selections, Cc without To, Bcc and
		// any other field are refused before Bridge.
		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			{with(func(args map[string]any) { args["partIds"] = []string{ids[0], ids[0]} }), errInvalidArgument},
			{with(func(args map[string]any) { args["partIds"] = []string{ids[0], otherParts[1].PartID} }), errInvalidArgument},
			{with(func(args map[string]any) { args["messageId"] = other.Results[0].ID }), errInvalidArgument},
			{with(func(args map[string]any) { args["partIds"] = []string{ids[0], f.id} }), errStaleID},
			{with(func(args map[string]any) { args["partIds"] = []string{} }), errInvalidArgument},
			{with(func(args map[string]any) { args["partIds"] = slices.Repeat(ids, 4)[:11] }), errBoundsExceeded},
			{with(func(args map[string]any) { delete(args, "messageId") }), errInvalidArgument},
			{with(func(args map[string]any) { delete(args, "to"); args["cc"] = []string{forwardTo} }), errInvalidArgument},
			{with(func(args map[string]any) { args["bcc"] = []string{uploadTo[0]} }), errInvalidArgument},
			{with(func(args map[string]any) { args["to"] = []string{forwardTo, forwardTo} }), errInvalidArgument},
			{with(func(args map[string]any) { args["to"] = "Name <" + forwardTo + ">" }), errInvalidArgument},
			{with(func(args map[string]any) { args["from"] = "Name <" + forwardLogin + ">" }), errInvalidArgument},
			{with(func(args map[string]any) { args["text"] = "bell \a" }), errInvalidArgument},
			{with(func(args map[string]any) { args["text"] = strings.Repeat("a", maxSendTextBytes+1) }), errBoundsExceeded},
			{with(func(args map[string]any) { args["subject"] = "Chosen" }), errInvalidArgument},
			{with(func(args map[string]any) { args["text_only"] = true; delete(args, "omitUnselected") }), errInvalidArgument},
			{with(func(args map[string]any) { args["PartIds"] = args["partIds"]; delete(args, "partIds") }), errInvalidArgument},
			{with(func(args map[string]any) {
				args["partMetadata"] = []map[string]any{partName(ids[0], "report.pdf", "application/pdf")}
			}), errInvalidArgument},
		} {
			requireToolError(t, callTool(t, session, createForwardDraftTool, tc.args), tc.want)
		}
		f.requireNoBridge(t, "a refused call")

		// Unselected files and attached messages need explicit consent,
		// checked from BODYSTRUCTURE before any section is read.
		for _, args := range []map[string]any{
			with(func(args map[string]any) { delete(args, "omitUnselected") }),
			with(func(args map[string]any) { args["omitUnselected"] = false }),
			with(func(args map[string]any) { delete(args, "partIds"); delete(args, "omitUnselected") }),
		} {
			requireToolError(t, callTool(t, session, createForwardDraftTool, args), errUnsupported)
			f.requireNoAppend(t, structureRead)
		}
		var structure string
		f.locked(func() {
			structure = f.structure
			f.structure = strings.TrimSuffix(structure, ` "mixed" NIL NIL NIL NIL)`) + " " + nestedMessage + ` "mixed" NIL NIL NIL NIL)`
		})
		requireToolError(t, callTool(t, session, createForwardDraftTool, with(func(args map[string]any) {
			args["partIds"] = ids
			delete(args, "omitUnselected")
		})), errUnsupported)
		f.requireNoAppend(t, structureRead)
		f.locked(func() { f.structure = structure })

		// An incomplete quote saves nothing and reads no part.
		f.locked(func() { f.body = forwardText[:len(forwardText)-1] })
		requireToolError(t, callTool(t, session, createForwardDraftTool, with(func(map[string]any) {})), errUnavailable)
		f.locked(func() { f.body = forwardText })
		if log, appended := f.takeLog(); len(appended) != 0 || slices.ContainsFunc(commandLines(log), func(line string) bool {
			return strings.Contains(line, "PEEK[2]") || strings.HasPrefix(line, "APPEND") || strings.HasPrefix(line, "LIST")
		}) {
			t.Fatalf("an incomplete source sent %q", commandLines(log))
		}

		// A sender the owner did not approve is refused after the read and
		// before any APPEND.
		reads := slices.Concat(sourceRead, []string{sectionPeek("2", len(encoded[0]))})
		requireToolError(t, callTool(t, session, createForwardDraftTool, with(func(args map[string]any) { args["from"] = draftAlias })), errSenderNotApproved)
		f.requireNoAppend(t, reads)

		// A login change after the source is read, but before the APPEND
		// starts, saves nothing.
		_, closing, err := f.store.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		f.takeLog()
		switched := beforeWriteEndpoint(t, f, func() {
			f.login(t, "other@bridge.test")
			f.locked(func() { f.conn.Close() })
			<-closing
		})
		requireToolError(t, callTool(t, seenClient(t, switched, "organize.test", "2026-07-28"), createForwardDraftTool, with(func(map[string]any) {})), errUnavailable)
		f.requireNoAppend(t, append(reads, `LIST "" "*"`))

		for _, leak := range []string{"sender.test", "bridge.test", "recipient.test", "trap"} {
			if strings.Contains(audit.String(), leak) {
				t.Fatalf("audit carried mail content: %s", audit.String())
			}
		}
	})

	t.Run("Bounds", func(t *testing.T) {
		f := draftFixture(t)
		var audit auditLog
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, audit.Auditor(), authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		args := map[string]any{"messageId": f.id}

		// The rendered subject may be at most 512 bytes.
		for _, tc := range []struct {
			length int
			want   string
		}{{maxSendSubjectBytes - len("Fwd: "), ""}, {maxSendSubjectBytes - len("Fwd: ") + 1, errBoundsExceeded}} {
			f.setHeader(strings.Replace(forwardHeader, "Original  subject", strings.Repeat("s", tc.length), 1))
			result := callTool(t, session, createForwardDraftTool, args)
			if tc.want == "" {
				requireForwardOutcome(t, result, "accepted", 0, 0)
				f.requirePartsAppend(t, plainSourceRead)
				continue
			}
			requireToolError(t, result, tc.want)
			f.requireNoAppend(t, plainSourceRead)
		}
		f.setHeader(forwardHeader)

		// So may the text with its quote be at most 16,384 bytes.
		room := maxSendTextBytes - len("\n\n") - len(forwardQuote("Hello"))
		for _, tc := range []struct {
			length int
			want   string
		}{{room, ""}, {room + 1, errBoundsExceeded}} {
			args["text"] = strings.Repeat("a", tc.length)
			result := callTool(t, session, createForwardDraftTool, args)
			if tc.want == "" {
				requireForwardOutcome(t, result, "accepted", 0, 0)
				literal, _ := f.requirePartsAppend(t, plainSourceRead)
				if text := plainDraftText(t, literal); len(strings.ReplaceAll(text, "\r\n", "\n")) != maxSendTextBytes {
					t.Fatalf("the largest text saved %d bytes", len(text))
				}
				continue
			}
			requireToolError(t, result, tc.want)
			f.requireNoAppend(t, plainSourceRead)
		}
		delete(args, "text")

		// A file that fits the source budget, but not the frozen draft
		// beside its header and quote, is refused with the frozen length.
		size := (bridge.MaxDraftMIMEBytes - 600) / 78 * 57
		payload := exportPayload(size)
		encoded := f.setForward(payload)
		if len(encoded[0]) >= bridge.MaxDraftMIMEBytes {
			t.Fatal("setup: the source section does not fit the read budget")
		}
		ids := f.partIDs(t)
		body := strings.ReplaceAll(forwardQuote(strings.ReplaceAll(forwardText, "\r\n", "\n")), "\n", "\r\n")
		wire := serializeForward(forwardPreview{From: forwardLogin, Subject: "Fwd: Original subject", Body: body, Attachments: [][]byte{payload}}, time.Now())
		if len(wire) <= bridge.MaxDraftMIMEBytes {
			t.Fatalf("setup: frozen draft of %d octets fits", len(wire))
		}
		args["partIds"] = ids
		requireOversize(t, callTool(t, session, createForwardDraftTool, args), len(wire))
		f.requireNoAppend(t, slices.Concat(sourceRead, []string{sectionPeek("2", len(encoded[0]))}))

		// A lost completion is unknown, and Croton never appends again or
		// changes the source.
		small := [][]byte{exportPayload(600), exportPayload(900)}
		encoded = f.setForward(small...)
		ids = f.partIDs(t)
		before := len(audit.String())
		f.locked(func() { f.appendReply = "drop" })
		args = map[string]any{"messageId": f.id, "to": forwardTo, "partIds": []string{ids[1]}, "omitUnselected": true}
		result := callTool(t, session, createForwardDraftTool, args)
		if text := resultText(t, result); text != `{"outcome":"unknown","omissions":{"htmlAlternatives":0,"files":1,"attachedMessages":0}}` {
			t.Fatalf("result = %s, want unknown with the omissions", text)
		}
		literal, _ := f.requirePartsAppend(t, slices.Concat(sourceRead, []string{sectionPeek("3", len(encoded[1]))}))
		if decoded := decodeAttached(t, literal); len(decoded.attachments) != 1 || !bytes.Equal(decoded.attachments[0], small[1]) {
			t.Fatal("the uncertain draft differs from the selection")
		}
		time.Sleep(100 * time.Millisecond)
		f.requireNoBridge(t, "an unknown outcome")
		var seen bool
		f.locked(func() { seen, f.appendReply = f.seen, "" })
		if seen {
			t.Fatal("the source changed")
		}
		const unknown = `{"event":"tool_call","tool":"create_forward_draft","outcome":"unknown","client_id":"o","client_name":""}` + "\n"
		if audit.String()[before:] != unknown {
			t.Fatalf("unexpected audit fields: %s", audit.String())
		}
	})

	// Two forwards of one source, alike but for their intro and file, each
	// reopen by their own ID with their own quote and file.
	t.Run("Reopen", func(t *testing.T) {
		const source = "From: source@sender.test\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nSubject: Same subject\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=mixed\r\n\r\n" +
			"--mixed\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nQuoted line\r\n" +
			"--mixed\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=a.bin\r\n\r\nZmlyc3Q=\r\n" +
			"--mixed\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=b.bin\r\n\r\nc2Vjb25kIGZpbGU=\r\n--mixed--\r\n"
		server, _, session, sourceID := forwardMailbox(t, source, nil)
		parts := listParts(t, session, sourceID)
		if len(parts) != 2 {
			t.Fatalf("source attachments = %+v, want two", parts)
		}

		intros, files := []string{"First intro", "Second intro"}, [][]byte{[]byte("first"), []byte("second file")}
		var ids []string
		for index, intro := range intros {
			ids = append(ids, requireForwardReceipt(t, callTool(t, session, createForwardDraftTool, map[string]any{
				"messageId": sourceID, "text": intro, "partIds": []string{parts[index].PartID}, "omitUnselected": true, "returnId": true}), 1))
		}
		for index, id := range ids {
			var message getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": id}, &message)
			text := strings.TrimSpace(strings.ReplaceAll(message.Text, "\r\n", "\n"))
			if message.Mailbox != "Entwürfe" || message.UIDValidity != 9100 || message.UID != uint32(index+1) || message.Headers.Subject != "Fwd: Same subject" ||
				!strings.HasPrefix(text, intros[index]+"\n\n---------- Forwarded message ----------\n") || !strings.HasSuffix(text, "\n\nQuoted line") {
				t.Fatalf("reopened draft %d = %s UID %d, text %q", index, message.Mailbox, message.UID, message.Text)
			}
			var listed wireFingerprints
			callJSON(t, session, "list_attachments", fingerprintArgs(id), &listed)
			sum := sha256.Sum256(files[index])
			if len(listed.Attachments) != 1 || listed.Attachments[0]["sha256"] != hex.EncodeToString(sum[:]) {
				t.Fatalf("reopened draft %d holds %v, want its own file", index, listed.Attachments)
			}
		}
		appends := 0
		for _, recorded := range server.Commands() {
			if testkit.ParseTranscriptCommand(recorded).Verb == "APPEND" {
				appends++
			}
		}
		if appends != len(ids) {
			t.Fatalf("%d APPEND commands, want one per save", appends)
		}
	})

	// An HTML-only source, whose meta charset contradicts its MIME one, is
	// saved once as text under the notice and reopens by its ID. The draft has
	// a recipient, without which no submission could reach SMTP.
	t.Run("Convert", func(t *testing.T) {
		const source = "From: source@sender.test\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nSubject: Receipt\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
			"<html><head><meta charset=3D\"iso-8859-1\"><title>Tab title</title>\r\n" +
			"<style>p { color: red }</style></head><body>\r\n" +
			"<p>First caf=C3=A9,\r\n   <b>bold</b>  text</p>\r\n\r\n" +
			"<p>Second &amp; <a href=3D\"https://link.test/x\">caption</a>=\r\n<img src=3D\"https://image.test/y\" alt=3D\"Logo\"></p>\r\n" +
			"<div style=3D\"display:none\">Hidden text</div><script>run()</script>\r\n" +
			"<ul>\r\n <li>One</li>\r\n <li><p>Two</p></li>\r\n</ul>\r\n" +
			"<table><tr>\r\n <td>Total</td>\r\n <td>=E2=82=AC 5</td>\r\n</tr></table>\r\n" +
			"<pre>  a\r\n\r\n    b</pre></body></html>\r\n"
		const want = "My note\n\n[Converted from HTML. Formatting, images and link addresses were left out; hidden text may be shown.]\n" +
			"---------- Forwarded message ----------\nFrom: source@sender.test\nDate: Thu, 01 Jan 2026 00:00:00 +0000\nSubject: Receipt\n\n" +
			"First café, bold text\nSecond & caption\nHidden text\n- One\n- Two\nTotal\t€ 5\n  a\n\n    b"
		server, peer, session, sourceID := forwardMailbox(t, source, nil)
		id := requireForwardReceipt(t, callTool(t, session, createForwardDraftTool, map[string]any{
			"messageId": sourceID, "to": forwardTo, "text": "My note", "convertHtml": true, "returnId": true}), 0)
		appended := server.Appended()
		if len(appended) != 1 {
			t.Fatalf("%d complete APPENDs, want one", len(appended))
		}
		if text := plainDraftText(t, appended[0], forwardTo); text != strings.ReplaceAll(want, "\n", "\r\n") {
			t.Fatalf("text = %q, want %q", text, want)
		}
		var message getMessageResult
		callJSON(t, session, "get_message", map[string]any{"messageId": id}, &message)
		if message.Mailbox != "Entwürfe" || strings.TrimSpace(strings.ReplaceAll(message.Text, "\r\n", "\n")) != want {
			t.Fatalf("reopened draft in %s = %q, want the saved text", message.Mailbox, message.Text)
		}
		if peer.connections.Load() != 0 {
			t.Fatal("converting HTML reached SMTP")
		}
	})

	t.Run("ConvertForms", func(t *testing.T) {
		const mixedHeader, htmlHeader = "Content-Type: multipart/mixed; boundary=mixed\r\n", "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n"
		f := draftFixture(t)
		peer := newSMTPPeer(t, "", "")
		forward := NewForwardPreviews(f.store.adapter)
		forward.Submission = peer.config
		session := connectTestClient(t, Options{Mail: f.store.adapter, Forward: forward, Writes: true})
		header := slices.Clip(slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])"}))
		save := func(extra map[string]any) *mcp.CallToolResult {
			args := map[string]any{"messageId": f.id, "convertHtml": true}
			maps.Copy(args, extra)
			return callTool(t, session, createForwardDraftTool, args)
		}
		html := func(body string) string { return textStructure("html", "8bit", utf8Params, len(body)) }
		alone := func(body string) {
			f.set(html(body), "1", body)
			f.setMIME(map[string]string{"HEADER": htmlHeader})
			f.takeLog()
		}

		// Separators around empty, nested and preformatted content.
		for _, tc := range []struct{ source, want string }{
			{"<ul><li></li><li>a<ol><li>b</ol></ul>c", "- \n- a\n- b\nc"},
			{"<table><tr><td>a<td><th>b<tr><td><td></table>", "a\t\tb\n\t"},
			{"a<table><tr><td><p>Item</p></td><td><p>Price<br></p></td></tr><tr><td><p></p></td><td><p>b</p><p>c</p></td><td>d</td></tr></table>e", "a\nItem\tPrice\n\tb\nc\td\ne"},
			{"<table><tr><td>Item</td><td><ul><li>Widget</li><li>Bolt</li></ul></td><td><ul><li></li></ul></td></tr></table>e", "Item\t- Widget\n- Bolt\t- \ne"},
			{"<h1>a</h1><br><br><div><div>b</div></div>c<br>d", "a\nb\nc\nd"},
			{"a<i> </i>b <noscript>no</noscript><template>no</template><!-- no --> c", "a b c"},
			{"<li><pre>  a\tb  \r\n</pre>c", "-   a\tb  \n\nc"},
		} {
			alone(tc.source)
			requireForwardOutcome(t, save(nil), "accepted", 0, 0)
			literal, _ := f.requirePartsAppend(t, append(header, sectionPeek("1", len(tc.source))))
			if text := plainDraftText(t, literal); text != strings.ReplaceAll(convertedNotice+forwardQuote(tc.want), "\n", "\r\n") {
				t.Fatalf("%q was saved as %q, want %q", tc.source, text, tc.want)
			}
		}

		// Absent and false convert nothing.
		alone("<p>Hello")
		for _, args := range []map[string]any{{"messageId": f.id}, {"messageId": f.id, "convertHtml": false}} {
			requireToolError(t, callTool(t, session, createForwardDraftTool, args), errHTMLOnly)
			f.requireNoAppend(t, structureRead)
		}
		for _, value := range []any{nil, "true"} {
			requireToolError(t, save(map[string]any{"convertHtml": value}), errInvalidArgument)
		}
		f.requireNoBridge(t, "a convertHtml that is not a boolean")

		// A plain alternative is quoted as it is, without the notice, whether
		// or not convertHtml is true.
		f.set(multiStructure("alternative", plainStructure("Hello"), html("<p>Other")), "1", "Hello")
		f.setMIME(map[string]string{"HEADER": "Content-Type: multipart/alternative; boundary=a\r\n", "1.MIME": plainMIME, "2.MIME": htmlHeader})
		f.takeLog()
		for _, convert := range []bool{false, true} {
			if text := resultText(t, save(map[string]any{"convertHtml": convert})); text != `{"outcome":"accepted","omissions":{"htmlAlternatives":1,"files":0,"attachedMessages":0}}` {
				t.Fatalf("convertHtml %t: result = %s, want the omitted HTML alternative", convert, text)
			}
			literal, _ := f.requirePartsAppend(t, append(header, "UID FETCH 1 (UID BODY.PEEK[1.MIME])", "UID FETCH 1 (UID BODY.PEEK[2.MIME])", sectionPeek("1", len("Hello"))))
			if text := plainDraftText(t, literal); text != strings.ReplaceAll(forwardQuote("Hello"), "\n", "\r\n") {
				t.Fatalf("convertHtml %t: text = %q, want the plain quote alone", convert, text)
			}
		}

		// HTML before one PDF, which is omitted only by consent or saved.
		const body = "<p>Receipt</p>"
		payload := exportPayload(600)
		encoded, id := f.setHTMLForward(t, body, payload)
		f.takeLog()
		requireToolError(t, save(nil), errUnsupported)
		f.requireNoAppend(t, structureRead)
		// Without convertHtml, it is html_only once only the conversion is missing.
		requireToolError(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id}), errUnsupported)
		f.requireNoAppend(t, structureRead)
		requireToolError(t, callTool(t, session, createForwardDraftTool, map[string]any{"messageId": f.id, "to": forwardTo, "omitUnselected": true}), errHTMLOnly)
		f.requireNoAppend(t, structureRead)
		requireNoSMTP(t, peer, "an addressed HTML-only draft")
		reads := append(header, "UID FETCH 1 (UID BODY.PEEK[1.MIME])", sectionPeek("1", len(body)))
		requireForwardOutcome(t, save(map[string]any{"omitUnselected": true}), "accepted", 1, 0)
		literal, _ := f.requirePartsAppend(t, reads)
		if text := plainDraftText(t, literal); text != strings.ReplaceAll(convertedNotice+forwardQuote("Receipt"), "\n", "\r\n") {
			t.Fatalf("text = %q, want the converted quote", text)
		}
		requireForwardOutcome(t, save(map[string]any{"partIds": []string{id}}), "accepted", 0, 0)
		literal, _ = f.requirePartsAppend(t, append(reads, sectionPeek("2", len(encoded))))
		decoded := decodeAttached(t, literal)
		if decoded.text != strings.ReplaceAll(convertedNotice+forwardQuote("Receipt"), "\n", "\r\n") || len(decoded.attachments) != 1 || !bytes.Equal(decoded.attachments[0], payload) {
			t.Fatal("the draft differs from the converted quote and the selected bytes")
		}

		const image = `("image" "png" NIL "<logo@sender.test>" NIL "base64" 420 NIL ("inline" NIL) NIL NIL)`
		body1 := append(header, sectionPeek("1", len(body)))
		for _, tc := range []struct {
			name, structure, header, body, want string
			reads                               []string
		}{
			{"charset mismatch", html(body), strings.Replace(htmlHeader, "utf-8", "iso-8859-1", 1), body, errUnsupported, header},
			{"duplicate charset", html(body), strings.Replace(htmlHeader, "utf-8", "utf-8; charset=iso-8859-1", 1), body, errUnsupported, header},
			{"transfer mismatch", html(body), strings.Replace(htmlHeader, "8bit", "base64", 1), body, errUnsupported, header},
			{"invalid UTF-8", html(body), htmlHeader, "<p>Rec\xffipt</p>", errUnsupported, body1},
			{"oversized", textStructure("html", "8bit", utf8Params, bridge.MaxForwardMIMEBytes), htmlHeader, body, errBoundsExceeded, structureRead},
			{"script only", html("<script>1</script>"), htmlHeader, "<script>1</script>", errUnsupported, append(header, sectionPeek("1", len("<script>1</script>")))},
			{"control reference", html("<p>a&#27;[2J</p>"), htmlHeader, "<p>a&#27;[2J</p>", errUnsupported, append(header, sectionPeek("1", len("<p>a&#27;[2J</p>")))},
			{"two HTML bodies", multiStructure("mixed", html(body), html(body)), mixedHeader, body, errUnsupported, structureRead},
			{"unnamed inline image", multiStructure("mixed", html(body), image), mixedHeader, body, errUnsupported, structureRead},
			{"empty inline file name", multiStructure("mixed", html(body), strings.Replace(image, `("inline" NIL)`, `("inline" ("filename" ""))`, 1)), mixedHeader, body, errUnsupported, structureRead},
			{"HTML then plain", multiStructure("mixed", html(body), plainStructure("ok")), mixedHeader, body, errUnsupported, structureRead},
			{"mixed without a file", multiStructure("mixed", html(body)), mixedHeader, body, errUnsupported, structureRead},
			{"attached message", multiStructure("mixed", html(body), nestedMessage), mixedHeader, body, errUnsupported, structureRead},
			{"HTML after a file", multiStructure("mixed", image, html(body)), mixedHeader, body, errUnsupported, structureRead},
			{"HTML-only alternative", multiStructure("alternative", html(body)), "", body, errUnsupported, structureRead},
			{"related", fmt.Sprintf(`(%s %s "related" ("type" "text/html" "boundary" "r") NIL NIL NIL)`, html(body), image), "", body, errUnsupported, structureRead},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.set(tc.structure, "1", tc.body)
				f.setMIME(map[string]string{"HEADER": tc.header, "1.MIME": htmlHeader, "2.MIME": htmlHeader})
				f.takeLog()
				requireToolError(t, save(map[string]any{"omitUnselected": true}), tc.want)
				f.requireNoAppend(t, tc.reads)
			})
		}
	})

	// Over HTTP the ID needs mail.read beside the forward grant alone, before
	// the write slot, before the source is read and before the ID is returned.
	t.Run("ReceiptAccess", func(t *testing.T) {
		f := draftFixture(t)
		const forwards, both = "mail.organize.forward_drafts", "mail.read,mail.organize.forward_drafts"
		settings := owneroauth.Settings{RemoteWrites: true}
		var narrowed atomic.Value
		narrowed.Store("")
		var checks atomic.Int32
		access := func(token string) (owneroauth.BearerAccess, bool) {
			defer checks.Add(1)
			if left := narrowed.Load().(string); left != "" {
				token = left
			}
			return grantAccess(settings)(token)
		}
		var audit auditLog
		server := httpEndpoint(t, f.store.adapter, settings, nil, "", nil, audit.Auditor(), access, 10*time.Second)
		forwarder := seenClient(t, server, forwards, "2026-07-28")
		reader := seenClient(t, server, both, "2026-07-28")
		plain := map[string]any{"messageId": f.id}
		args := map[string]any{"messageId": f.id, "returnId": true}

		requireToolError(t, callTool(t, forwarder, createForwardDraftTool, args), errAccessDenied)
		if want := `{"event":"tool_call","tool":"create_forward_draft","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
			t.Fatalf("audit = %q, want %q", audit.String(), want)
		}
		// Malformed arguments keep their own refusal.
		for _, change := range []map[string]any{{"text": "bell \a"}, {"text": "bare \r return"}, {"partIds": []string{}}, {"to": []string{}}, {"subject": "Chosen"}} {
			change["messageId"], change["returnId"] = f.id, true
			requireToolError(t, callTool(t, forwarder, createForwardDraftTool, change), errInvalidArgument)
		}
		// A bearer that loses either grant once the middleware has admitted
		// the call is refused before the source is read.
		encoded, err := json.Marshal(args)
		requireForwardSetup(t, err)
		for _, lost := range []string{"get_message", createForwardDraftTool} {
			lapsed := context.WithValue(t.Context(), callerToolsKey{}, func() func(string) bool {
				return func(name string) bool { return name != lost }
			})
			requireToolError(t, createForwardDraft(lapsed, f.store.adapter, encoded, nil), errAccessDenied)
		}
		f.requireNoBridge(t, "returnId without both grants")

		// The refusal does not wait on the write slot, which another save
		// holds here until Bridge replies.
		entered, reply := make(chan struct{}), make(chan struct{})
		f.locked(func() {
			f.afterAppend = func() {
				close(entered)
				<-reply
			}
		})
		saved := make(chan *mcp.CallToolResult, 1)
		go func() {
			result, _ := reader.CallTool(context.Background(), &mcp.CallToolParams{Name: createForwardDraftTool, Arguments: plain})
			saved <- result
		}()
		waitFor(t, entered, "the first save reaching Bridge")
		contended := callTool(t, forwarder, createForwardDraftTool, args)
		busy := callTool(t, forwarder, createForwardDraftTool, plain)
		close(reply)
		result := <-saved
		requireToolError(t, contended, errAccessDenied)
		requireToolError(t, busy, errBusy)
		if result == nil {
			t.Fatal("the first save failed")
		}
		requireForwardOutcome(t, result, "accepted", 0, 0)
		f.locked(func() { f.afterAppend = nil })
		f.requirePartsAppend(t, plainSourceRead)

		// Without returnId the forward grant alone still saves.
		requireForwardOutcome(t, callTool(t, forwarder, createForwardDraftTool, plain), "accepted", 0, 0)
		f.requirePartsAppend(t, plainSourceRead)

		id := requireForwardReceipt(t, callTool(t, reader, createForwardDraftTool, args), 0)
		f.requirePartsAppend(t, plainSourceRead)

		// Losing either grant once Bridge has the draft withholds only the ID.
		for _, left := range []string{forwards, "mail.read"} {
			narrowed.Store("")
			f.locked(func() { f.afterAppend = func() { narrowed.Store(left) } })
			requireForwardOutcome(t, callTool(t, reader, createForwardDraftTool, args), "accepted", 0, 0)
			f.requirePartsAppend(t, plainSourceRead)
		}

		// Losing either grant, or the whole bearer, while the forward waits
		// for the only Bridge session refuses it before any Bridge command.
		// The read holding that session sends none either.
		for _, left := range []string{forwards, "mail.read", "revoked.test"} {
			narrowed.Store("")
			held, release := make(chan struct{}), make(chan struct{})
			go func() {
				_, _, _ = f.store.adapter.Sender(bridge.WithReadAdmission(context.Background(), func() bool {
					close(held)
					<-release
					return false
				}))
			}()
			waitFor(t, held, "the holder taking the session")
			// HTTP admission, dispatch and the handler each check the bearer
			// before the forward queues.
			queued := checks.Load() + 3
			refused := make(chan *mcp.CallToolResult, 1)
			go func() {
				result, _ := reader.CallTool(context.Background(), &mcp.CallToolParams{Name: createForwardDraftTool, Arguments: args})
				refused <- result
			}()
			for deadline := time.Now().Add(5 * time.Second); checks.Load() < queued; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					close(release)
					t.Fatal("the forward did not reach the session queue")
				}
			}
			narrowed.Store(left)
			close(release)
			result := waitFor(t, refused, "the queued forward's refusal")
			if result == nil {
				t.Fatal("the queued forward failed")
			}
			requireToolError(t, result, errAccessDenied)
			f.requireNoBridge(t, "a queued forward that lost a grant")
		}
		if strings.Contains(audit.String(), id) || strings.Contains(audit.String(), f.id) {
			t.Fatal("audit carried an identifier")
		}
	})

	// Only a usable APPENDUID on a tagged OK gives an ID. Anything else keeps
	// its outcome and omissions, with one APPEND.
	t.Run("ReceiptFallback", func(t *testing.T) {
		f := draftFixture(t)
		encoded := f.setForward(exportPayload(600), exportPayload(700))
		args := map[string]any{"messageId": f.id, "partIds": f.partIDs(t)[:1], "omitUnselected": true, "returnId": true}
		f.takeLog()
		session := organizeStdio(t, f.store.adapter, nil)
		reads := slices.Concat(sourceRead, []string{sectionPeek("2", len(encoded[0]))})
		for _, tc := range []struct{ reply, want string }{
			{"OK done", "accepted"},
			{"OK [APPENDUID 42 0] done", "accepted"},
			{"OK [APPENDUID 0 9] done", "accepted"},
			{"early", bridge.DraftNotSaved},
			{"NO", bridge.OutcomeUnknown},
			{"OK [APPENDUID 42 nine] done", bridge.OutcomeUnknown},
			{"drop", bridge.OutcomeUnknown},
		} {
			f.locked(func() { f.appendReply = tc.reply })
			requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, args), tc.want, 1, 0)
			if tc.reply != "early" {
				f.requirePartsAppend(t, reads)
				continue
			}
			log, appended := f.takeLog()
			lines := commandLines(log)
			if len(appended) != 0 || len(lines) != len(reads)+2 || !slices.Equal(lines[:len(reads)+1], append(slices.Clone(reads), `LIST "" "*"`)) ||
				!strings.HasPrefix(lines[len(reads)+1], draftAppendPrefix) {
				t.Fatalf("Bridge commands = %q with %d complete literals, want one incomplete APPEND", lines, len(appended))
			}
		}
		time.Sleep(100 * time.Millisecond)
		f.requireNoBridge(t, "a save without a receipt")
	})

	// Absent and false keep the outcome and omissions alone though Bridge
	// reports a UID.
	t.Run("ReceiptInput", func(t *testing.T) {
		f := draftFixture(t)
		encoded := f.setForward(exportPayload(600), exportPayload(700))
		args := map[string]any{"messageId": f.id, "partIds": f.partIDs(t)[:1], "omitUnselected": true}
		f.takeLog()
		session := organizeStdio(t, f.store.adapter, nil)
		reads := slices.Concat(sourceRead, []string{sectionPeek("2", len(encoded[0]))})
		requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, args), "accepted", 1, 0)
		f.requirePartsAppend(t, reads)
		args["returnId"] = false
		requireForwardOutcome(t, callTool(t, session, createForwardDraftTool, args), "accepted", 1, 0)
		f.requirePartsAppend(t, reads)
		for _, value := range []any{nil, "true"} {
			args["returnId"] = value
			requireToolError(t, callTool(t, session, createForwardDraftTool, args), errInvalidArgument)
		}
		f.requireNoBridge(t, "a returnId that is not a boolean")
	})

	// The check before the write slot stays linear in the arguments, where
	// checkForwardDraft compares every pair of an object's keys.
	t.Run("ReceiptBound", func(t *testing.T) {
		var keys strings.Builder
		for index := range 3000 {
			fmt.Fprintf(&keys, `,"k%d":1`, index)
		}
		many := keys.String()
		for name, args := range map[string]string{
			"true": `{"messageId":"id","returnId":true` + many + `}`,
			"to":   `{"messageId":"id","returnId":true,"to":{` + many[1:] + `}}`,
		} {
			started := time.Now()
			checkForwardDraft(json.RawMessage(args))
			full, screened := time.Since(started), time.Hour
			for range 3 {
				started = time.Now()
				if validForwardReceiptCall([]byte(args)) {
					t.Errorf("%s: malformed arguments passed", name)
				}
				screened = min(screened, time.Since(started))
			}
			if screened > full/4 {
				t.Errorf("%s: the check before the slot took %v of a full validation's %v", name, screened, full)
			}
		}
	})
}
