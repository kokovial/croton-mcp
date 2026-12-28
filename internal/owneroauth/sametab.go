package owneroauth

import (
	"net/http"
	"net/url"
	"strings"
)

// callbackOrigin is the configured callback's origin as a CSP source.
func (a *Authority) callbackOrigin() string {
	u, _ := url.Parse(a.settings.Tailnet.SameTabCallback)
	return "https://" + strings.TrimSuffix(u.Host, ":")
}

// startedBy reports whether the browser holds the request's own cookie. The
// public page set it for its host name on any port, so it reaches the private
// listener too, and no link, proof or header stands in for it.
func (r *authorization) startedBy(req *http.Request) bool {
	return matches(r.browser, cookie(req, requestCookie(r.requestID)))
}

// routeReview serves the private side of the same-tab path to a peer that
// routePrivate verified. GET changes nothing.
func (a *Authority) routeReview(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodGet {
		renderPage(w, http.StatusOK, handoffPage, pageData{})
		return nil
	}

	form, err := readForm(w, r)
	if err != nil {
		return err
	}
	if form.Has("handoff") {
		details, decision, err := a.openReview(r, form.Get("handoff"))
		if err != nil {
			return err
		}
		renderPage(w, http.StatusOK, reviewPage, pageData{review: details, Decision: decision})
		return nil
	}
	switch form.Get("decision") {
	case "approve":
		receipt, err := a.approveSameTab(r, form.Get("review"))
		if err != nil {
			return err
		}
		renderPage(w, http.StatusOK, sameTabApprovedPage, pageData{Next: a.issuer + "/owner/finish#" + receipt})
	case "deny":
		if err := a.denySameTab(r, form.Get("review")); err != nil {
			return err
		}
		renderPage(w, http.StatusOK, privateDeniedPage, pageData{TailnetOnly: true})
	default:
		return errInvalid
	}
	return nil
}

// openReview spends the handoff, whichever browser presents it. Only the
// browser that started the request gets its review, without the comparison
// code, and the proof that decides it.
func (a *Authority) openReview(r *http.Request, handoff string) (review, string, error) {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.handoff }, handoff)
	if u == nil || u.approved {
		return review{}, "", errDenied
	}
	u.request.handoff = ""
	if !u.request.startedBy(r) {
		return review{}, "", errDenied
	}
	u.request.decision = secret()
	details := u.request.details()
	details.Code = ""
	return details, u.request.decision, nil
}

// approveSameTab returns the receipt that, with the request's cookie, is the
// only way to finish the request.
func (a *Authority) approveSameTab(r *http.Request, decision string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.decision }, decision)
	if u == nil || u.approved || !u.request.startedBy(r) {
		return "", errDenied
	}
	u.request.decision, u.request.receipt = "", secret()
	a.approveUnattended(u)
	return u.request.receipt, nil
}

func (a *Authority) denySameTab(r *http.Request, decision string) error {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.decision }, decision)
	if u == nil || u.approved || !u.request.startedBy(r) {
		return errDenied
	}
	a.denyUnattended(u)
	return nil
}

// finishSameTab spends the receipt, whichever browser presents it, and issues
// the code only to the browser that started the request. Like finish, it never
// takes the authority lock.
func (a *Authority) finishSameTab(r *http.Request, receipt string) (string, error) {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.receipt }, receipt)
	if u == nil {
		return "", errDenied
	}
	d, code, err := a.collect(u, cookie(r, requestCookie(u.request.requestID)))
	a.dropUnattended(u)
	return a.callback(d, code, err)
}

// sameTabRequest finds the live unattended request with this proof. Caller
// holds lane.
func (a *Authority) sameTabRequest(proof func(*authorization) string, presented string) *unattended {
	a.pruneUnattended()
	for _, u := range a.unattended {
		if u.request != nil && matches(proof(u.request), presented) {
			return u
		}
	}
	return nil
}
