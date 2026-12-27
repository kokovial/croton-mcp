//go:build linux || darwin

package owneroauth

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/wevial/croton-mcp/bridge"
)

const draftCallback = "https://client.test/callback"

// newDraftFixture serves with every mail scope requestable and callback as
// the redirect that private approval may grant drafts to.
func newDraftFixture(t *testing.T, callback string) *tailnetFixture {
	t.Helper()
	settings := Defaults()
	settings.SetWrites(bridge.WritesConfig{})
	settings.RemoteForward = true
	settings.Tailnet.DraftCallback = callback
	return newTailnetFixture(t, settings)
}

// connect registers a client with redirects, asks for scope and reaches the
// comparison code, or returns nil with the status that refused the request.
func (f *tailnetFixture) connect(t *testing.T, redirects []string, redirect, scope string) (*tailnetPending, int) {
	t.Helper()
	id := registerClient(t, f.a, registration{Name: "Drafter.test", Redirects: redirects, Grants: []string{"authorization_code", "refresh_token"}})
	q := authorizationQuery(id, redirect)
	q.Set("scope", scope)
	w := publicRequest(f.a, "GET", "/authorize?"+q.Encode(), nil, nil, nil)
	if w.Code != http.StatusOK {
		return nil, w.Code
	}
	p := &tailnetPending{clientID: id, redirect: redirect, cookies: w.Result().Cookies()}
	p.request = renderedRequest.FindStringSubmatch(w.Body.String())[1]
	f.signInRequest(t, p)
	return p, w.Code
}

// connectDraft has the client of the configured callback ask for scope, in a
// new terminal window when window is set.
func (f *tailnetFixture) connectDraft(t *testing.T, window bool, scope string) *tailnetPending {
	t.Helper()
	if window {
		f.a.start()
	}
	p, status := f.connect(t, []string{draftCallback}, draftCallback, scope)
	if p == nil {
		t.Fatalf("request for %q returned %d", scope, status)
	}
	return p
}

// collect continues in the browser that started sign-in and redeems the code.
func (f *tailnetFixture) collect(t *testing.T, p *tailnetPending) tokenPair {
	t.Helper()
	w := publicRequest(f.a, "POST", "/owner/finish", p.finishForm(), p.cookies, nil)
	location, err := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusSeeOther || err != nil || !strings.HasPrefix(location.String(), p.redirect+"?") {
		t.Fatalf("finish returned %d", w.Code)
	}
	return IssuedPair(t, PostToken(f.a, url.Values{
		"grant_type": {"authorization_code"}, "code": {location.Query().Get("code")}, "client_id": {p.clientID},
		"redirect_uri": {p.redirect}, "resource": {issuer + "/mcp"}, "code_verifier": {verifier},
	}))
}

// requirePrivateRefusal checks that the private page neither lists nor
// approves p, and that its browser collects no code.
func (f *tailnetFixture) requirePrivateRefusal(t *testing.T, p *tailnetPending) {
	t.Helper()
	if status, _ := f.privateRequest(t, "GET", "", nil, "", nil); status != http.StatusForbidden {
		t.Fatalf("private page returned %d", status)
	}
	f.approve(t, p, "approve", http.StatusForbidden)
	// The page refuses a request it does not list, and so does approve itself.
	if f.a.approve(t.Context(), p.request, p.comparison, nil, true) == nil {
		t.Fatal("approved from the tailnet")
	}
	f.finish(t, p, p.finishForm(), p.cookies, http.StatusForbidden)
}

