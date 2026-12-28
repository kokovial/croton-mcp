//go:build linux || darwin

package owneroauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/wevial/croton-mcp/bridge"
	bolt "go.etcd.io/bbolt"
)

const reviewButton = "Review permissions"

var renderedDecision = regexp.MustCompile(`name="review" value="([A-Za-z0-9_-]+)"`)

// reviewSteps are the proofs one browser presents before a decision, in order.
var reviewSteps = []string{"handoff", "check", "entry", "decision"}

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

// passed is the proof that page's link carries to address.
func passed(t *testing.T, page, address string) string {
	t.Helper()
	found := regexp.MustCompile(`href="` + regexp.QuoteMeta(address) + `#([A-Za-z0-9_-]+)"`).FindStringSubmatch(page)
	if found == nil {
		t.Fatalf("the page has no link to %s", address)
	}
	return found[1]
}

func (f *tailnetFixture) handoff(t *testing.T, p *tailnetPending) string {
	t.Helper()
	return passed(t, p.approvePage, f.private+"/owner/review")
}

// sendReview posts form to the private review from p's browser.
func (f *tailnetFixture) sendReview(t *testing.T, p *tailnetPending, form url.Values, origin string) (*http.Response, string) {
	t.Helper()
	headers := http.Header{}
	for _, c := range p.reviewer {
		headers.Add("Cookie", c.Name+"="+c.Value)
	}
	return f.privatePage(t, "POST", "/owner/review", "", form, origin, headers)
}

// review posts one step from p's browser, a check to the public origin and
// any other to the private one, and keeps the private cookie it receives.
func (f *tailnetFixture) review(t *testing.T, p *tailnetPending, form url.Values, status int) string {
	t.Helper()
	var got int
	var body string
	if form.Has("check") {
		w := publicRequest(f.a, "POST", "/owner/signin", form, p.cookies, nil)
		got, body = w.Code, w.Body.String()
	} else {
		resp, page := f.sendReview(t, p, form, f.private)
		got, body = resp.StatusCode, page
		p.reviewer = append(p.reviewer, resp.Cookies()...)
	}
	if got != status {
		t.Fatalf("review returned %d, want %d", got, status)
	}
	return body
}

// reach takes p's browser through the steps before step, and returns the form
// it posts there. The decision it returns approves.
func (f *tailnetFixture) reach(t *testing.T, p *tailnetPending, step string) url.Values {
	t.Helper()
	form := url.Values{"handoff": {f.handoff(t, p)}}
	if step == "handoff" {
		return form
	}
	form = url.Values{"check": {passed(t, f.review(t, p, form, http.StatusOK), issuer+"/owner/signin")}}
	if step == "check" {
		return form
	}
	form = url.Values{"handoff": {passed(t, f.review(t, p, form, http.StatusOK), f.private+"/owner/review")}}
	if step == "entry" {
		return form
	}
	return decided(renderedDecision.FindStringSubmatch(f.review(t, p, form, http.StatusOK))[1], "approve")
}

// open returns the proof on p's review page.
func (f *tailnetFixture) open(t *testing.T, p *tailnetPending) string {
	t.Helper()
	return f.reach(t, p, "decision").Get("review")
}

// followed is the header of a request that follows a link on origin.
func followed(origin string) http.Header {
	return http.Header{"Referer": {origin + "/"}}
}

func decided(proof, decision string) url.Values {
	return url.Values{"review": {proof}, "decision": {decision}}
}

// receive approves p on the same-tab path and returns its receipt.
func (f *tailnetFixture) receive(t *testing.T, p *tailnetPending) string {
	t.Helper()
	return passed(t, f.review(t, p, f.reach(t, p, "decision"), http.StatusOK), issuer+"/owner/finish")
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
// and runs that page's script. It reaches the app that owns draftCallback.
type tab struct {
	client  *http.Client
	address *url.URL
	header  http.Header
	status  int
	page    string
	proofs  []string    // each one it passed on
	arrived chan string // each address the app received
}

// newTab reaches the authority's fixed issuer and the app through listeners on
// free ports.
func newTab(t *testing.T, f *tailnetFixture) *tab {
	t.Helper()
	public := httptest.NewTLSServer(f.a)
	t.Cleanup(public.Close)
	arrived := make(chan string, 1)
	app := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		arrived <- r.Method + " https://" + r.Host + r.RequestURI
	}))
	t.Cleanup(app.Close)
	transport := f.client.Transport.(*http.Transport).Clone()
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		config := transport.TLSClientConfig.Clone()
		switch address {
		case strings.TrimPrefix(issuer, "https://"):
			address = public.Listener.Addr().String()
		case "client.test:443":
			// The test certificate names example.com.
			address, config.ServerName = app.Listener.Addr().String(), "example.com"
		}
		return (&tls.Dialer{Config: config}).DialContext(ctx, network, address)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &tab{client: &http.Client{Transport: transport, Jar: jar}, arrived: arrived}
}

