package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

// editDraftListing adds the Trash role under a localized name, beside a
// name-only decoy, to draftListing.
const editDraftListing = draftListing +
	"* LIST (\\HasNoChildren \\Trash) \"/\" \"Papierkorb\"\r\n" +
	"* LIST (\\HasNoChildren) \"/\" \"Trash\"\r\n"

// editReads returns the plain draft's selection, size probe, whole read and
// Trash copy check before APPEND.
func (f *forwardFixture) editReads() []string {
	f.mu.Lock()
	peek := fmt.Sprintf("UID FETCH 1 (UID BODY.PEEK[1]<0.%d>)", len(f.body)+1)
	f.mu.Unlock()
	return slices.Concat([]string{`LIST "" "*"`, `SELECT "Entw&APw-rfe"`, "UID SEARCH UID 1", "UID FETCH 1 (UID BODYSTRUCTURE)",
		fmt.Sprintf("UID FETCH 1 (UID BODY.PEEK[]<%d.1>)", bridge.MaxDraftMIMEBytes), "UID FETCH 1 (UID BODY.PEEK[HEADER])", peek}, f.trashCheck())
}

// trashCheck returns the commands that look in Trash for the served draft's
// Message-ID, unless Trash is empty, then select Drafts again and confirm the
// draft's UID.
func (f *forwardFixture) trashCheck() []string {
	f.mu.Lock()
	msg, err := mail.ReadMessage(strings.NewReader(f.header))
	empty := f.emptyTrash
	f.mu.Unlock()
	id := ""
	if err == nil {
		id = strings.TrimSpace(msg.Header.Get("Message-ID"))
	}
	reselect := []string{`SELECT "Entw&APw-rfe"`, "UID SEARCH UID 1"}
	if empty {
		return append([]string{`EXAMINE "Papierkorb"`}, reselect...)
	}
	return append([]string{`EXAMINE "Papierkorb"`, `UID SEARCH UID 1 HEADER "Message-ID" "` + id + `"`}, reselect...)
}

// editRechecks returns the commands that follow the tagged OK when no MOVE
// is sent, and editMoved those rechecks then the MOVE of the original.
func (f *forwardFixture) editRechecks() []string {
	return append(f.trashCheck(), "UID SEARCH UID 1", `LIST "" "*"`)
}

func (f *forwardFixture) editMoved() []string {
	return append(f.editRechecks(), `UID MOVE 1 "Papierkorb"`)
}

func editDraftArgs(id, subject, text string) map[string]any {
	return map[string]any{"messageId": id, "subject": subject, "text": text}
}

// editDraftFixture reconnects with native MOVE advertised only when move is
// set, serves editDraftListing and one draft saved as create_draft saves it,
// and returns the draft's ID.
func editDraftFixture(t *testing.T, move bool) (*forwardFixture, string) {
	t.Helper()
	f := newForwardFixture(t, bridge.BoundsPatch{})
	_, closed, err := f.store.adapter.Sender(t.Context())
	requireForwardSetup(t, err)
	f.mu.Lock()
	f.listing, f.move = editDraftListing, move
	f.conn.Close()
	f.mu.Unlock()
	waitFor(t, closed, "the Bridge client closing its session")
	f.setDraft(forwardTo, draftSubject, draftText)
	var found wireSearch
	callJSON(t, f.client, "search_mail", map[string]any{"mailbox": draftsMailbox}, &found)
	if len(found.Results) != 1 {
		t.Fatal("expected one synthetic draft")
	}
	f.takeLog()
	return f, found.Results[0].ID
}

// requireEdit requires a result that reports the replacement and the
// original separately.
func requireEdit(t *testing.T, result *mcp.CallToolResult, replacement, original, code string) {
	t.Helper()
	if code != "" {
		code = `,"code":"` + code + `"`
	}
	want := `{"replacement":{"outcome":"` + replacement + `"},"original":{"outcome":"` + original + `"` + code + `}}`
	if text := resultText(t, result); result.IsError || text != want {
		t.Fatalf("result = %s, want %s", text, want)
	}
}

// editReceiptArgs is editDraftArgs asking for the replacement's ID.
func editReceiptArgs(id, subject, text string) map[string]any {
	args := editDraftArgs(id, subject, text)
	args["returnId"] = true
	return args
}

