//go:build linux || darwin

package owneroauth

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wevial/croton-mcp/bridge"
)

// A client that names mail.send or one of its two narrower scopes pairs only
// at the terminal, which says what each requested scope allows, and its grant
// dispatches under that scope alone. The narrower scopes exist only while
// sending is configured and are never advertised.
func TestSendScopePair(t *testing.T) {
	const (
		messages    = "send, reply and forward as you, including attachments and saved drafts"
		unsubscribe = "leave mailing lists for you, by a web request or an email, which Croton cannot undo"

		messagesLine    = "mail.send.messages lets this client " + messages + ".\n"
		unsubscribeLine = "mail.send.unsubscribe lets this client " + unsubscribe + ".\n"
		sendBlock       = "mail.send covers:\n  - " + messages + "\n  - " + unsubscribe + "\n" +
			"mail.send lets this client do both, including the destructive action: unsubscribe.\n"
	)
	scopes := []string{"mail.send.messages", "mail.send.unsubscribe", ScopeSend}
	requireDispatch := func(t *testing.T, a *Authority, token, granted string) {
		t.Helper()
		for _, scope := range append([]string{ScopeRead, ScopeOrganize, ScopeDraft}, scopes...) {
			sent := false
			admitted := a.DispatchWrite(scope, token, func() { sent = true })
			if want := scope == granted; admitted != want || sent != want {
				t.Fatalf("a %q grant dispatching under %s: admitted %t, sent %t", granted, scope, admitted, sent)
			}
		}
	}
	// requireSend requires the approval of requested to say exactly want of
	// mail.send and its narrower scopes, and the right things of mail.organize.
	requireSend := func(t *testing.T, display, requested, want string) {
		t.Helper()
		said := ""
		for line := range strings.Lines(display) {
			if !strings.HasPrefix(line, "Requested scopes: ") {
				said += line
			}
		}
		if strings.Count(said, want) != 1 || strings.Contains(strings.Replace(said, want, "", 1), "mail.send") {
			t.Fatalf("the approval of %q says %q, want once and alone %q", requested, said, want)
		}
		requireSentences(t, display, requested)
	}

	for scope, want := range map[string]string{
		"mail.send.messages":    messagesLine,
		"mail.send.unsubscribe": unsubscribeLine,
		"mail.send":             sendBlock,
	} {
		t.Run(scope, func(t *testing.T) {
			// Even the callback that private approval may grant drafts to
			// gets neither lane of the private page.
			f := newDraftFixture(t, draftCallback)
			requested := ScopeRead + " " + scope
			all := []string{scope, requested, readDraft + " " + scope}
			for _, scopes := range all {
				if p, status := f.connect(t, []string{draftCallback}, draftCallback, scopes); p != nil || status != http.StatusForbidden {
					t.Fatalf("unattended request for %q returned %d", scopes, status)
				}
			}
			for _, scopes := range all {
				p := f.connectDraft(t, true, scopes)
				if strings.Contains(p.approvePage, "/owner/approve") {
					t.Fatalf("offered private approval for %q", scopes)
				}
				f.requirePrivateRefusal(t, p)
			}

			f = newDraftFixture(t, draftCallback)
			pair, _, display := terminalPair(t, f.a, filepath.Dir(f.a.db.Path()), requested)
			if !strings.Contains(display, "Requested scopes: "+requested+"\n") {
				t.Fatal("the approval does not name the requested scopes")
			}
			requireSend(t, display, requested, want)
			requireScope(t, f.a, pair, requested)
			requireDispatch(t, f.a, pair.Access, scope)
		})
	}

	on := Defaults()
	on.SetWrites(bridge.WritesConfig{})
	on.RemoteForward = true
	noSMTP, noWrites := on, on
	noSMTP.RemoteForward = false
	noWrites.SetWrites(bridge.WritesConfig{Enabled: new(false)})

	t.Run("Every scope", func(t *testing.T) {
		dir := privateDir(t)
		a := openTest(t, dir, on)
		for requested, want := range map[string]string{
			"mail.send.unsubscribe mail.read mail.send.messages":                            messagesLine + unsubscribeLine,
			"mail.send mail.send.messages mail.send.unsubscribe":                            messagesLine + unsubscribeLine + sendBlock,
			"mail.read mail.send mail.organize mail.organize.trash":                         sendBlock,
			"mail.read mail.draft mail.send.messages mail.organize.labels mail.organize":    messagesLine,
			"mail.read mail.organize.trash mail.send.unsubscribe mail.organize.attachments": unsubscribeLine,
		} {
			_, _, display := terminalPair(t, a, dir, requested)
			requireSend(t, display, requested, want)
		}
	})

	t.Run("Metadata", func(t *testing.T) {
		a := openTest(t, privateDir(t), on)
		for _, path := range []string{AuthorizationMetadataPath(""), ResourceMetadataPath("")} {
			w := httptest.NewRecorder()
			a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, issuer+path, nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"mail.send"`) || strings.Contains(w.Body.String(), "mail.send.") {
				t.Fatalf("metadata at %s (HTTP %d) = %s", path, w.Code, w.Body.String())
			}
		}
	})

	// Without sending configured no such scope can be requested and a grant is
	// left only its reads, until sending returns.
	t.Run("Sending off", func(t *testing.T) {
		for label, off := range map[string]Settings{"SMTP": noSMTP, "writes": noWrites} {
			for _, scope := range scopes {
				dir := privateDir(t)
				a := openTest(t, dir, on)
				requested := ScopeRead + " " + scope
				client, pair := PairFixture(t, a, requested)
				for _, wider := range scopes {
					if wider != scope {
						requireInvalidScope(t, a, client, pair, wider)
					}
				}
				pair = rotate(t, a, client, pair, requested)

				a = reopenTest(t, a, dir, off)
				a.start()
				query := authorizationQuery(registerClient(t, a, registration{Redirects: []string{nativeRedirect}}), nativeRedirect)
				query.Set("scope", requested)
				if w := publicRequest(a, "GET", "/authorize?"+query.Encode(), nil, nil, nil); w.Code != http.StatusBadRequest {
					t.Fatalf("%s request without %s returned %d", scope, label, w.Code)
				}
				if bearer, ok := a.Access(pair.Access); !ok || !bearer.Scopes.ExactOne(ScopeRead) {
					t.Fatalf("%s outlived %s", scope, label)
				}
				requireDispatch(t, a, pair.Access, "")
				requireInvalidScope(t, a, client, pair, scope)
				pair = rotate(t, a, client, pair, ScopeRead)
				a = reopenTest(t, a, dir, on)
				pair = rotate(t, a, client, pair, requested)
				requireDispatch(t, a, pair.Access, scope)
			}
		}
	})
}