// permits applies the page's form-action policy to a form's target, and to
// where that target redirects, as Chrome and Safari do.
func (b *tab) permits(target *url.URL) bool {
	_, sources, limited := strings.Cut(b.header.Get("Content-Security-Policy"), "; form-action ")
	return !limited || slices.ContainsFunc(strings.Fields(sources), func(source string) bool {
		return source == "https://"+target.Host || source == "'self'" && target.Host == b.address.Host
	})
}

// load follows a link, or posts a form from the current page and follows its
// redirect. No request may carry a fragment, and a cross-origin post would
// carry the Origin null. The page's policy decides the Referer, and a tab
// without a page sends none, as for an address the user pastes.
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
	if b.address != nil {
		switch policy := b.header.Get("Referrer-Policy"); {
		case policy == "origin":
			r.Header.Set("Referer", "https://"+b.address.Host+"/")
		case policy == "same-origin" && b.address.Host == target.Host:
			r.Header.Set("Referer", "https://"+b.address.Host+b.address.RequestURI())
		}
	}
	b.client.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		if form == nil {
			return http.ErrUseLastResponse
		}
		if !b.permits(next.URL) {
			return errors.New("the page's form-action blocks the redirect")
		}
		return nil
	}
	if form != nil {
		if !b.permits(target) {
			t.Fatal("the page's form-action blocks its form")
		}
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
	b.address, b.header, b.status, b.page = resp.Request.URL, resp.Header, resp.StatusCode, string(body)
}

// tap follows the page's first link, whose own referrer policy wins.
func (b *tab) tap(t *testing.T) {
	t.Helper()
	link := elements(parsePage(t, b.page), "a")[0]
	if policy, ok := attribute(link, "referrerpolicy"); ok {
		b.header.Set("Referrer-Policy", policy)
	}
	address, _ := attribute(link, "href")
	b.load(t, address, nil)
}

// connect starts a sign-in for an app that returns to draftCallback, reaches
// the public page and returns the client and its authorization request.
func (b *tab) connect(t *testing.T, f *tailnetFixture, scope string) (string, url.Values) {
	t.Helper()
	id := registerClient(t, f.a, registration{Name: "App\n.test", Redirects: []string{draftCallback}, Grants: []string{"authorization_code", "refresh_token"}})
	q := authorizationQuery(id, draftCallback)
	q.Set("scope", scope)
	b.load(t, issuer+"/authorize?"+q.Encode(), nil)
	b.load(t, "owner/signin", url.Values{"request": {renderedRequest.FindStringSubmatch(b.page)[1]}})
	return id, q
}

// approve selects Approve on the review page.
func (b *tab) approve(t *testing.T) string {
	t.Helper()
	action, form := submission(t, b.page, "Approve")
	form.Set("decision", "approve")
	b.load(t, action, form)
	return form.Get("review")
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
	b.proofs = append(b.proofs, proof)
	b.load(t, action, url.Values{field: {proof}})
}