// requireEditReceipt requires exactly an accepted replacement with a message
// ID beside the original's own disposition, and returns the ID.
func requireEditReceipt(t *testing.T, result *mcp.CallToolResult, original, code string) string {
	t.Helper()
	if code != "" {
		code = `,"code":"` + code + `"`
	}
	var receipt struct {
		Replacement struct {
			MessageID string `json:"messageId"`
		} `json:"replacement"`
	}
	text := resultText(t, result)
	err := json.Unmarshal([]byte(text), &receipt)
	id := receipt.Replacement.MessageID
	if err != nil || result.IsError || id == "" ||
		text != `{"replacement":{"outcome":"accepted","messageId":"`+id+`"},"original":{"outcome":"`+original+`"`+code+`}}` {
		t.Fatalf("result = %s, want accepted with a message ID and the original %s%s", text, original, code)
	}
	return id
}

// requireEditWire requires the Bridge commands since the last check to be
// the reads of one edit, one APPEND to Drafts with only the \Draft flag and
// then exactly after, all on one connection, with literals complete APPEND
// literals. It returns the literals and the connection.
func (f *forwardFixture) requireEditWire(t *testing.T, literals int, after ...string) ([]string, int) {
	t.Helper()
	editReads := f.editReads()
	log, appended := f.takeLog()
	lines := commandLines(log)
	want := slices.Concat(editReads, []string{draftAppendPrefix}, after)
	if len(appended) != literals || len(lines) != len(want) || !strings.HasPrefix(lines[len(editReads)], draftAppendPrefix) {
		t.Fatalf("Bridge commands = %q with %d complete literals, want %q with %d", lines, len(appended), want, literals)
	}
	if literals == 1 {
		want[len(editReads)] = fmt.Sprintf("%s%d}", draftAppendPrefix, len(appended[0]))
	} else {
		want[len(editReads)] = lines[len(editReads)]
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("Bridge commands = %q, want %q", lines, want)
	}
	for _, c := range log {
		if c.session != log[0].session {
			t.Fatal("the edit crossed connections")
		}
	}
	return appended, log[0].session
}

// requireNoEditWrite requires no APPEND, MOVE, STORE or EXPUNGE since the
// last check and returns the commands Bridge received.
func (f *forwardFixture) requireNoEditWrite(t *testing.T) []string {
	t.Helper()
	log, appended := f.takeLog()
	lines := commandLines(log)
	for _, line := range lines {
		for _, write := range []string{"APPEND", "MOVE", "STORE", "EXPUNGE", "COPY"} {
			if strings.Contains(line, write) {
				t.Fatalf("a refused edit sent %q", line)
			}
		}
	}
	if len(appended) != 0 {
		t.Fatal("a refused edit appended")
	}
	return lines
}

// countedEndpoint serves the grants of authorize through a guard that admits
// only the first allow writes it is asked to dispatch.
func countedEndpoint(t *testing.T, f *forwardFixture, allow int32, authorize func(string) (owneroauth.BearerAccess, bool)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var dispatches atomic.Int32
	server := httptest.NewUnstartedServer(nil)
	handler, err := NewHTTP("http://"+server.Listener.Addr().String(), owneroauth.Settings{RemoteWrites: true}, false, f.store.adapter, func(group, token string, send func()) bool {
		if grant, ok := authorize(token); !ok || !grant.Scopes.Has(group) || dispatches.Add(1) > allow {
			return false
		}
		send()
		return true
	}, nil, "", nil, nil, 10*time.Second, bridge.Bounds{}, authorize, http.NotFoundHandler())
	requireForwardSetup(t, err)
	server.Config.Handler = handler
	server.Start()
	t.Cleanup(server.Close)
	return server, &dispatches
}

