//go:build linux || darwin

package owneroauth

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wevial/croton-mcp/bridge"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/net/html"
)

const broadScopes = "mail.read mail.organize mail.send"

// The page offers these permissions for mail.organize and mail.send, written
// out rather than read from NarrowScopes.
var (
	keptScopes = []string{
		"mail.draft", "mail.organize.labels", "mail.organize.move", "mail.organize.folders",
		"mail.organize.attachments", "mail.organize.forward_drafts", "mail.send.messages",
	}
	destructiveScopes = []string{
		"mail.organize.trash", "mail.organize.delete_folders", "mail.organize.replace_drafts", "mail.send.unsubscribe",
	}
)

type checkbox struct {
	name, label       string
	checked, disabled bool
}

// checkboxes returns the page's checkboxes in order with their label text.
func checkboxes(t *testing.T, page string) []checkbox {
	t.Helper()
	root, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	var boxes []checkbox
	for label := range root.Descendants() {
		if label.Data != "label" {
			continue
		}
		var box *checkbox
		var text strings.Builder
		for n := range label.Descendants() {
			if n.Type == html.TextNode {
				text.WriteString(n.Data)
			}
			if n.Data != "input" {
				continue
			}
			box = new(checkbox)
			for _, attr := range n.Attr {
				switch attr.Key {
				case "name":
					box.name = attr.Val
				case "checked":
					box.checked = true
				case "disabled":
					box.disabled = true
				}
			}
		}
		if box == nil {
			t.Fatal("a label without a checkbox")
		}
		box.label = strings.TrimSpace(text.String())
		boxes = append(boxes, *box)
	}
	return boxes
}

// selection is the form a browser posts with scopes turned on.
func (p *tailnetPending) selection(scopes ...string) url.Values {
	form := url.Values{"request": {p.request}, "choice": {"on"}}
	for _, scope := range scopes {
		form.Set(scope, "on")
	}
	return form
}

// ask opens a window and has a new client ask for scope. It returns the
// request and the first page its browser shows after sign-in.
func (f *tailnetFixture) ask(t *testing.T, scope string) (*tailnetPending, string) {
	t.Helper()
	f.a.start()
	id := registerClient(t, f.a, registration{Name: "Broad\x1b.test", Redirects: []string{nativeRedirect}, Grants: []string{"authorization_code", "refresh_token"}})
	p := f.authorize(t, id, scope)
	w := publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, p.cookies, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("sign-in returned %d", w.Code)
	}
	return p, w.Body.String()
}

// choose submits scopes from the request's browser and keeps what the approval
// page shows.
func (f *tailnetFixture) choose(t *testing.T, p *tailnetPending, scopes ...string) {
	t.Helper()
	w := publicRequest(f.a, "POST", "/owner/signin", p.selection(scopes...), p.cookies, nil)
	comparison, owner := renderedComparison.FindStringSubmatch(w.Body.String()), renderedOwner.FindStringSubmatch(w.Body.String())
	if w.Code != http.StatusOK || comparison == nil || owner == nil {
		t.Fatalf("the choice of %q returned %d", scopes, w.Code)
	}
	p.comparison, p.owner, p.approvePage = comparison[1], owner[1], w.Body.String()
}

// listed returns the one request awaiting approval.
func (f *tailnetFixture) listed(t *testing.T) review {
	t.Helper()
	reviews, ok := f.a.reviews(0)
	if !ok || len(reviews) != 1 {
		t.Fatalf("the terminal lists %d requests, want 1", len(reviews))
	}
	return reviews[0]
}

// terminalApprove approves p in the terminal and returns what that displayed.
func (f *tailnetFixture) terminalApprove(t *testing.T, p *tailnetPending) string {
	t.Helper()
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
	return display.String()
}

