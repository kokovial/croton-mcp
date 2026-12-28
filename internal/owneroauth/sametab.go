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

// followedFrom reports whether the browser says it opened this page from a link
// on origin. One opened from a copied address, or from another site's link,
// says otherwise. So each fragment page takes a proof only from the browser
// that was shown it, and both origins' cookies belong to one browser.
func followedFrom(r *http.Request, origin string) bool {
	return r.Header.Get("Referer") == origin+"/"
}

// routeReview serves the private side of the same-tab path to a peer that
// routePrivate verified. GET changes nothing. The handoff and later the entry
// arrive through the same page, and only the entry opens the review.
func (a *Authority) routeReview(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodGet {
		if !followedFrom(r, a.origin) {
			return errDenied
		}
		renderPage(w, http.StatusOK, handoffPage, pageData{})
		return nil
	}

	form, err := readForm(w, r)
	if err != nil {
		return err
	}
	if form.Has("handoff") {
		if check, err := a.startReview(w, form.Get("handoff")); err == nil {
			renderPage(w, http.StatusOK, passPage, pageData{Next: a.issuer + "/owner/signin#" + check})
			return nil
		}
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

// startReview spends the handoff. The request's cookie may not reach this
// origin, so the browser gets one of its own and a check to take to the public
// origin, and learns nothing of the request yet.
func (a *Authority) startReview(w http.ResponseWriter, handoff string) (string, error) {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.handoff }, handoff)
	if u == nil || u.approved {
		return "", errDenied
	}
	u.request.handoff, u.request.reviewer, u.request.check = "", secret(), secret()
	a.setOwnerCookie(w, reviewCookie(u.request.requestID), u.request.reviewer)
	return u.request.check, nil
}

// confirmReview spends the check, whichever browser presents it, and returns
// the entry only to the browser that started the request.
func (a *Authority) confirmReview(r *http.Request, check string) (string, error) {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.check }, check)
	if u == nil || u.approved {
		return "", errDenied
	}
	u.request.check = ""
	if !matches(u.request.browser, cookie(r, requestCookie(u.request.requestID))) {
		return "", errDenied
	}
	u.request.entry = secret()
	return u.request.entry, nil
}

// openReview spends the entry, whichever browser presents it. The browser that
// brought the handoff gets the review of its one request, without the
// comparison code, and the proof that decides it.
func (a *Authority) openReview(r *http.Request, entry string) (review, string, error) {
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.entry }, entry)
	if u == nil || u.approved {
		return review{}, "", errDenied
	}
	u.request.entry = ""
	if !u.request.reviewedBy(r) {
		return review{}, "", errDenied
	}
	u.request.decision = secret()
	details := u.request.details()
	details.Code = ""
	return details, u.request.decision, nil
}

// reviewedBy reports whether the browser holds the cookie startReview set.
func (r *authorization) reviewedBy(req *http.Request) bool {
	return matches(r.reviewer, cookie(req, reviewCookie(r.requestID)))
}

// approveSameTab returns the receipt that, with the request's cookie, is the
// only way to finish the request.
func (a *Authority) approveSameTab(r *http.Request, decision string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lane.Lock()
	defer a.lane.Unlock()

	u := a.sameTabRequest(func(r *authorization) string { return r.decision }, decision)
	if u == nil || u.approved || !u.request.reviewedBy(r) {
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
	if u == nil || u.approved || !u.request.reviewedBy(r) {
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