func TestEditDraft(t *testing.T) {
	t.Run("Access", func(t *testing.T) {
		f, id := editDraftFixture(t, true)
		args := editDraftArgs(id, draftSubject, draftText)

		// Stdio under mail.organize lists and calls edit_draft with no SMTP
		// settings.
		organize := bridge.WriteGroups{bridge.WriteGroupOrganize}
		local := connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true, WriteGroups: &organize})
		hints := listedTool(t, local, editDraftTool).Annotations
		if hints.ReadOnlyHint || hints.IdempotentHint || hints.DestructiveHint == nil || !*hints.DestructiveHint || hints.OpenWorldHint == nil || *hints.OpenWorldHint {
			t.Fatalf("edit_draft annotations = %+v, want a destructive, non-idempotent, closed-world write", hints)
		}
		requireEdit(t, callTool(t, local, editDraftTool, args), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)

		// So does HTTP for an organize grant, with no SMTP settings.
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)
	})

	t.Run("Wire", func(t *testing.T) {
		f, id := editDraftFixture(t, true)
		p := newSMTPPeer(t, "", "")
		var audit auditLog
		session := seenClient(t, forwardEndpoint(t, f, p.config, audit.Auditor(), authorizeGroupToken), "organize.test", "2026-07-28")

		// With cc [], nothing of the original is kept: not its recipients,
		// Cc, Message-ID, subject or text.
		const original = "From: owner@bridge.test\r\nTo: Old <old@recipient.test>\r\nCc: copy@copy.test\r\nSubject: Old subject\r\n" +
			"Message-ID: <saved@client.test>\r\n" + plainMIME + "\r\n"
		const subject, text = "New ✓ subject", "New line\n\tTabbed\r\nLast"
		addressed, unaddressed := editDraftArgs(id, subject, text), editDraftArgs(id, subject, text)
		addressed["to"], addressed["cc"], unaddressed["cc"] = forwardTo, []string{}, []string{}
		for _, tc := range []struct {
			args map[string]any
			to   string
		}{
			{addressed, forwardTo},
			{unaddressed, ""},
		} {
			f.setRaw(original, plainStructure("Old text"), "Old text")
			f.takeLog()
			requireEdit(t, callTool(t, session, editDraftTool, tc.args), "accepted", bridge.OutcomeApplied, "")
			literals, _ := f.requireEditWire(t, 1, f.editMoved()...)
			msg, err := mail.ReadMessage(strings.NewReader(literals[0]))
			requireForwardSetup(t, err)
			decoded, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
			requireForwardSetup(t, err)
			body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
			requireForwardSetup(t, err)
			_, cc := msg.Header["Cc"]
			if msg.Header.Get("From") != forwardLogin || msg.Header.Get("To") != tc.to || cc || decoded != subject ||
				string(body) != "New line\r\n\tTabbed\r\nLast" || msg.Header.Get("Content-Type") != "text/plain; charset=UTF-8" {
				t.Fatal("the replacement differs from the explicit fields")
			}
			for _, kept := range []string{"old@", "copy@", "saved@client.test", "Old subject", "Old text"} {
				if strings.Contains(literals[0], kept) {
					t.Fatalf("the replacement kept %q from the original", kept)
				}
			}
		}
		if p.connections.Load() != 0 {
			t.Fatal("edit_draft reached SMTP")
		}
		const event = `{"event":"tool_call","tool":"edit_draft","outcome":"accepted","client_id":"o","client_name":""}` + "\n"
		if audit.String() != strings.Repeat(event, 2) {
			t.Fatalf("unexpected audit fields: %s", audit.String())
		}

		// An empty Trash is not searched, since Bridge's Gluon fails a UID
		// search there, and the edit proceeds.
		f.mu.Lock()
		f.emptyTrash = true
		f.mu.Unlock()
		requireEdit(t, callTool(t, session, editDraftTool, addressed), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)
	})

	t.Run("Refuse", func(t *testing.T) {
		f, id := editDraftFixture(t, true)
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		args := editDraftArgs(id, draftSubject, draftText)

		// Malformed or oversize input stops before Bridge.
		withField := func(key string, value any) map[string]any {
			extra := editDraftArgs(id, draftSubject, draftText)
			if value == nil {
				delete(extra, key)
			} else {
				extra[key] = value
			}
			return extra
		}
		aliased := withField("messageId", nil)
		aliased["MessageId"] = id
		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			{withField("messageId", nil), errInvalidArgument},
			{withField("subject", nil), errInvalidArgument},
			{withField("text", nil), errInvalidArgument},
			{withField("to", ""), errInvalidArgument},
			{withField("cc", "copy@copy.test"), errInvalidArgument},
			{withField("mailbox", draftsMailbox), errInvalidArgument},
			{aliased, errInvalidArgument},
			{withField("text", strings.Repeat("t", maxSendTextBytes+1)), errBoundsExceeded},
		} {
			requireToolError(t, callTool(t, session, editDraftTool, tc.args), tc.want)
		}
		f.requireNoBridge(t, "refused input")

		// A message outside the one \Drafts holder is never selected.
		requireToolError(t, callTool(t, session, editDraftTool, editDraftArgs(f.id, draftSubject, draftText)), errUnsupported)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, []string{`LIST "" "*"`}) {
			t.Fatalf("a message outside Drafts was read: %q", lines)
		}

		// Without one Drafts holder that is the selection's mailbox and a
		// different, unique Trash holder, nothing is selected.
		for _, listing := range []string{
			draftListing,
			draftListing + "* LIST (\\HasNoChildren) \"/\" \"Trash\"\r\n",
			editDraftListing + "* LIST (\\HasNoChildren \\Trash) \"/\" \"Folders/Trash\"\r\n",
			draftListing + "* LIST (\\Noselect \\Trash) \"/\" \"Papierkorb\"\r\n",
			draftListing + "* LIST (\\HasNoChildren \\Trash) \"/\" \"Labels/Trash\"\r\n",
			strings.Replace(editDraftListing, `(\HasNoChildren \Drafts)`, `(\HasNoChildren \Drafts \Trash)`, 1),
			editDraftListing + "* LIST (\\HasNoChildren \\Drafts) \"/\" \"Folders/Drafts\"\r\n",
			strings.Replace(editDraftListing, `(\HasNoChildren \Drafts)`, `(\Noselect \Drafts)`, 1),
		} {
			f.mu.Lock()
			f.listing = listing
			f.mu.Unlock()
			requireToolError(t, callTool(t, session, editDraftTool, args), errUnsupported)
			if lines := f.requireNoEditWrite(t); !slices.Equal(lines, []string{`LIST "" "*"`}) {
				t.Fatalf("an ambiguous role reached %q", lines)
			}
		}
		// A stale generation or a missing UID is never read.
		f.mu.Lock()
		f.listing = editDraftListing
		f.generation++
		f.mu.Unlock()
		requireToolError(t, callTool(t, session, editDraftTool, args), errStaleID)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:2]) {
			t.Fatalf("a stale selection reached %q", lines)
		}
		f.mu.Lock()
		f.generation--
		f.expunged = true
		f.mu.Unlock()
		requireToolError(t, callTool(t, session, editDraftTool, args), errStaleID)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:3]) {
			t.Fatalf("a missing UID reached %q", lines)
		}
		f.mu.Lock()
		f.expunged = false
		f.emptyDrafts = true
		f.mu.Unlock()
		// An empty Drafts under the same generation is stale before any
		// search.
		requireToolError(t, callTool(t, session, editDraftTool, args), errStaleID)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:2]) {
			t.Fatalf("an empty Drafts reached %q", lines)
		}
		f.mu.Lock()
		f.emptyDrafts = false
		f.mu.Unlock()

		// A single-part original that is not plain text is refused after the
		// reads.
		const header = "From: owner@bridge.test\r\nTo: " + forwardTo + "\r\nSubject: Status\r\n"
		plain := plainStructure("Hello")
		html := textStructure("html", "8bit", utf8Params, 5)
		for _, tc := range []struct{ header, structure string }{
			{header + "Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n", html},
			{header + plainMIME + "\r\n", textStructure("plain", "8bit", `("charset" "utf-8" "name" "note.txt")`, 5)},
			{header + "Not a field\r\n" + plainMIME + "\r\n", plain},
		} {
			f.setRaw(tc.header, tc.structure, "Hello")
			f.takeLog()
			requireToolError(t, callTool(t, session, editDraftTool, args), errUnsupported)
			if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:len(lines)]) || len(lines) < 4 {
				t.Fatalf("an incompatible original reached %q", lines)
			}
		}

		// Valid declarations do not make a body compatible: the original is
		// read whole and refused when it does not decode or has another
		// length than declared.
		for _, tc := range []struct{ header, structure, body, want string }{
			{header + plainMIME + "\r\n", plainStructure("\xff"), "\xff", errUnsupported},
			{header + plainMIME + "\r\n", plainStructure("Hello\x00"), "Hello\x00", errUnsupported},
			{header + qpMIME + "\r\n", textStructure("plain", "quoted-printable", utf8Params, 3), "=C3", errUnsupported},
			{header + plainMIME + "\r\n", textStructure("plain", "8bit", utf8Params, 10), "Hello", errUnavailable},
		} {
			f.setRaw(tc.header, tc.structure, tc.body)
			f.takeLog()
			requireToolError(t, callTool(t, session, editDraftTool, args), tc.want)
			lines := f.requireNoEditWrite(t)
			want := f.editReads()[:7]
			if tc.want == errUnavailable {
				want[len(want)-1] = "UID FETCH 1 (UID BODY.PEEK[1]<0.11>)"
			}
			if !slices.Equal(lines, want) {
				t.Fatalf("an undecodable original reached %q, want %q", lines, want)
			}
		}

		// Gluon drops an existing Trash membership before a MOVE to Trash,
		// and Bridge can then delete the message permanently. An original
		// whose Message-ID is missing, repeated or malformed cannot be looked
		// for, and one with a copy in Trash is refused before the APPEND.
		for _, id := range []string{"", "Message-ID: <a@client.test>\r\nMessage-ID: <b@client.test>\r\n", "Message-ID: not an id\r\n"} {
			f.setRaw(header+id+plainMIME+"\r\n", plain, "Hello")
			f.takeLog()
			requireToolError(t, callTool(t, session, editDraftTool, args), errUnsupported)
			if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:7]) {
				t.Fatalf("an original without one Message-ID reached %q", lines)
			}
		}
		f.setDraft(forwardTo, draftSubject, draftText)
		f.takeLog()
		set := func(copied bool) {
			f.mu.Lock()
			f.trashCopy = copied
			f.mu.Unlock()
		}
		set(true)
		requireToolError(t, callTool(t, session, editDraftTool, args), errUnsupported)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:9]) {
			t.Fatalf("an original with a copy in Trash reached %q", lines)
		}
		set(false)

		// A draft removed while Trash is searched is never replaced.
		f.mu.Lock()
		f.afterTrashSearch = func() { f.expunged = true }
		f.mu.Unlock()
		requireToolError(t, callTool(t, session, editDraftTool, args), errStaleID)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()) {
			t.Fatalf("a draft removed during the Trash search reached %q", lines)
		}
		f.mu.Lock()
		f.expunged, f.afterTrashSearch = false, func() { f.emptyDrafts = true }
		f.mu.Unlock()
		requireToolError(t, callTool(t, session, editDraftTool, args), errStaleID)
		if lines := f.requireNoEditWrite(t); !slices.Equal(lines, f.editReads()[:10]) {
			t.Fatalf("a Drafts emptied during the Trash search reached %q", lines)
		}
		f.mu.Lock()
		f.emptyDrafts, f.afterTrashSearch = false, nil
		f.mu.Unlock()

		// Without native MOVE, nothing reaches Bridge.
		bare, bareID := editDraftFixture(t, false)
		requireToolError(t, callTool(t, seenClient(t, timedEndpoint(t, bare.store.adapter, true, nil, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28"),
			editDraftTool, editDraftArgs(bareID, draftSubject, draftText)), errUnsupported)
		bare.requireNoBridge(t, "an edit without MOVE")

		// An ID issued before Bridge reopened as another login is stale.
		f.setDraft(forwardTo, draftSubject, draftText)
		_, closed, err := f.store.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		f.login(t, "other@bridge.test")
		f.mu.Lock()
		f.conn.Close()
		f.mu.Unlock()
		waitFor(t, closed, "the Bridge client closing its session")
		requireToolError(t, callTool(t, session, editDraftTool, args), errStaleID)
		f.requireNoBridge(t, "an edit from another login")
	})

	t.Run("Partial", func(t *testing.T) {
		f, id := editDraftFixture(t, true)
		var audit auditLog
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, audit.Auditor(), authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		args := editDraftArgs(id, draftSubject, draftText)
		set := func(change func()) {
			f.mu.Lock()
			change()
			f.mu.Unlock()
		}
		// quiet requires no further command, so nothing is repeated.
		quiet := func() {
			t.Helper()
			time.Sleep(100 * time.Millisecond)
			f.requireNoBridge(t, "a repeated write")
		}

		// A lost or refused APPEND completion is unknown, a refusal before
		// the final byte stored nothing, and either way the original is
		// never moved. Croton drops the connection.
		for _, reply := range []string{"drop", "NO"} {
			set(func() { f.appendReply = reply })
			requireEdit(t, callTool(t, session, editDraftTool, args), bridge.OutcomeUnknown, bridge.OutcomeNotAttempted, "")
			_, conn := f.requireEditWire(t, 1)
			if reply == "NO" {
				f.requireEnded(t, conn)
			}
			quiet()
		}
		set(func() { f.appendReply = "hang" })
		requireEdit(t, callTool(t, session, editDraftTool, args), bridge.OutcomeUnknown, bridge.OutcomeNotAttempted, "")
		_, conn := f.requireEditWire(t, 1)
		f.requireEnded(t, conn)
		set(func() { f.appendReply = "early" })
		requireEdit(t, callTool(t, session, editDraftTool, args), bridge.DraftNotSaved, bridge.OutcomeNotAttempted, "")
		_, conn = f.requireEditWire(t, 0)
		f.requireEnded(t, conn)
		set(func() { f.appendReply = "" })

		// A guard that refuses the APPEND's final byte leaves it incomplete.
		// Both read-write SELECTs of Drafts are dispatched before it.
		guarded, dispatches := countedEndpoint(t, f, 3, authorizeGroupToken)
		requireToolError(t, callTool(t, seenClient(t, guarded, "organize.test", "2026-07-28"), editDraftTool, args), errAccessDenied)
		f.requireEnded(t, func() int { _, conn := f.requireEditWire(t, 0); return conn }())
		if dispatches.Load() != 4 {
			t.Fatal("the guard did not decide the final byte")
		}
		quiet()

		// After the tagged OK, the replacement is reported saved and the
		// original's disposition separately: a denied MOVE is never sent, and
		// a refused or lost one is unknown and never repeated.
		guarded, dispatches = countedEndpoint(t, f, 5, authorizeGroupToken)
		requireEdit(t, callTool(t, seenClient(t, guarded, "organize.test", "2026-07-28"), editDraftTool, args), "accepted", bridge.OutcomeNotAttempted, errAccessDenied)
		f.requireEditWire(t, 1, f.editRechecks()...)
		if dispatches.Load() != 6 {
			t.Fatal("the guard did not decide the MOVE")
		}
		quiet()

		// Bridge can move the original and still answer NO, so a refused
		// MOVE leaves the original's place unknown.
		set(func() { f.moveReply = "NO" })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeUnknown, errUnavailable)
		f.requireEditWire(t, 1, f.editMoved()...)
		quiet()
		set(func() { f.moveReply = "drop" })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeUnknown, errUnavailable)
		f.requireEditWire(t, 1, f.editMoved()...)
		quiet()
		set(func() { f.moveReply = "hang" })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeUnknown, errTimedOut)
		_, conn = f.requireEditWire(t, 1, f.editMoved()...)
		f.requireEnded(t, conn)
		quiet()
		// Gluon answers a bare OK, with no COPYUID, when the original left
		// Drafts before the MOVE reached it, so its place is unknown too.
		set(func() { f.moveReply = "bare" })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeUnknown, errUnavailable)
		f.requireEditWire(t, 1, f.editMoved()...)
		quiet()
		set(func() { f.moveReply = "" })

		// The roles, the source and Trash are checked again after the tagged
		// OK. A changed role, a vanished original or a copy now in Trash is
		// not moved.
		set(func() { f.afterAppend = func() { f.listing = draftListing } })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeRefused, errUnsupported)
		f.requireEditWire(t, 1, f.editRechecks()...)
		set(func() { f.listing, f.afterAppend = editDraftListing, func() { f.expunged = true } })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeRefused, errStaleID)
		f.requireEditWire(t, 1, f.trashCheck()...)
		set(func() { f.expunged, f.afterAppend = false, func() { f.trashCopy = true } })
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeRefused, errUnsupported)
		f.requireEditWire(t, 1, f.trashCheck()[:2]...)
		set(func() { f.trashCopy, f.afterAppend = false, nil })
		quiet()

		// The next call is a fresh edit with its own single APPEND and MOVE.
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)
		if strings.Contains(audit.String(), ".test") || strings.Contains(audit.String(), "Entw") || strings.Contains(audit.String(), "Papierkorb") {
			t.Fatalf("audit carried mail content: %s", audit.String())
		}
	})

	// The new ID reopens the edited draft, never the one selected, whatever
	// became of the original.
	t.Run("Reopen", func(t *testing.T) {
		var server *testkit.Server
		// copied, when positive, is the APPEND count from which Trash also
		// holds the last original saved, as another client's copy would.
		var copied atomic.Int32
		examined := func() {
			appended := server.Appended()
			if want := int(copied.Load()); want == 0 || len(appended) < want {
				return
			}
			if _, err := server.InsertMessage("Papierkorb", testkit.MessageSeed{Body: appended[len(appended)-2]}); err != nil {
				t.Error(err)
			}
			copied.Store(0)
		}
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Move: true, UIDPlus: true, MaxAppendBytes: 4096, BeforeExamine: examined, Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX"},
			{Name: "Entw&APw-rfe", Attributes: []string{`\Drafts`}, UIDValidity: 9100},
			{Name: "Papierkorb", Attributes: []string{`\Trash`}},
		}}})
		requireForwardSetup(t, err)
		t.Cleanup(func() { _ = server.Close() })
		// A draft's From needs a login that is a mailbox.
		config := integrationConfig(t, server, bridge.BoundsPatch{})
		config.IMAP.CredentialCommand = plainForwardFixture(t).config.IMAP.CredentialCommand
		adapter, err := bridge.NewAdapter(config)
		requireForwardSetup(t, err)
		t.Cleanup(func() { _ = adapter.Close() })
		session := organizeStdio(t, adapter, nil)

		cases := []struct {
			original, code string
			arrange        func(uid string)
		}{
			{bridge.OutcomeApplied, "", func(string) {}},
			// Bridge refuses the MOVE.
			{bridge.OutcomeUnknown, errUnavailable, func(uid string) {
				_, err := server.InjectFault(testkit.MutationFault{Command: "UID MOVE", UIDs: uid, Refuse: true})
				requireForwardSetup(t, err)
			}},
			// Croton refuses it, for a copy in Trash since the APPEND.
			{bridge.OutcomeRefused, errUnsupported, func(string) { copied.Store(int32(len(server.Appended()) + 1)) }},
		}
		for index, tc := range cases {
			// Each case saves its original, then its replacement.
			input := uint32(2*index + 1)
			saved := requireReceipt(t, callTool(t, session, createDraftTool, receiptArgs("Same subject", "Original version")))
			tc.arrange(fmt.Sprint(input))
			edited := fmt.Sprintf("Edited version %d", index)
			id := requireEditReceipt(t, callTool(t, session, editDraftTool, editReceiptArgs(saved, "Same subject", edited)), tc.original, tc.code)
			var message getMessageResult
			callJSON(t, session, "get_message", map[string]any{"messageId": id}, &message)
			if id == saved || message.Mailbox != "Entwürfe" || message.UIDValidity != 9100 || message.UID != input+1 ||
				message.Headers.Subject != "Same subject" || strings.TrimSpace(message.Text) != edited {
				t.Fatalf("reopened replacement %d = %s UID %d, body %q", index, message.Mailbox, message.UID, message.Text)
			}
		}
		if appended := len(server.Appended()); appended != 2*len(cases) {
			t.Fatalf("%d drafts appended, want one per save and per edit", appended)
		}
	})

	// Over HTTP the ID needs mail.read beside the edit grant alone, before the
	// write slot, before Bridge and before the ID is returned.
	t.Run("ReceiptAccess", func(t *testing.T) {
		f, original := editDraftFixture(t, true)
		const replaces, both = "mail.organize.replace_drafts", "mail.read,mail.organize.replace_drafts"
		settings := owneroauth.Settings{RemoteWrites: true}
		// Bearer checks past the first passes, when it is not negative, see
		// only the grants narrowed names.
		var narrowed atomic.Value
		var passes, checks atomic.Int32
		narrow := func(left string, after int32) {
			narrowed.Store(left)
			checks.Store(0)
			passes.Store(after)
		}
		narrow("", -1)
		access := func(token string) (owneroauth.BearerAccess, bool) {
			if after := passes.Load(); checks.Add(1) > after && after >= 0 {
				token = narrowed.Load().(string)
			}
			return grantAccess(settings)(token)
		}
		var audit auditLog
		server := httpEndpoint(t, f.store.adapter, settings, nil, "", nil, audit.Auditor(), access, 10*time.Second)
		editor := seenClient(t, server, replaces, "2026-07-28")
		reader := seenClient(t, server, both, "2026-07-28")
		plain, args := editDraftArgs(original, draftSubject, draftText), editReceiptArgs(original, draftSubject, draftText)

		requireToolError(t, callTool(t, editor, editDraftTool, args), errAccessDenied)
		if want := `{"event":"tool_call","tool":"edit_draft","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
			t.Fatalf("audit = %q, want %q", audit.String(), want)
		}
		// Malformed arguments keep their own refusal.
		for key, value := range map[string]any{"to": []string{}, "attachments": []any{map[string]any{"keep": ""}}, "from": "", "mailbox": draftsMailbox} {
			malformed := editReceiptArgs(original, draftSubject, draftText)
			malformed[key] = value
			requireToolError(t, callTool(t, editor, editDraftTool, malformed), errInvalidArgument)
		}

		// HTTP and dispatch check the bearer first. One that loses either
		// grant, or lapses, by the handler's check, by the login read's session
		// or by the edit's own is refused right there, before any command.
		for _, left := range []string{replaces, "mail.read", "revoked.test"} {
			for after := int32(2); after <= 4; after++ {
				narrow(left, after)
				requireToolError(t, callTool(t, reader, editDraftTool, args), errAccessDenied)
				if checked := checks.Load(); checked != after+1 {
					t.Fatalf("with %s left after %d checks, the edit was refused by check %d", left, after, checked)
				}
			}
		}
		narrow("", -1)
		f.requireNoBridge(t, "returnId without both grants")

		// The refusal does not wait on the write slot, which another edit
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
			result, _ := reader.CallTool(context.Background(), &mcp.CallToolParams{Name: editDraftTool, Arguments: plain})
			saved <- result
		}()
		waitFor(t, entered, "the first edit reaching Bridge")
		contended := callTool(t, editor, editDraftTool, args)
		busy := callTool(t, editor, editDraftTool, plain)
		close(reply)
		result := <-saved
		requireToolError(t, contended, errAccessDenied)
		requireToolError(t, busy, errBusy)
		if result == nil {
			t.Fatal("the first edit failed")
		}
		requireEdit(t, result, "accepted", bridge.OutcomeApplied, "")
		f.locked(func() { f.afterAppend = nil })
		f.requireEditWire(t, 1, f.editMoved()...)

		// Without returnId the edit grant alone still edits.
		requireEdit(t, callTool(t, editor, editDraftTool, plain), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)

		id := requireEditReceipt(t, callTool(t, reader, editDraftTool, args), bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)

		// Losing either grant once Bridge has both writes withholds only the ID.
		for _, left := range []string{replaces, "mail.read"} {
			narrow("", -1)
			f.locked(func() { f.afterMove = func() { narrow(left, 0) } })
			requireEdit(t, callTool(t, reader, editDraftTool, args), "accepted", bridge.OutcomeApplied, "")
			f.requireEditWire(t, 1, f.editMoved()...)
		}
		if strings.Contains(audit.String(), id) || strings.Contains(audit.String(), original) {
			t.Fatal("audit carried an identifier")
		}
	})

	// Only a usable APPENDUID on a tagged OK gives an ID, and only that OK lets
	// the original move. Nothing is repeated.
	t.Run("ReceiptFallback", func(t *testing.T) {
		f, id := editDraftFixture(t, true)
		session := organizeStdio(t, f.store.adapter, nil)
		for _, tc := range []struct{ reply, replacement, original string }{
			{"OK done", "accepted", bridge.OutcomeApplied},
			{"OK [APPENDUID 42 0] done", "accepted", bridge.OutcomeApplied},
			{"OK [APPENDUID 0 9] done", "accepted", bridge.OutcomeApplied},
			{"early", bridge.DraftNotSaved, bridge.OutcomeNotAttempted},
			{"NO", bridge.OutcomeUnknown, bridge.OutcomeNotAttempted},
			{"OK [APPENDUID 42 nine] done", bridge.OutcomeUnknown, bridge.OutcomeNotAttempted},
			{"drop", bridge.OutcomeUnknown, bridge.OutcomeNotAttempted},
		} {
			f.locked(func() { f.appendReply = tc.reply })
			requireEdit(t, callTool(t, session, editDraftTool, editReceiptArgs(id, draftSubject, draftText)), tc.replacement, tc.original, "")
			literals, after := 1, []string(nil)
			if tc.reply == "early" {
				literals = 0
			}
			if tc.replacement == "accepted" {
				after = f.editMoved()
			}
			f.requireEditWire(t, literals, after...)
		}
		time.Sleep(100 * time.Millisecond)
		f.requireNoBridge(t, "an edit without a receipt")
	})

	// Absent and false keep the two outcomes alone though Bridge reports a UID.
	t.Run("ReceiptInput", func(t *testing.T) {
		f, id := editDraftFixture(t, true)
		session := organizeStdio(t, f.store.adapter, nil)
		args := editDraftArgs(id, draftSubject, draftText)
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)
		args["returnId"] = false
		requireEdit(t, callTool(t, session, editDraftTool, args), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)
		for _, value := range []any{nil, "true"} {
			args["returnId"] = value
			requireToolError(t, callTool(t, session, editDraftTool, args), errInvalidArgument)
		}
		f.requireNoBridge(t, "a returnId that is not a boolean")
	})

	// The check before the write slot stays linear in the arguments, where
	// checkEditDraft compares every pair of an object's keys.
	t.Run("ReceiptBound", func(t *testing.T) {
		var keys strings.Builder
		for index := range 3000 {
			fmt.Fprintf(&keys, `,"k%d":1`, index)
		}
		many := keys.String()
		for name, args := range map[string]string{
			"true":        `{"messageId":"id","subject":"","text":"","returnId":true` + many + `}`,
			"to":          `{"messageId":"id","subject":"","text":"","returnId":true,"to":{` + many[1:] + `}}`,
			"attachments": `{"messageId":"id","subject":"","text":"","returnId":true,"attachments":[{` + many[1:] + `}]}`,
		} {
			started := time.Now()
			checkEditDraft(json.RawMessage(args))
			full, screened := time.Since(started), time.Hour
			for range 3 {
				started = time.Now()
				if validEditReceiptCall([]byte(args)) {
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