// The owner chooses the permissions of a request that asks for mail writes on
// its sign-in page, before the comparison code, and the terminal approves
// exactly that choice.
func TestPermissionChoice(t *testing.T) {
	sentences := maps.Clone(organizeSentences)
	delete(sentences, ScopeOrganize)
	sentences["mail.draft"] = "create drafts and list your sender addresses"
	sentences["mail.send.messages"] = "send, reply and forward as you, including attachments and saved drafts"
	sentences["mail.send.unsubscribe"] = "leave mailing lists for you, by a web request or an email, which Croton cannot undo"

	everyScope := slices.Concat(keptScopes, destructiveScopes)
	without := func(scopes []string, dropped ...string) []string {
		return slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool { return slices.Contains(dropped, scope) })
	}

	t.Run("Offer", func(t *testing.T) {
		p, page := newDraftFixture(t, "").ask(t, broadScopes)
		want := []checkbox{{"", "mail.read lets this client read your mail. It always comes with this request.", true, true}}
		for _, scope := range keptScopes {
			want = append(want, checkbox{scope, scope + " lets this client " + sentences[scope] + ".", true, false})
		}
		for _, scope := range destructiveScopes {
			want = append(want, checkbox{scope, "Destructive: " + scope + " lets this client " + sentences[scope] + ".", false, false})
		}
		if got := checkboxes(t, page); !slices.Equal(got, want) {
			t.Fatalf("offered %+v\nwant %+v", got, want)
		}
		// The form must post what choose submits by hand elsewhere.
		for _, part := range []string{`<form method="post" action="signin" `, `<input type="hidden" name="request" value="` + p.request + `">`,
			`<input type="hidden" name="choice" value="on">`, `<code>&#34;Broad\x1b.test&#34;</code>`, "<code>&#34;" + p.redirect + "&#34;</code>"} {
			if !strings.Contains(page, part) {
				t.Fatalf("the page does not show %s", part)
			}
		}
		if renderedComparison.MatchString(page) || renderedOwner.MatchString(page) {
			t.Fatal("the comparison code or finish proof precedes the choice")
		}
	})

	t.Run("Refuse", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, _ := f.ask(t, "mail.read mail.organize.labels mail.send")
		stranger := f.authorize(t, registerClient(t, f.a, registration{Redirects: []string{nativeRedirect}}), "mail.send")

		repeated := p.selection("mail.send.messages")
		repeated.Add("mail.send.messages", "on")
		off := p.selection()
		off.Set("mail.send.messages", "")
		for name, test := range map[string]struct {
			form    url.Values
			cookies []*http.Cookie
			headers http.Header
			status  int
		}{
			"not asked for":   {p.selection("mail.organize.labels", "mail.organize.trash"), p.cookies, nil, http.StatusBadRequest},
			"draft":           {p.selection("mail.draft"), p.cookies, nil, http.StatusBadRequest},
			"bundle":          {p.selection("mail.send"), p.cookies, nil, http.StatusBadRequest},
			"read":            {p.selection("mail.read"), p.cookies, nil, http.StatusBadRequest},
			"upload":          {p.selection("draft.upload"), p.cookies, nil, http.StatusBadRequest},
			"repeated":        {repeated, p.cookies, nil, http.StatusBadRequest},
			"other value":     {off, p.cookies, nil, http.StatusBadRequest},
			"no cookie":       {p.selection("mail.send.messages"), nil, nil, http.StatusForbidden},
			"another request": {p.selection("mail.send.messages"), stranger.cookies, nil, http.StatusForbidden},
			"another origin":  {p.selection("mail.send.messages"), p.cookies, http.Header{"Origin": {"https://site.test"}}, http.StatusForbidden},
			"no origin":       {p.selection("mail.send.messages"), p.cookies, http.Header{"Origin": nil}, http.StatusForbidden},
		} {
			w := publicRequest(f.a, "POST", "/owner/signin", test.form, test.cookies, test.headers)
			if w.Code != test.status || renderedComparison.MatchString(w.Body.String()) {
				t.Errorf("%s: returned %d, want %d without a code", name, w.Code, test.status)
			}
			if reviews, ok := f.a.reviews(0); !ok || len(reviews) != 0 {
				t.Fatalf("%s: a refused choice reached the terminal", name)
			}
		}

		// Its code and finish proof, which no page has shown, grant nothing yet.
		pending := pendingRequest(t, f.a, p.clientID)
		if f.a.approve(t.Context(), "", pending.comparison, []string{pending.listing}, false) == nil || storedDeliveries(t, f.a) != 0 {
			t.Fatal("approved a request without a choice")
		}
		if _, err := f.a.finish(pending.owner, pending.browser); err == nil {
			t.Fatal("collected a request without a choice")
		}
	})

	t.Run("WriteOnly", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, page := f.ask(t, "mail.organize mail.send")
		if strings.Contains(page, ScopeRead) || len(checkboxes(t, page)) != len(everyScope) {
			t.Fatal("offered read to a request without it")
		}
		for name, form := range map[string]url.Values{"nothing": p.selection(), "read": p.selection(ScopeRead, "mail.draft")} {
			if w := publicRequest(f.a, "POST", "/owner/signin", form, p.cookies, nil); w.Code != http.StatusBadRequest {
				t.Fatalf("a choice of %s returned %d", name, w.Code)
			}
		}
		f.choose(t, p, "mail.send.messages")
		f.terminalApprove(t, p)
		requireScope(t, f.a, f.collect(t, p), "mail.send.messages")
	})

	t.Run("Terminal", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, _ := f.ask(t, broadScopes)
		stop, err := f.a.ListenOwner(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		reviews, err := pendingRequests(t.Context(), filepath.Dir(f.a.db.Path()))
		stop()
		if err != nil || len(reviews) != 0 {
			t.Fatalf("the terminal lists %d requests before the choice: %v", len(reviews), err)
		}

		chosen := []string{"mail.organize.labels", "mail.organize.trash", "mail.send.messages"}
		f.choose(t, p, chosen...)
		display := f.terminalApprove(t, p)
		var allows strings.Builder
		for _, scope := range chosen {
			allows.WriteString(scope + " lets this client " + sentences[scope] + ".\n")
		}
		if !strings.HasPrefix(display, allows.String()+"Self-reported client name: ") ||
			!strings.Contains(display, "\nRequested scopes: mail.read "+strings.Join(chosen, " ")+"\n") {
			t.Fatalf("the terminal shows other permissions than the choice:\n%s", display)
		}
	})

	t.Run("Bound", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, _ := f.ask(t, broadScopes)
		expires := pendingRequest(t, f.a, p.clientID).expires
		f.choose(t, p, "mail.organize.labels")
		displayed := f.listed(t).Listing

		// Only a different choice needs a new listing, also when it returns to
		// one displayed before.
		f.choose(t, p, "mail.organize.labels")
		if f.listed(t).Listing != displayed {
			t.Fatal("the same choice was withdrawn from the terminal")
		}
		for _, scopes := range [][]string{{"mail.organize.trash"}, {"mail.organize.labels"}} {
			f.choose(t, p, scopes...)
			if f.a.approve(t.Context(), "", p.comparison, []string{displayed}, false) == nil || storedDeliveries(t, f.a) != 0 {
				t.Fatal("approved another choice than the terminal displayed")
			}
		}

		// The last submission before the deadline does not move it.
		f.offset.Add(int64(time.Until(expires) - time.Second))
		f.choose(t, p, "mail.organize.move")
		if !pendingRequest(t, f.a, p.clientID).expires.Equal(expires) {
			t.Fatal("a choice moved the request's expiry")
		}
		late := f.listed(t).Listing
		f.offset.Add(int64(time.Second))
		if f.a.approve(t.Context(), "", p.comparison, []string{late}, false) == nil {
			t.Fatal("approved an expired request")
		}
		requireRefused := func(label string) {
			t.Helper()
			if w := publicRequest(f.a, "POST", "/owner/signin", p.selection(everyScope...), p.cookies, nil); w.Code != http.StatusForbidden {
				t.Fatalf("a choice %s returned %d", label, w.Code)
			}
		}
		requireRefused("after expiry")

		p, _ = f.ask(t, broadScopes)
		f.choose(t, p, "mail.organize.move")
		if err := f.a.approve(t.Context(), "", p.comparison, []string{f.listed(t).Listing}, false); err != nil {
			t.Fatal(err)
		}
		requireRefused("after approval")
		requireScope(t, f.a, f.collect(t, p), "mail.read mail.organize.move")
	})

	t.Run("Recompute", func(t *testing.T) {
		f := newDraftFixture(t, "")
		once, _ := f.ask(t, broadScopes)
		f.choose(t, once, keptScopes...)
		want := f.listed(t).Scopes
		f.terminalApprove(t, once)

		p, _ := f.ask(t, broadScopes)
		for _, scopes := range [][]string{keptScopes, {}, without(keptScopes, "mail.organize.labels"), everyScope, keptScopes} {
			f.choose(t, p, scopes...)
		}
		if got := f.listed(t).Scopes; got != want {
			t.Fatalf("chose %q at last, want %q", got, want)
		}
		f.choose(t, p, everyScope...)
		if got := f.listed(t).Scopes; got != broadScopes {
			t.Fatalf("turning every permission back on chose %q", got)
		}
	})

	t.Run("Issue", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, _ := f.ask(t, broadScopes)
		f.choose(t, p, keptScopes...)
		f.terminalApprove(t, p)
		pair := f.collect(t, p)
		want := "mail.read " + strings.Join(keptScopes, " ")

		requireGrant := func(a *Authority) {
			t.Helper()
			requireScope(t, a, pair, want)
			var stored struct{ Scopes []string }
			if err := a.db.View(func(tx *bolt.Tx) error {
				return json.Unmarshal(tx.Bucket([]byte("families")).Bucket(digest(p.clientID)).Get([]byte("current")), &stored)
			}); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(stored.Scopes, " "); got != want {
				t.Fatalf("stored %q, want %q", got, want)
			}
			for _, wider := range []string{broadScopes, ScopeOrganize, ScopeSend, "mail.organize.trash"} {
				requireInvalidScope(t, a, p.clientID, pair, wider)
			}
		}
		requireGrant(f.a)
		pair = rotate(t, f.a, p.clientID, pair, want)
		requireGrant(f.a)

		a := reopenTest(t, f.a, filepath.Dir(f.a.db.Path()), f.a.settings)
		requireGrant(a)
		pair = rotate(t, a, p.clientID, pair, want)
		requireGrant(a)
	})

	t.Run("Overlap", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, page := f.ask(t, "mail.read mail.organize mail.organize.trash mail.send")
		if offers := checkboxes(t, page); strings.Count(page, "mail.organize.trash</code>") != 1 || len(offers) != 1+len(everyScope) {
			t.Fatalf("trash is not offered once among %d permissions", len(offers))
		}
		f.choose(t, p, without(everyScope, "mail.organize.trash")...)
		f.terminalApprove(t, p)
		requireScope(t, f.a, f.collect(t, p), "mail.read mail.send mail.draft mail.organize.labels mail.organize.move mail.organize.folders "+
			"mail.organize.attachments mail.organize.forward_drafts mail.organize.delete_folders mail.organize.replace_drafts")
	})

	t.Run("Complete", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, _ := f.ask(t, broadScopes)
		f.choose(t, p, everyScope...)
		f.terminalApprove(t, p)
		requireScope(t, f.a, f.collect(t, p), broadScopes)
	})

	// The private page may approve each of these scopes when the client asks
	// for no more, but not once the owner's choice leaves no more.
	t.Run("TerminalOnly", func(t *testing.T) {
		for want, chosen := range map[string][]string{ScopeRead: nil, readDraft: {ScopeDraft}} {
			f := newDraftFixture(t, draftCallback)
			p := f.connectDraft(t, true, broadScopes)
			f.choose(t, p, chosen...)
			if got := f.listed(t).Scopes; got != want || strings.Contains(p.approvePage, "/owner/approve") {
				t.Fatalf("private approval offered for %q, reduced to %q", want, got)
			}
			f.requirePrivateRefusal(t, p)
			f.terminalApprove(t, p)
			requireScope(t, f.a, f.collect(t, p), want)
		}
	})

	t.Run("Unchanged", func(t *testing.T) {
		// requireCode requires the comparison code at once, and no choice.
		requireCode := func(t *testing.T, f *tailnetFixture, w *httptest.ResponseRecorder, p *tailnetPending) {
			t.Helper()
			if w.Code != http.StatusOK || !renderedComparison.MatchString(w.Body.String()) || strings.Contains(w.Body.String(), "checkbox") {
				t.Fatalf("sign-in returned %d without the comparison code alone", w.Code)
			}
			if w := publicRequest(f.a, "POST", "/owner/signin", p.selection(), p.cookies, nil); w.Code != http.StatusForbidden {
				t.Fatalf("a choice returned %d", w.Code)
			}
		}

		for _, scope := range []string{ScopeRead, readDraft} {
			for _, window := range []bool{true, false} {
				f := newDraftFixture(t, draftCallback)
				p := f.connectDraft(t, window, scope)
				requireCode(t, f, publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, p.cookies, nil), p)
				if window && f.listed(t).Scopes != scope {
					t.Fatalf("the terminal does not list a request for %q at once", scope)
				}
				f.approve(t, p, "approve", http.StatusOK)
				requireScope(t, f.a, f.collect(t, p), scope)
			}
		}

		f := newUploadFixture(t)
		f.a.start()
		_, client := f.registerUpload(t, uploadRegistration(uploadCallback, ""), nil)
		authorized := publicRequest(f.a, "GET", "/authorize?"+f.uploadQuery(client).Encode(), nil, nil, nil)
		p := &tailnetPending{request: pendingRequest(t, f.a, client).requestID, cookies: authorized.Result().Cookies()}
		requireCode(t, f, publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, p.cookies, nil), p)
		if f.listed(t).Scopes != ScopeUpload {
			t.Fatal("the terminal does not list the upload client at once")
		}

		// A stored grant keeps its bundles.
		on := Defaults()
		on.SetWrites(bridge.WritesConfig{})
		on.RemoteForward = true
		dir := privateDir(t)
		a := openTest(t, dir, on)
		stored, pair := PairFixture(t, a, broadScopes)
		rotate(t, reopenTest(t, a, dir, on), stored, pair, broadScopes)
	})
}