func TestTailnetDraftApproval(t *testing.T) {
	lanes := []struct {
		name   string
		window bool
	}{{"window", true}, {"unattended", false}}

	t.Run("Default", func(t *testing.T) {
		for _, lane := range lanes {
			t.Run(lane.name, func(t *testing.T) {
				f := newDraftFixture(t, "")
				p := f.connectDraft(t, lane.window, ScopeRead)
				f.approve(t, p, "approve", http.StatusOK)
				requireScope(t, f.a, f.collect(t, p), ScopeRead)

				if lane.window {
					p = f.connectDraft(t, true, readDraft)
					if strings.Contains(p.approvePage, "/owner/approve") {
						t.Fatal("offered private approval")
					}
					f.requirePrivateRefusal(t, p)
				} else if p, status := f.connect(t, []string{draftCallback}, draftCallback, readDraft); p != nil || status != http.StatusForbidden {
					t.Fatalf("draft request returned %d", status)
				}
			})
		}
	})

	t.Run("Flow", func(t *testing.T) {
		for _, lane := range lanes {
			for _, scope := range []string{readDraft, ScopeDraft + " " + ScopeRead} {
				t.Run(lane.name+" "+scope, func(t *testing.T) {
					f := newDraftFixture(t, draftCallback)
					p := f.connectDraft(t, lane.window, scope)
					if !strings.Contains(p.approvePage, "<code>"+f.private+"/owner/approve</code>") {
						t.Fatal("public page does not offer private approval")
					}
					status, page := f.privateRequest(t, "GET", "", nil, "", nil)
					if status != http.StatusOK || !strings.Contains(page, `name="request" value="`+p.request+`"`) || strings.Contains(page, p.comparison) {
						t.Fatal("private review page")
					}
					f.approve(t, p, "approve", http.StatusOK)
					requireScope(t, f.a, f.collect(t, p), readDraft)
				})
			}
		}
	})

	t.Run("Refuse", func(t *testing.T) {
		only := []string{draftCallback}
		type refusal struct {
			name      string
			redirects []string
			redirect  string
			scope     string
		}
		tests := []refusal{
			{"draft alone", only, draftCallback, ScopeDraft},
			{"extra organize", only, draftCallback, readDraft + " " + ScopeOrganize},
			{"extra send", only, draftCallback, readDraft + " " + ScopeSend},
			{"organize for draft", only, draftCallback, ScopeRead + " " + ScopeOrganize},
			{"second redirect", []string{draftCallback, "https://other.test/callback"}, draftCallback, readDraft},
			{"second redirect first", []string{"https://other.test/callback", draftCallback}, draftCallback, readDraft},
			{"writes off", only, draftCallback, readDraft},
		}
		for name, redirect := range map[string]string{
			"trailing slash": draftCallback + "/", "path case": "https://client.test/Callback", "host case": "https://Client.test/callback",
			"query": draftCallback + "?source=test", "empty query": draftCallback + "?",
		} {
			tests = append(tests, refusal{name, []string{redirect}, redirect, readDraft})
		}
		for _, test := range tests {
			for _, lane := range lanes {
				t.Run(test.name+" "+lane.name, func(t *testing.T) {
					f := newDraftFixture(t, draftCallback)
					// Both lanes refuse the scope itself while writes are off.
					refused := http.StatusForbidden
					if test.name == "writes off" {
						f.a.settings.SetWrites(bridge.WritesConfig{Enabled: new(false)})
						refused = http.StatusBadRequest
					}
					if f.a.privatelyApprovable(registration{Redirects: test.redirects}, test.redirect, strings.Split(test.scope, " ")) {
						t.Fatal("the shared rule allows it")
					}
					// The requested redirect is compared too, not only the registered one.
					if test.redirect != draftCallback && f.a.privatelyApprovable(registration{Redirects: only}, test.redirect, strings.Split(test.scope, " ")) {
						t.Fatal("the shared rule allows another redirect")
					}

					if lane.window {
						f.a.start()
					}
					p, status := f.connect(t, test.redirects, test.redirect, test.scope)
					if !lane.window || refused == http.StatusBadRequest {
						if p != nil || status != refused {
							t.Fatalf("request returned %d, want %d", status, refused)
						}
						if status, _ := f.privateRequest(t, "GET", "", nil, "", nil); status != http.StatusForbidden {
							t.Fatal("private page lists a refused request")
						}
						return
					}
					if p == nil {
						t.Fatalf("terminal request returned %d", status)
					}
					if strings.Contains(p.approvePage, "/owner/approve") {
						t.Fatal("offered private approval")
					}
					f.requirePrivateRefusal(t, p)
				})
			}
		}

		// Every later check follows the decision recorded on the request.
		for _, lane := range lanes {
			t.Run("recorded "+lane.name, func(t *testing.T) {
				f := newDraftFixture(t, draftCallback)
				p := f.connectDraft(t, lane.window, readDraft)
				if lane.window {
					f.a.requests[p.request].private = false
				} else {
					f.a.unattended[p.clientID].request.private = false
				}
				f.signInRequest(t, p)
				if strings.Contains(p.approvePage, "/owner/approve") {
					t.Fatal("offered private approval")
				}
				f.requirePrivateRefusal(t, p)
			})
		}
	})

	t.Run("Decide", func(t *testing.T) {
		for _, lane := range lanes {
			t.Run(lane.name, func(t *testing.T) {
				f := newDraftFixture(t, draftCallback)
				p := f.connectDraft(t, lane.window, readDraft)

				f.write(t, "whois", strings.NewReplacer(`"User":7`, `"User":8`, `"ID":7`, `"ID":8`).Replace(tailnetWhois))
				if status, _ := f.privateRequest(t, "GET", "", nil, "", nil); status != http.StatusForbidden {
					t.Fatal("another user's device saw the request")
				}
				f.approve(t, p, "approve", http.StatusForbidden)
				f.approve(t, p, "deny", http.StatusForbidden)
				f.finish(t, p, p.finishForm(), p.cookies, http.StatusForbidden)
				f.write(t, "whois", tailnetWhois)

				wrong := url.Values{"request": {p.request}, "code": {"INCORRECT"}, "decision": {"approve"}}
				if status, _ := f.privateRequest(t, "POST", "", wrong, f.private, nil); status != http.StatusForbidden {
					t.Fatal("approved with a wrong code")
				}
				f.finish(t, p, p.finishForm(), p.cookies, http.StatusForbidden)

				f.approve(t, p, "deny", http.StatusOK)
				f.requirePrivateRefusal(t, p)

				p = f.connectDraft(t, lane.window, readDraft)
				f.offset.Add(int64(requestLifetime))
				f.requirePrivateRefusal(t, p)

				// An approval covers its own connection and no later one.
				first := f.connectDraft(t, lane.window, readDraft)
				f.approve(t, first, "approve", http.StatusOK)
				requireScope(t, f.a, f.collect(t, first), readDraft)
				again := authorizationQuery(first.clientID, draftCallback)
				again.Set("scope", readDraft)
				if w := publicRequest(f.a, "GET", "/authorize?"+again.Encode(), nil, nil, nil); w.Code != http.StatusForbidden {
					t.Fatal("an approved registration started another request")
				}
				second := f.connectDraft(t, lane.window, readDraft)
				f.finish(t, second, second.finishForm(), second.cookies, http.StatusForbidden)
				crossed := url.Values{"request": {second.request}, "code": {first.comparison}, "decision": {"approve"}}
				if status, _ := f.privateRequest(t, "POST", "", crossed, f.private, nil); status != http.StatusForbidden {
					t.Fatal("approved with an earlier connection's code")
				}
				f.finish(t, second, second.finishForm(), second.cookies, http.StatusForbidden)
				f.approve(t, second, "approve", http.StatusOK)
				requireScope(t, f.a, f.collect(t, second), readDraft)
			})
		}
	})

	t.Run("Wording", func(t *testing.T) {
		const (
			draftText  = "can read mail and create drafts. It cannot send, move or delete mail."
			readButton = `value="approve">Approve read access</button>`
		)
		for _, lane := range lanes {
			t.Run(lane.name, func(t *testing.T) {
				f := newDraftFixture(t, draftCallback)
				p := f.connectDraft(t, lane.window, readDraft)
				_, review := f.privateRequest(t, "GET", "", nil, "", nil)
				for name, page := range map[string]string{"public": p.approvePage, "private": review, "result": f.approve(t, p, "approve", http.StatusOK)} {
					if strings.Count(page, draftText) != 1 || strings.Contains(strings.ToLower(page), "read access") {
						t.Errorf("%s page does not describe a draft grant", name)
					}
				}

				p = f.connectDraft(t, lane.window, ScopeRead)
				_, review = f.privateRequest(t, "GET", "", nil, "", nil)
				pages := []struct{ name, body, want string }{
					{"public", p.approvePage, "To approve read access from a browser on your tailnet instead, open <code>" + f.private},
					{"private", review, "<h1>Approve read access</h1>"},
					{"private form", review, readButton},
					{"result", f.approve(t, p, "approve", http.StatusOK), "<h1>Read access approved</h1>"},
				}
				if !lane.window {
					pages[0].want = "Open <code>" + f.private + "/owner/approve</code> in a browser on another of your tailnet devices."
				}
				for _, page := range pages {
					if !strings.Contains(page.body, page.want) || strings.Contains(page.body, "draft") {
						t.Errorf("%s page changed for a read-only request", page.name)
					}
				}
			})
		}

		// Listed together, each request keeps its own wording.
		f := newDraftFixture(t, draftCallback)
		read, draft := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, readDraft)
		_, review := f.privateRequest(t, "GET", "", nil, "", nil)
		forms := strings.Split(review, "</form>")
		form := func(p *tailnetPending) string {
			return forms[slices.IndexFunc(forms, func(form string) bool { return strings.Contains(form, p.request) })]
		}
		if strings.Contains(review, "<h1>Approve read access</h1>") ||
			!strings.Contains(form(read), readButton) || strings.Contains(form(read), draftText) ||
			strings.Contains(form(draft), readButton) || !strings.Contains(form(draft), draftText) {
			t.Error("private page mixes the wording of two requests")
		}
	})
}
