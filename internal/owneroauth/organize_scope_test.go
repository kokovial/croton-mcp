//go:build linux || darwin

package owneroauth

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wevial/croton-mcp/bridge"
)

// organizeSentences is what the terminal approval says of each scope that
// covers all or part of mail.organize, written out rather than read from
// NarrowScopes.
var organizeSentences = map[string]string{
	"mail.organize.labels":         "mark, star and label mail, including marking and starring many messages at once",
	"mail.organize.move":           "move and archive mail, and take it out of Trash or Spam",
	"mail.organize.folders":        "create and rename folders and labels, but not delete them",
	"mail.organize.attachments":    "save attachments as files on the Croton host",
	"mail.organize.forward_drafts": "save a forward, with its attachments, as a draft and list your sender addresses",
	"mail.organize.trash":          "move any mail, drafts included, to Trash and report it as spam",
	"mail.organize.delete_folders": "delete empty folders, and delete labels, which removes them from every message",
	"mail.organize.replace_drafts": "replace or discard a draft, which moves the original to Trash",
	"mail.organize":                "do all of the above, including the destructive actions: trash, report spam, delete folders and labels, replace and discard drafts",
}

// requireSentences requires display to carry the sentence of each scope in
// requested once and no other organize sentence, and what mail.organize covers
// right above its own.
func requireSentences(t *testing.T, display, requested string) {
	t.Helper()
	for scope, sentence := range organizeSentences {
		want := 0
		if slices.Contains(strings.Fields(requested), scope) {
			want = 1
		}
		if got := strings.Count(display, scope+" lets this client "+sentence+".\n"); got != want || strings.Count(display, scope+" lets this client ") != want {
			t.Fatalf("the approval of %q says what %s allows %d times, want %d:\n%s", requested, scope, got, want, display)
		}
	}

	if !slices.Contains(strings.Fields(requested), ScopeOrganize) {
		if strings.Contains(display, "mail.organize covers:") {
			t.Fatalf("the approval of %q lists all of mail.organize:\n%s", requested, display)
		}
		return
	}
	_, above, _ := strings.Cut(display, "mail.organize covers:\n")
	above, _, _ = strings.Cut(above, "mail.organize lets this client ")
	want := []string{"  - create drafts and list your sender addresses"}
	for scope, sentence := range organizeSentences {
		if scope != ScopeOrganize {
			want = append(want, "  - "+sentence)
		}
	}
	slices.Sort(want)
	if got := slices.Sorted(strings.Lines(above)); strings.Join(got, "") != strings.Join(want, "\n")+"\n" {
		t.Fatalf("mail.organize covers %q, want %q", got, want)
	}
}

// A client that names a narrower scope, or mail.organize, pairs only at the
// terminal, which says what each requested scope allows, and its grant
// dispatches under that scope alone.
func TestOrganizeScopePair(t *testing.T) {
	requireDispatch := func(t *testing.T, a *Authority, token, granted string) {
		t.Helper()
		for _, scope := range append(slices.Collect(maps.Keys(organizeSentences)), ScopeRead, ScopeSend, ScopeDraft) {
			sent := false
			admitted := a.DispatchWrite(scope, token, func() { sent = true })
			if want := scope == granted; admitted != want || sent != want {
				t.Fatalf("a %q grant dispatching under %s: admitted %t, sent %t", granted, scope, admitted, sent)
			}
		}
	}

	for scope := range organizeSentences {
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
			p := f.connectDraft(t, true, requested)
			stop, err := f.a.ListenOwner(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			display := new(bytes.Buffer)
			if err := Terminal(t.Context(), filepath.Dir(f.a.db.Path()), "approve", struct {
				io.Reader
				io.Writer
			}{strings.NewReader(p.comparison + "\n"), display}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(display.String(), "Requested scopes: "+requested+"\n") {
				t.Fatal("the approval does not name the requested scopes")
			}
			requireSentences(t, display.String(), requested)
			pair := f.collect(t, p)
			requireScope(t, f.a, pair, requested)
			requireDispatch(t, f.a, pair.Access, scope)
		})
	}

	on, off := Defaults(), Defaults()
	on.SetWrites(bridge.WritesConfig{})
	off.SetWrites(bridge.WritesConfig{Enabled: new(false)})

	t.Run("Every scope", func(t *testing.T) {
		dir := privateDir(t)
		every := ScopeRead + " " + strings.Join(slices.Sorted(maps.Keys(organizeSentences)), " ") + " " + ScopeDraft
		_, _, display := terminalPair(t, openTest(t, dir, on), dir, every)
		requireSentences(t, display, every)
	})

	// A narrower grant never widens, writes off leaves it only read, and
	// writes on restores it.
	t.Run("Writes off", func(t *testing.T) {
		for scope := range organizeSentences {
			if scope == ScopeOrganize {
				continue
			}
			dir := privateDir(t)
			a := openTest(t, dir, on)
			requested := ScopeRead + " " + scope
			client, pair := PairFixture(t, a, requested)
			for wider := range organizeSentences {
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
				t.Fatalf("%s request with writes off returned %d", scope, w.Code)
			}
			if bearer, ok := a.Access(pair.Access); !ok || !bearer.Scopes.ExactOne(ScopeRead) {
				t.Fatalf("%s outlived writes", scope)
			}
			requireDispatch(t, a, pair.Access, "")
			requireInvalidScope(t, a, client, pair, scope)
			pair = rotate(t, a, client, pair, ScopeRead)
			rotate(t, reopenTest(t, a, dir, on), client, pair, requested)
		}
	})
}