// follow checks that the page only moves on to address by itself, and goes.
func (b *tab) follow(t *testing.T, address string) {
	t.Helper()
	calls := b.run(t)
	if b.status != http.StatusOK || len(calls) != 1 || calls[0].Call != "navigate" || !strings.HasPrefix(calls[0].Address, address+"#") {
		t.Fatalf("page returned %d and did %+v", b.status, calls)
	}
	b.load(t, calls[0].Address, nil)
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
				id, q := b.connect(t, f, test.scope)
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
				b.tap(t)
				b.passOn(t, "review", "handoff")
				b.follow(t, issuer+"/owner/signin")
				b.passOn(t, "signin", "check")
				b.follow(t, f.private+"/owner/review")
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
				decision := b.approve(t)
				b.follow(t, issuer+"/owner/finish")
				b.passOn(t, "finish", "receipt")

				// The app redeems the code it received.
				var arrived string
				select {
				case arrived = <-b.arrived:
				default:
					t.Fatalf("the browser did not reach the app: finish returned %d", b.status)
				}
				_, query, _ := strings.Cut(arrived, "?")
				got, err := url.ParseQuery(query)
				if err != nil {
					t.Fatal(err)
				}
				if want := (url.Values{"code": got["code"], "iss": {issuer}, "state": {q.Get("state")}}).Encode(); !strings.HasPrefix(arrived, "GET "+draftCallback+"?") || got.Encode() != want || len(got["code"]) != 1 {
					t.Fatal("wrong callback")
				}
				req := &authorization{grant: grant{Client: id, Redirect: draftCallback, Resource: issuer + "/mcp"}}
				requireScope(t, f.a, IssuedPair(t, PostToken(f.a, codeForm(got.Get("code"), req))), test.scope)

				events := fmt.Sprintf("%+v", audited)
				if !strings.Contains(events, "oauth_approve") {
					t.Fatal("the approval was not audited")
				}
				for _, proof := range append(b.proofs, decision) {
					if strings.Contains(events, proof) || strings.Contains(arrived, proof) {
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
					for _, path := range []string{"/owner/signin", "/owner/finish"} {
						if w := publicRequest(f.a, "GET", path, nil, nil, nil); w.Code != http.StatusNotFound {
							t.Errorf("GET %s returned %d", path, w.Code)
						}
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
			resp, page := f.privatePage(t, "GET", "/owner/review", "", nil, "", followed(issuer))
			if resp.StatusCode != http.StatusOK || strings.Contains(page, p.comparison) || strings.Contains(page, p.request) {
				t.Fatal("handoff page")
			}
			if calls := (&tab{address: resp.Request.URL, page: page}).run(t); len(calls) != 0 {
				t.Fatalf("the page without a handoff did %+v", calls)
			}
			f.requireNoCode(t, p.finishForm(), p.cookies)
			proof := f.open(t, p)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.review(t, p, decided(proof, ""), http.StatusBadRequest)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.requireNoCode(t, url.Values{"receipt": {proof}}, p.cookies)
		})

		t.Run("denied", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p, other := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			proof := f.open(t, p)
			page := f.review(t, p, decided(proof, "deny"), http.StatusOK)
			if strings.Contains(page, p.comparison) || !strings.Contains(page, "The request is closed.") {
				t.Fatal("denied page")
			}
			f.review(t, p, decided(proof, "approve"), http.StatusForbidden)
			f.approve(t, p, "approve", http.StatusForbidden)
			f.requireNoCode(t, p.finishForm(), p.cookies)
			f.collectReceipt(t, other, f.receive(t, other))
		})

		t.Run("expired", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			forms := map[*tailnetPending]url.Values{}
			for _, step := range reviewSteps {
				p := f.connectDraft(t, false, ScopeRead)
				forms[p] = f.reach(t, p, step)
			}
			f.offset.Add(int64(requestLifetime))
			for p, form := range forms {
				f.review(t, p, form, http.StatusForbidden)
				f.requireNoCode(t, p.finishForm(), p.cookies)
			}
		})

		t.Run("ineligible device", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p, entering, opened := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
			entry, proof := f.reach(t, entering, "entry"), f.open(t, opened)
			refuse := func(origin string) {
				t.Helper()
				for _, attempt := range []struct {
					p    *tailnetPending
					form url.Values
				}{{p, f.reach(t, p, "handoff")}, {entering, entry}, {opened, decided(proof, "approve")}, {opened, decided(proof, "deny")}} {
					if resp, page := f.sendReview(t, attempt.p, attempt.form, origin); resp.StatusCode != http.StatusForbidden || strings.Contains(page, "Drafter.test") {
						t.Errorf("review returned %d", resp.StatusCode)
					}
				}
			}
			f.write(t, "whois", strings.NewReplacer(`"User":7`, `"User":8`, `"ID":7`, `"ID":8`).Replace(tailnetWhois))
			if resp, _ := f.privatePage(t, "GET", "/owner/review", "", nil, "", followed(issuer)); resp.StatusCode != http.StatusForbidden {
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
			f.review(t, entering, entry, http.StatusOK)
			f.review(t, opened, decided(proof, "approve"), http.StatusOK)
		})
	})

	t.Run("Binding", func(t *testing.T) {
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

		// Another browser on the owner's device takes over the private leg.
		t.Run("private leg in another browser", func(t *testing.T) {
			// refuse presents form from the wrong browser, then from the right
			// one, which finds it spent.
			refuse := func(t *testing.T, f *tailnetFixture, p, wrong, right *tailnetPending, form url.Values) {
				t.Helper()
				f.review(t, wrong, form, http.StatusForbidden)
				f.review(t, right, form, http.StatusForbidden)
				f.requireNoCode(t, p.finishForm(), p.cookies)
			}
			forge := func(cookies []*http.Cookie) []*http.Cookie {
				return []*http.Cookie{{Name: cookies[0].Name, Value: "forged.test"}}
			}

			for _, forged := range []bool{false, true} {
				f := newSameTabFixture(t, "", nil)

				// It opens the handoff but did not start the request.
				p := f.connectDraft(t, false, ScopeRead)
				another := &tailnetPending{approvePage: p.approvePage}
				if forged {
					another.cookies = forge(p.cookies)
				}
				refuse(t, f, p, another, p, f.reach(t, another, "check"))

				// The original browser confirms for it but did not open the handoff.
				p = f.connectDraft(t, false, ScopeRead)
				another = &tailnetPending{approvePage: p.approvePage, cookies: p.cookies}
				entry := f.reach(t, another, "entry")
				if forged {
					p.reviewer = forge(another.reviewer)
				}
				refuse(t, f, p, p, another, entry)

				// It takes over from the original browser, before and after the review opens.
				p = f.connectDraft(t, false, ScopeRead)
				entry = f.reach(t, p, "entry")
				another = &tailnetPending{}
				if forged {
					another.reviewer = forge(p.reviewer)
				}
				refuse(t, f, p, another, p, entry)

				p = f.connectDraft(t, false, ScopeRead)
				proof := f.open(t, p)
				if forged {
					another.reviewer = forge(p.reviewer)
				}
				f.review(t, another, decided(proof, "approve"), http.StatusForbidden)
				f.review(t, another, decided(proof, "deny"), http.StatusForbidden)
				f.requireNoCode(t, p.finishForm(), p.cookies)
				f.collectReceipt(t, p, passed(t, f.review(t, p, decided(proof, "approve"), http.StatusOK), issuer+"/owner/finish"))
			}
		})

		// The private leg runs in a second browser, and every link is copied
		// between the two, so each origin sees a browser with its own cookie.
		t.Run("links copied between browsers", func(t *testing.T) {
			for copied, name := range []string{"handoff", "check", "entry", "receipt"} {
				t.Run(name, func(t *testing.T) {
					f := newSameTabFixture(t, "", nil)
					starter, reviewer := newTab(t, f), newTab(t, f)
					starter.connect(t, f, ScopeRead)
					_, ordinary := submission(t, starter.page, "Continue after approval")
					from := starter
					for i, leg := range []struct {
						to            *tab
						action, field string
					}{{reviewer, "review", "handoff"}, {starter, "signin", "check"}, {reviewer, "review", "handoff"}, {starter, "finish", "receipt"}} {
						to := leg.to
						if i == copied {
							address, _ := attribute(elements(parsePage(t, from.page), "a")[0], "href")
							to.address = nil
							to.load(t, address, nil)
							if calls := to.run(t); to.status != http.StatusForbidden || len(calls) != 0 {
								t.Fatalf("the copied link returned %d and did %+v", to.status, calls)
							}
							break
						}
						// Every earlier leg passes as if its link were followed.
						to.address, to.header, to.page = from.address, from.header, from.page
						to.tap(t)
						to.passOn(t, leg.action, leg.field)
						if i == 2 {
							to.approve(t)
						}
						from = to
					}
					start, _ := url.Parse(issuer + "/owner/finish")
					f.requireNoCode(t, ordinary, starter.client.Jar.Cookies(start))
				})
			}

			// Nor does a link on any other site lead to a page that takes a proof.
			f := newSameTabFixture(t, "", nil)
			for _, origin := range []string{"https://other.test", "null", issuer + ".other.test", f.private + ".other.test"} {
				if resp, _ := f.privatePage(t, "GET", "/owner/review", "", nil, "", followed(origin)); resp.StatusCode != http.StatusForbidden {
					t.Errorf("review from %s returned %d", origin, resp.StatusCode)
				}
				for _, path := range []string{"/owner/signin", "/owner/finish"} {
					if w := publicRequest(f.a, "GET", path, nil, nil, followed(origin)); w.Code != http.StatusForbidden {
						t.Errorf("%s from %s returned %d", path, origin, w.Code)
					}
				}
			}
		})

		t.Run("reused", func(t *testing.T) {
			f := newSameTabFixture(t, "", nil)
			p := f.connectDraft(t, false, ScopeRead)
			handoff := f.reach(t, p, "handoff")
			check := f.reach(t, p, "check")
			entry := url.Values{"handoff": {passed(t, f.review(t, p, check, http.StatusOK), f.private+"/owner/review")}}
			proof := renderedDecision.FindStringSubmatch(f.review(t, p, entry, http.StatusOK))[1]
			for _, form := range []url.Values{handoff, check, entry} {
				f.review(t, p, form, http.StatusForbidden)
			}
			f.signInRequest(t, p)
			if strings.Contains(p.approvePage, reviewButton) {
				t.Fatal("offered a spent handoff")
			}
			receipt := passed(t, f.review(t, p, decided(proof, "approve"), http.StatusOK), issuer+"/owner/finish")
			for _, form := range []url.Values{handoff, check, entry, decided(proof, "approve"), decided(proof, "deny")} {
				f.review(t, p, form, http.StatusForbidden)
			}
			f.collectReceipt(t, p, receipt)
			f.requireNoCode(t, url.Values{"receipt": {receipt}}, p.cookies)
			f.requireNoCode(t, p.finishForm(), p.cookies)
		})
	})

	t.Run("Policy", func(t *testing.T) {
		require := func(t *testing.T, name string, header http.Header, want string) {
			t.Helper()
			// Only a page that leads to the other origin names its own there.
			referrer := "same-origin"
			if strings.HasPrefix(name, "to the ") {
				referrer = "origin"
			}
			_, got, _ := strings.Cut(header.Get("Content-Security-Policy"), "; form-action ")
			if got != want || header.Get("Referrer-Policy") != referrer || header.Get("Cache-Control") != "no-store" || header.Get("Location") != "" {
				t.Errorf("%s: form-action %q, want %q", name, got, want)
			}
		}
		f := newSameTabFixture(t, "", nil)
		p, denied := f.connectDraft(t, false, ScopeRead), f.connectDraft(t, false, ScopeRead)
		require(t, "comparison", publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, p.cookies, nil).Header(), "")
		resp, _ := f.privatePage(t, "GET", "/owner/review", "", nil, "", followed(issuer))
		require(t, "handoff", resp.Header, "'self'")
		resp, page := f.sendReview(t, p, f.reach(t, p, "handoff"), f.private)
		require(t, "to the public origin", resp.Header, "'self'")
		p.reviewer = resp.Cookies()
		require(t, "check", publicRequest(f.a, "GET", "/owner/signin", nil, nil, followed(f.private)).Header(), "'self'")
		w := publicRequest(f.a, "POST", "/owner/signin", url.Values{"check": {passed(t, page, issuer+"/owner/signin")}}, p.cookies, nil)
		require(t, "to the private origin", w.Header(), "'self'")
		resp, page = f.sendReview(t, p, url.Values{"handoff": {passed(t, w.Body.String(), f.private+"/owner/review")}}, f.private)
		require(t, "review", resp.Header, "'self'")
		resp, _ = f.sendReview(t, p, decided(renderedDecision.FindStringSubmatch(page)[1], "approve"), f.private)
		require(t, "to the app", resp.Header, "'self'")
		resp, _ = f.sendReview(t, denied, decided(f.open(t, denied), "deny"), f.private)
		require(t, "denied", resp.Header, "'self'")
		require(t, "refused", publicRequest(f.a, "POST", "/owner/finish", nil, nil, nil).Header(), "'self'")

		for callback, origin := range map[string]string{
			draftCallback:                           "https://client.test",
			"https://client.test:8443/callback?a=b": "https://client.test:8443",
			"https://client.test:/callback":         "https://client.test",
		} {
			f.a.settings.Tailnet.SameTabCallback = callback
			require(t, "finishing", publicRequest(f.a, "GET", "/owner/finish", nil, nil, followed(f.private)).Header(), "'self' "+origin)
		}
	})

	t.Run("Recovery", func(t *testing.T) {
		t.Run("comparison", func(t *testing.T) {
			for _, step := range reviewSteps {
				f := newSameTabFixture(t, "", nil)
				p := f.connectDraft(t, false, ScopeRead)
				proof := f.reach(t, p, step)
				f.approve(t, p, "approve", http.StatusOK)
				f.review(t, p, proof, http.StatusForbidden)
				f.review(t, p, decided(proof.Get("review"), "deny"), http.StatusForbidden)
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
	f.exchange(t, p, f.finishDuringWrite(t, p, url.Values{"receipt": {receipt}}))
}
