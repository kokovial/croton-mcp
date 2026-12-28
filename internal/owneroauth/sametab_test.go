//go:build linux || darwin

package owneroauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wevial/croton-mcp/bridge"
	bolt "go.etcd.io/bbolt"
)

const reviewButton = "Review permissions"

var renderedDecision = regexp.MustCompile(`name="review" value="([A-Za-z0-9_-]+)"`)
var renderedReceipt = regexp.MustCompile(`href="` + issuer + `/owner/finish#([A-Za-z0-9_-]+)"`)

// newSameTabFixture serves with draftCallback as the same-tab callback, and
// with draft as the one that private approval may grant drafts to.
func newSameTabFixture(t *testing.T, draft string, audit func(AuditEvent)) *tailnetFixture {
	t.Helper()
	settings := Defaults()
	settings.SetWrites(bridge.WritesConfig{})
	settings.Audit = audit
	settings.Tailnet.DraftCallback = draft
	settings.Tailnet.SameTabCallback = draftCallback
	return newTailnetFixture(t, settings)
}

func (f *tailnetFixture) handoff(t *testing.T, p *tailnetPending) string {
	t.Helper()
	found := regexp.MustCompile(`href="` + regexp.QuoteMeta(f.private) + `/owner/review#([A-Za-z0-9_-]+)"`).FindStringSubmatch(p.approvePage)
	if found == nil {
		t.Fatalf("the public page has no %s button", reviewButton)
	}
	return found[1]
}

func (f *tailnetFixture) review(t *testing.T, form url.Values, status int) string {
	t.Helper()
	resp, body := f.privatePage(t, "POST", "/owner/review", "", form, f.private, nil)
	if resp.StatusCode != status {
		t.Fatalf("private review returned %d, want %d", resp.StatusCode, status)
	}
	return body
}

// open spends p's handoff and returns the proof on its review page.
func (f *tailnetFixture) open(t *testing.T, p *tailnetPending) string {
	t.Helper()
	return renderedDecision.FindStringSubmatch(f.review(t, url.Values{"handoff": {f.handoff(t, p)}}, http.StatusOK))[1]
}

func decided(proof, decision string) url.Values {
	return url.Values{"review": {proof}, "decision": {decision}}
}

// receive approves p on the same-tab path and returns its receipt.
func (f *tailnetFixture) receive(t *testing.T, p *tailnetPending) string {
	t.Helper()
	return renderedReceipt.FindStringSubmatch(f.review(t, decided(f.open(t, p), "approve"), http.StatusOK))[1]
}

