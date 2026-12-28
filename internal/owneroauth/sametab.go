package owneroauth

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// sameTabApprovable reports whether the browser that starts an unattended
// request may carry it to the private review in its own tab: only for a client
// whose only redirect is byte for byte the configured callback.
func (a *Authority) sameTabApprovable(client registration, redirect string) bool {
	callback := a.settings.Tailnet.SameTabCallback
	return callback != "" && redirect == callback && slices.Equal(client.Redirects, []string{callback})
}

// callbackOrigin is the configured callback's origin as a CSP source.
func (a *Authority) callbackOrigin() string {
	u, _ := url.Parse(a.settings.Tailnet.SameTabCallback)
	return "https://" + strings.TrimSuffix(u.Host, ":")
}

// routeReview serves the private side of the same-tab path to a peer that
// routePrivate verified. GET changes nothing. The handoff opens its request
// once, and only the proof on that page can decide it.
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
		details, decision, err := a.openHandoff(form.Get("handoff"))
		if err != nil {
			return err
		}
		renderPage(w, http.StatusOK, reviewPage, pageData{review: details, Decision: decision})
		return nil
	}
	switch form.Get("decision") {
	case "approve":
		receipt, err := a.approveSameTab(form.Get("review"))
		if err != nil {
			return err
		}
		renderPage(w, http.StatusOK, sameTabApprovedPage, pageData{Next: a.issuer + "/owner/finish#" + receipt})
	case "deny":
		if err := a.denySameTab(form.Get("review")); err != nil {
			return err
		}
		renderPage(w, http.StatusOK, privateDeniedPage, pageData{TailnetOnly: true})
	default:
		return errInvalid
	}
	return nil
}

// openHandoff spends the handoff for the review of its one request, without
// the comparison code, and for the proof that decides it.
func (a *Authority) openHandoff(handoff string) (review, string, error) {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.handoff }, handoff)
	if u == nil || u.approved {
		return review{}, "", errDenied
	}
	u.request.handoff, u.request.decision = "", secret()
	details := u.request.details()
	details.Code = ""
	return details, u.request.decision, nil
}

// approveSameTab returns the receipt that, with the request's cookie, is the
// only way to finish the request.
func (a *Authority) approveSameTab(decision string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.decision }, decision)
	if u == nil || u.approved {
		return "", errDenied
	}
	u.request.decision, u.request.receipt = "", secret()
	a.approveUnattended(u)
	return u.request.receipt, nil
}

func (a *Authority) denySameTab(decision string) error {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.decision }, decision)
	if u == nil || u.approved {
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
	if errors.Is(err, errDenied) {
		return "", errDenied
	}
	if err != nil {
		return "", errState
	}
	return a.callback(d, code), nil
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
