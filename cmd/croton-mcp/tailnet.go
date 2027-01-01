package main

import (
	"crypto/tls"
	"errors"
	"net/netip"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"golang.org/x/net/idna"
)

// Tailscale assigns node addresses from these ranges.
var tailscaleRanges = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

var tailnetIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

type privateListener struct {
	address netip.AddrPort
	tls     *tls.Config
}

// Browsers send a lowercase Origin without the default port and with IP
// literals in their shortest form, so store that spelling and reject DNS
// names a browser would rewrite.
func parsePrivateOrigin(raw string) (string, error) {
	invalid := errors.New("invalid tailnet HTTPS origin")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || (&url.URL{Scheme: "https", Host: u.Host}).String() != raw {
		return "", invalid
	}
	port := u.Port()
	if port != "" {
		if _, ok := portNumber(port); !ok || port == "443" {
			return "", invalid
		}
	}

	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", invalid
		}
		host = httpHostname(ip)
		if ip.Is6() {
			host = "[" + host + "]"
		}
	} else if !originHostName(host) {
		return "", invalid
	}

	if port != "" {
		host += ":" + port
	}
	return "https://" + host, nil
}

// originHostName accepts only names already in Origin spelling: lowercase ASCII
// (Punycode for IDNs), no trailing dot and no numeric final label.
func originHostName(host string) bool {
	if len(host) > 253 || ipv4Suffix.MatchString(host) {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !nodeDNSLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// browserHost checks each Punycode label, as browsers refuse a malformed one.
var browserHost = idna.New(idna.ValidateLabels(true), idna.CheckHyphens(false), idna.BidiRule())

// joinedRedirect finds a second redirect pasted after a comma, whatever its
// scheme. It stops at the query, where a comma and a URL are the callback's data.
var joinedRedirect = regexp.MustCompile(`(?i)^[^?]*,[a-z][a-z0-9+.-]*:/`)

// validSameTabCallback reports whether raw is one HTTPS redirect on a host
// name, not two joined by a comma. The finishing page names its origin in a
// form-action policy, which takes only ASCII and cannot name an IP address.
// Some other letters have an ASCII lowercase, so those are refused first.
func validSameTabCallback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !owneroauth.ValidCallback(raw) || joinedRedirect.MatchString(raw) ||
		strings.ContainsFunc(u.Hostname(), func(r rune) bool { return r > unicode.MaxASCII }) {
		return false
	}
	host := strings.ToLower(u.Hostname())
	_, err = browserHost.ToASCII(host)
	return err == nil && originHostName(host)
}

var errSameTabHost = errors.New("--tailnet-same-tab-callback needs the public origin and --tailnet-url on the same host name")

// sameHostName compares two origins without their ports, as browsers do when
// they decide where a cookie goes.
func sameHostName(a, b string) bool {
	x, errX := url.Parse(a)
	y, errY := url.Parse(b)
	return errX == nil && errY == nil && x.Hostname() == y.Hostname()
}

// tailnetApproval validates the opt-in for private owner approval. The
// operator supplies the certificate; Croton changes no route or certificate.
func tailnetApproval(bind, owner, cert, key string, tailnet *owneroauth.Tailnet) (*privateListener, error) {
	address, err := netip.ParseAddrPort(bind)
	if err != nil || address.Addr().Zone() != "" || address.Port() == 0 || address.Port() == 443 ||
		!slices.ContainsFunc(tailscaleRanges, func(p netip.Prefix) bool { return p.Contains(address.Addr()) }) {
		return nil, errors.New("use --tailnet-bind with this node's Tailscale IP and a port other than 443")
	}
	if tailnet.Origin == "" || !tailnetIDPattern.MatchString(tailnet.TailnetID) {
		return nil, errors.New("tailnet approval needs --tailnet-url and --tailnet-id")
	}
	// Approval links use the origin, so it must name the private listener's
	// port. An origin without a port means 443, which no bind may use.
	if origin, err := url.Parse(tailnet.Origin); err != nil || origin.Port() != strconv.Itoa(int(address.Port())) {
		return nil, errors.New("--tailnet-url must use the port of --tailnet-bind")
	}
	tailnet.Owner, err = strconv.ParseInt(owner, 10, 64)
	if err != nil || tailnet.Owner <= 0 || strconv.FormatInt(tailnet.Owner, 10) != owner {
		return nil, errors.New("use --tailnet-owner with the owner's numeric Tailscale user ID")
	}

	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, errors.New("tailnet TLS unavailable")
	}
	tailnet.CLI, err = exec.LookPath("tailscale")
	if err != nil {
		return nil, errors.New("cannot find the Tailscale CLI. Check PATH")
	}

	return &privateListener{address: address, tls: &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}}, nil
}