// requireNoCode checks that finish refuses form and that no code exists.
func (f *tailnetFixture) requireNoCode(t *testing.T, form url.Values, cookies []*http.Cookie) {
	t.Helper()
	w := publicRequest(f.a, "POST", "/owner/finish", form, cookies, nil)
	if w.Code != http.StatusForbidden || w.Header().Get("Location") != "" {
		t.Errorf("finish returned %d", w.Code)
	}
	if err := f.a.db.View(func(tx *bolt.Tx) error {
		if n := tx.Bucket([]byte("codes")).Stats().KeyN; n != 0 {
			return fmt.Errorf("%d codes issued", n)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

// tab is one browser on real loopback TLS: it keeps cookies, shows one page
// and runs that page's script.
type tab struct {
	client  *http.Client
	address *url.URL
	header  http.Header
	status  int
	page    string
}

// newTab reaches the authority's fixed issuer through a listener on a free port.
func newTab(t *testing.T, f *tailnetFixture) *tab {
	t.Helper()
	public := httptest.NewTLSServer(f.a)
	t.Cleanup(public.Close)
	transport := f.client.Transport.(*http.Transport).Clone()
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if "https://"+address == issuer {
			address = public.Listener.Addr().String()
		}
		return dial(ctx, network, address)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &tab{client: &http.Client{Transport: transport, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// load follows a link, or posts a form from the current page. No request may
// carry a fragment, and a cross-origin post would carry the Origin null.
func (b *tab) load(t *testing.T, reference string, form url.Values) {
	t.Helper()
	target, err := url.Parse(reference)
	if err != nil {
		t.Fatal(err)
	}
	method := "GET"
	if b.address != nil {
		target = b.address.ResolveReference(target)
	}
	if form != nil {
		method = "POST"
	}
	r, err := http.NewRequestWithContext(t.Context(), method, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "null")
		if b.address.Host == target.Host {
			r.Header.Set("Origin", "https://"+b.address.Host)
		}
	}
	resp, err := b.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	b.address, b.header, b.status, b.page = target, resp.Header, resp.StatusCode, string(body)
}

type scriptCall struct {
	Call, Address string
	Fields        map[string]string
}

// run runs the page's script, then submits its form twice as a double tap
// does. It returns what the script did, in order.
func (b *tab) run(t *testing.T) []scriptCall {
	t.Helper()
	type form struct {
		Action string
		Fields [][2]string
	}
	page := struct {
		Hash, Path     string
		Links, Scripts []string
		Forms          []form
	}{Path: b.address.EscapedPath()}
	if b.address.Fragment != "" {
		page.Hash = "#" + b.address.Fragment
	}
	root := parsePage(t, b.page)
	for _, link := range elements(root, "a") {
		href, _ := attribute(link, "href")
		page.Links = append(page.Links, href)
	}
	for _, script := range elements(root, "script") {
		page.Scripts = append(page.Scripts, script.FirstChild.Data)
	}
	for _, n := range elements(root, "form") {
		var rendered form
		rendered.Action, _ = attribute(n, "action")
		for _, input := range elements(n, "input") {
			name, _ := attribute(input, "name")
			value, _ := attribute(input, "value")
			rendered.Fields = append(rendered.Fields, [2]string{name, value})
		}
		page.Forms = append(page.Forms, rendered)
	}
	input, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}

	const driver = `
import {readFileSync} from "node:fs";
import {createContext, runInContext} from "node:vm";

const page = JSON.parse(readFileSync(0, "utf8"));
const calls = [];
const location = {
    hash: page.Hash, pathname: page.Path,
    replace: address => calls.push({Call: "navigate", Address: address}),
};
const history = {replaceState(state, title, address) {
    location.hash = "";
    calls.push({Call: "clear", Address: address});
}};
const forms = (page.Forms ?? []).map(({Action, Fields}) => {
    const elements = (Fields ?? []).map(([name, value]) => ({name, value}));
    return Object.assign(new EventTarget(), {elements, submit: () => calls.push({
        Call: "submit", Address: Action, Fields: Object.fromEntries(elements.map(({name, value}) => [name, value])),
    })});
});
const links = (page.Links ?? []).map(href => ({href}));
const document = {forms, querySelector: () => links[0], getElementById: () => new EventTarget()};
const context = createContext({document, location, history, addEventListener() {}});
for (const script of page.Scripts ?? []) runInContext(script, context);
for (const tap of [1, 2]) {
    if (forms[0]?.dispatchEvent(new Event("submit", {cancelable: true})) === false) calls.push({Call: "block " + tap});
}
process.stdout.write(JSON.stringify(calls));
`
	cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", driver)
	cmd.Stdin = bytes.NewReader(input)
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var calls []scriptCall
	if err := json.Unmarshal(output, &calls); err != nil {
		t.Fatal(err)
	}
	return calls
}

// passOn checks that the page takes its proof from the address, clears it,
// then posts it to its own origin, and makes that post.
func (b *tab) passOn(t *testing.T, action, field string) {
	t.Helper()
	proof := b.address.Fragment
	if b.status != http.StatusOK || proof == "" || strings.Contains(b.page, proof) {
		t.Fatalf("fragment page returned %d", b.status)
	}
	calls := b.run(t)
	if len(calls) != 2 || calls[0].Call != "clear" || calls[0].Address != b.address.Path ||
		calls[1].Call != "submit" || calls[1].Address != action || len(calls[1].Fields) != 1 || calls[1].Fields[field] != proof {
		t.Fatalf("fragment page did %+v", calls)
	}
	b.load(t, action, url.Values{field: {proof}})
}

func TestSameTab(t *testing.T) {
	t.Run("Flow", func(t *testing.T) {
		for _, test := range []struct{ name, draft, scope, access string }{
			{"read", "", ScopeRead, "It cannot create drafts, or send, move or delete mail."},
			{"read and draft", draftCallback, readDraft, "this client can read mail and create drafts."},
		} {
			t.Run(test.name, func(t *testing.T) {
				var audited []AuditEvent
				f := newSameTabFixture(t, test.draft, func(e AuditEvent) { audited = append(audited, e) })
				other := f.connectDraft(t, false, ScopeRead)

				b := newTab(t, f)
				id := registerClient(t, f.a, registration{Name: "App\n.test", Redirects: []string{draftCallback}, Grants: []string{"authorization_code", "refresh_token"}})
				q := authorizationQuery(id, draftCallback)
				q.Set("scope", test.scope)
				b.load(t, issuer+"/authorize?"+q.Encode(), nil)
				b.load(t, "owner/signin", url.Values{"request": {renderedRequest.FindStringSubmatch(b.page)[1]}})
				comparison := renderedComparison.FindStringSubmatch(b.page)
				if b.status != http.StatusOK || comparison == nil {
					t.Fatal("the public page lost its comparison steps")
				}
				if calls := b.run(t); len(calls) != 0 {
					t.Fatalf("the public page acted on its own: %+v", calls)
				}

				link := elements(parsePage(t, b.page), "a")[0]
				if _, targeted := attribute(link, "target"); targeted || visibleText(link) != reviewButton {
					t.Fatal("the review does not open in the same tab")
				}
				address, _ := attribute(link, "href")
				b.load(t, address, nil)
				handoff := b.address.Fragment
				b.passOn(t, "review", "handoff")

				text := visibleText(parsePage(t, b.page))
				last := -1
				for _, shown := range []string{`"App\n.test"`, `"` + draftCallback + `"`, "Requested scopes" + test.scope, test.access, "Approve only a request you started yourself", "Approve Deny"} {
					at := strings.LastIndex(text, shown)
					if at <= last {
						t.Fatalf("the review does not show %q in order", shown)
					}
					last = at
				}
				if strings.Contains(b.page, comparison[1]) || strings.Contains(b.page, "Drafter.test") || strings.Contains(b.page, other.comparison) {
					t.Fatal("the review shows a comparison code or another request")
				}

				if calls := b.run(t); len(calls) != 1 || calls[0].Call != "block 2" {
					t.Fatalf("a double tap did %+v", calls)
				}
				action, form := submission(t, b.page, "Approve")
				form.Set("decision", "approve")
				b.load(t, action, form)
				calls := b.run(t)
				if b.status != http.StatusOK || len(calls) != 1 || calls[0].Call != "navigate" {
					t.Fatalf("approval returned %d and did %+v", b.status, calls)
				}
				b.load(t, calls[0].Address, nil)
				receipt := b.address.Fragment
				b.passOn(t, "finish", "receipt")

				location, err := url.Parse(b.header.Get("Location"))
				if b.status != http.StatusSeeOther || err != nil {
					t.Fatalf("finish returned %d", b.status)
				}
				got := location.Query()
				if want := (url.Values{"code": got["code"], "iss": {issuer}, "state": {q.Get("state")}}).Encode(); !strings.HasPrefix(location.String(), draftCallback+"?") || got.Encode() != want || len(got["code"]) != 1 {
					t.Fatal("wrong callback")
				}
				req := &authorization{grant: grant{Client: id, Redirect: draftCallback, Resource: issuer + "/mcp"}}
				requireScope(t, f.a, IssuedPair(t, PostToken(f.a, codeForm(got.Get("code"), req))), test.scope)

				events := fmt.Sprintf("%+v", audited)
				if !strings.Contains(events, "oauth_approve") {
					t.Fatal("the approval was not audited")
				}
				for _, proof := range []string{handoff, form.Get("review"), receipt} {
					if strings.Contains(events, proof) || strings.Contains(location.String(), proof) {
						t.Fatal("a proof reached the audit log or the callback")
					}
				}
			})
		}
	})

	t.Run("Eligibility", func(t *testing.T) {
		const elsewhere = "https://other.test/callback"
		for _, test := range []struct {
			name      string
			callback  string
			redirects []string
			redirect  string
			window    bool
		}{
			{"disabled", "", []string{draftCallback}, draftCallback, false},
			{"another redirect", draftCallback, []string{elsewhere}, elsewhere, false},
			{"near match", draftCallback, []string{draftCallback + "/"}, draftCallback + "/", false},
			{"several redirects", draftCallback, []string{draftCallback, elsewhere}, draftCallback, false},
			{"terminal window", draftCallback, []string{draftCallback}, draftCallback, true},
		} {
			t.Run(test.name, func(t *testing.T) {
				settings := Defaults()
				settings.Tailnet.SameTabCallback = test.callback
				f := newTailnetFixture(t, settings)
				if test.window {
					f.a.start()
				}
				p, status := f.connect(t, test.redirects, test.redirect, ScopeRead)
				if p == nil {
					t.Fatalf("request returned %d", status)
				}
				if strings.Contains(p.approvePage, reviewButton) || strings.Contains(p.approvePage, "/owner/review") {
					t.Fatal("offered the same-tab review")
				}
				if test.callback == "" {
					for _, method := range []string{"GET", "POST"} {
						if resp, _ := f.privatePage(t, method, "/owner/review", "", nil, f.private, nil); resp.StatusCode != http.StatusNotFound {
							t.Errorf("%s review returned %d", method, resp.StatusCode)
						}
					}
					if w := publicRequest(f.a, "GET", "/owner/finish", nil, nil, nil); w.Code != http.StatusNotFound {
						t.Errorf("finishing page returned %d", w.Code)
					}
				}
				f.approve(t, p, "approve", http.StatusOK)
				requireScope(t, f.a, f.collect(t, p), ScopeRead)
			})
		}

		// The flag alone makes no other request privately approvable.
		for _, scope := range []string{readDraft, ScopeRead + " " + ScopeOrganize, ScopeRead + " " + ScopeSend} {
			f := newSameTabFixture(t, "", nil)
			f.a.settings.RemoteForward = true
			if p, status := f.connect(t, []string{draftCallback}, draftCallback, scope); p != nil || status != http.StatusForbidden {
				t.Errorf("%s returned %d", scope, status)
			}
		}
	})

	t.Run("Decision", func(t *testing.T) {
		t.Run("opened", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			resp, page := f.privatePage(t, "GET", "/owner/review", "", nil, "", nil)
			if resp.StatusCode != http.StatusOK || strings.Contains(page, p.comparison) || strings.Contains(page, p.request) {
				t.Fatal("handoff page")
			}
			if calls := (&tab{address: resp.Request.URL, page: page}).run(t); len(calls) != 0 {
				t.Fatalf("the page without a handoff did %+v", calls)
			}
			f.requireNoCode(t, p.finishForm(), p.cookies)
			proof := f.open(t, p)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.review(t, decided(proof, ""), http.StatusBadRequest)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.requireNoCode(t, url.Values{"receipt": {proof}}, p.cookies)
		})

		t.Run("denied", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p, other := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			proof := f.open(t, p)
			page := f.review(t, decided(proof, "deny"), http.StatusOK)
			if strings.Contains(page, p.comparison) || !strings.Contains(page, "The request is closed.") {
				t.Fatal("denied page")
			}
			f.review(t, decided(proof, "approve"), http.StatusForbidden)
			f.approve(t, p, "approve", http.StatusForbidden)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.collectReceipt(t, other, f.receive(t, other))
		})

		t.Run("expired", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p, opened := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			proof := f.open(t, opened)
			f.offset.Add(int64(requestLifetime))
			f.review(t, url.Values{"handoff": {f.handoff(t, p)}}, http.StatusForbidden)
			f.review(t, decided(proof, "approve"), http.StatusForbidden)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.requireNoCode(t, opened.finishForm(), opened.cookies)
		})

		t.Run("ineligible device", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p, opened := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			proof := f.open(t, opened)
			refuse := func(origin string) {
				t.Helper()
				for _, form := range []url.Values{{"handoff": {f.handoff(t, p)}}, decided(proof, "approve"), decided(proof, "deny")} {
					if resp, page := f.privatePage(t, "POST", "/owner/review", "", form, origin, nil); resp.StatusCode != http.StatusForbidden || strings.Contains(page, "Drafter.test") {
						t.Errorf("review returned %d", resp.StatusCode)
					}
				}
			}
			f.write(t, "whois", strings.NewReplacer(`"User":7`, `"User":8`, `"ID":7`, `"ID":8`).Replace(tailnetWhois))
			if resp, _ := f.privatePage(t, "GET", "/owner/review", "", nil, "", nil); resp.StatusCode != http.StatusForbidden {
				t.Errorf("handoff page returned %d", resp.StatusCode)
			}
			refuse(f.private)
			f.write(t, "whois", tailnetWhois)
			for _, origin := range []string{"", "null", issuer} {
				refuse(origin)
			}
			f.requireNoCode(t, p.finishForm(), p.cookies)

			// No refusal spent a proof.
			f.collectReceipt(t, p, f.receive(t, p))
			f.review(t, decided(proof, "approve"), http.StatusOK)
		})
	})

	t.Run("Binding", func(t *testing.T) {
		t.Run("missing receipt", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			receipt := f.receive(t, p)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			empty := p.finishForm()
			empty.Set("receipt", "")
			f.requireNoCode(t, empty, p.cookies)
			f.collectReceipt(t, p, receipt)
		})

		t.Run("another browser", func(t *testing.T) {
			for name, cookies := range map[string][]*http.Cookie{"no cookie": nil, "forged cookie": {{Name: "", Value: "forged.test"}}} {
				f := newSameTabFixture(t, "", nil)
				p := f.connectDraft(t, false, ScopeRead)
				for _, c := range cookies {
					c.Name = p.cookies[0].Name
				}
				receipt := f.receive(t, p)
				f.requireNoCode(t, url.Values{"receipt": {receipt}}, cookies)
				// The receipt is spent, so the original browser cannot use it either.
				f.requireNoCode(t, url.Values{"receipt": {receipt}}, p.cookies)
				f.requireNoCode(t, p.finishForm(), p.cookies)
				if t.Failed() {
					t.Fatal(name)
				}
			}
			// The handoff goes only to the browser that started the request.
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			w := publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, nil, nil)
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), f.handoff(t, p)) {
				t.Fatal("another browser read the handoff")
			}
		})

		t.Run("crossed requests", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p, other := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			receipt, otherReceipt := f.receive(t, p), f.receive(t, other)
			form := other.finishForm()
			form.Set("receipt", receipt)
			f.requireNoCode(t, form, other.cookies)
			f.requireNoCode(t, url.Values{"receipt": {otherReceipt}}, p.cookies)
		})

		t.Run("reused", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			handoff := url.Values{"handoff": {f.handoff(t, p)}}
			proof := f.open(t, p)
			f.review(t, handoff, http.StatusForbidden)
			f.signInRequest(t, p)
			if strings.Contains(p.approvePage, reviewButton) {
				t.Fatal("offered a spent handoff")
			}
			receipt := renderedReceipt.FindStringSubmatch(f.review(t, decided(proof, "approve"), http.StatusOK))[1]
			for _, form := range []url.Values{handoff, decided(proof, "approve"), decided(proof, "deny")} {
				f.review(t, form, http.StatusForbidden)
			}
			f.collectReceipt(t, p, receipt)
			f.requireNoCode(t, url.Values{"receipt": {receipt}}, p.cookies)
			f.requireNoCode(t, p.finishForm(), p.cookies)
		})

		t.Run("expired return", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			receipt := f.receive(t, p)
			f.offset.Add(int64(f.a.settings.CodeLifetime))
			f.requireNoCode(t, url.Values{"receipt": {receipt}}, p.cookies)
			f.requireNoCode(t, p.finishForm(), p.cookies)

			// The return cannot outlive the request's own deadline either.
			p = f.connectDraft(t, false, ScopeRead)
			f.offset.Add(int64(requestLifetime - f.a.settings.CodeLifetime/2))
			receipt = f.receive(t, p)
			f.offset.Add(int64(f.a.settings.CodeLifetime / 2))
			f.requireNoCode(t, url.Values{"receipt": {receipt}}, p.cookies)
		})
	})

	t.Run("Policy", func(t *testing.T) {
		require := func(t *testing.T, name string, header http.Header, want string) {
			t.Helper()
			_, got, _ := strings.Cut(header.Get("Content-Security-Policy"), "; form-action ")
			if got != want || header.Get("Referrer-Policy") != "same-origin" || header.Get("Cache-Control") != "no-store" || header.Get("Location") != "" {
				t.Errorf("%s: form-action %q, want %q", name, got, want)
			}
		}
		f := newSameTabFixture(t, "", nil)
		p, denied := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
		require(t, "comparison", publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, p.cookies, nil).Header(), "")
		resp, _ := f.privatePage(t, "GET", "/owner/review", "", nil, "", nil)
		require(t, "handoff", resp.Header, "'self'")
		resp, page := f.privatePage(t, "POST", "/owner/review", "", url.Values{"handoff": {f.handoff(t, p)}}, f.private, nil)
		require(t, "review", resp.Header, "'self'")
		resp, _ = f.privatePage(t, "POST", "/owner/review", "", decided(renderedDecision.FindStringSubmatch(page)[1], "approve"), f.private, nil)
		require(t, "approved", resp.Header, "'self'")
		resp, _ = f.privatePage(t, "POST", "/owner/review", "", decided(f.open(t, denied), "deny"), f.private, nil)
		require(t, "denied", resp.Header, "'self'")
		require(t, "refused", publicRequest(f.a, "POST", "/owner/finish", nil, nil, nil).Header(), "'self'")

		for callback, origin := range map[string]string{
			draftCallback:                           "https://client.test",
			"https://client.test:8443/callback?a=b": "https://client.test:8443",
			"https://client.test:/callback":         "https://client.test",
		} {
			f.a.settings.Tailnet.SameTabCallback = callback
			require(t, "finishing", publicRequest(f.a, "GET", "/owner/finish", nil, nil, nil).Header(), "'self' "+origin)
		}
	})

	t.Run("Recovery", func(t *testing.T) {
		t.Run("comparison", func(t *testing.T) {
			for _, opened := range []bool{false, true} {
				f := newSameTabFixture(t, "", nil)
				p := f.connectDraft(t, false, ScopeRead)
				proof := url.Values{"handoff": {f.handoff(t, p)}}
				if opened {
					proof = decided(f.open(t, p), "approve")
				}
				f.approve(t, p, "approve", http.StatusOK)
				f.review(t, proof, http.StatusForbidden)
				f.review(t, decided(proof.Get("review"), "deny"), http.StatusForbidden)
				for _, spent := range proof {
					f.requireNoCode(t, url.Values{"receipt": spent}, p.cookies)
				}
				requireScope(t, f.a, f.collect(t, p), ScopeRead)
			}
		})

		t.Run("same tab first", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			receipt := f.receive(t, p)
			f.approve(t, p, "approve", http.StatusForbidden)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.collectReceipt(t, p, receipt)
		})

		t.Run("new sign-in", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			abandoned, p := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			f.approve(t, p, "approve", http.StatusOK)
			receipt := f.receive(t, abandoned)
			form := p.finishForm()
			form.Set("receipt", receipt)
			f.requireNoCode(t, form, p.cookies)
			requireScope(t, f.a, f.collect(t, p), ScopeRead)
		})
	})
}

// collectReceipt finishes p with its receipt while a mail write in flight
// holds the authority lock, and redeems the code.
func (f *tailnetFixture) collectReceipt(t *testing.T, p *tailnetPending, receipt string) {
	t.Helper()
	f.a.mu.Lock()
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finished <- publicRequest(f.a, "POST", "/owner/finish", url.Values{"receipt": {receipt}}, p.cookies, nil)
	}()
	var w *httptest.ResponseRecorder
	select {
	case w = <-finished:
	case <-time.After(5 * time.Second):
	}
	f.a.mu.Unlock()
	if w == nil || w.Code != http.StatusSeeOther {
		t.Fatal("the original browser did not finish")
	}
	location, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	req := &authorization{grant: grant{Client: p.clientID, Redirect: p.redirect, Resource: issuer + "/mcp"}}
	requireScope(t, f.a, IssuedPair(t, PostToken(f.a, codeForm(location.Query().Get("code"), req))), ScopeRead)
}
