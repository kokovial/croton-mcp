//go:build linux || darwin

package main

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wevial/croton-mcp/internal/owneroauth"
)

func TestTailnetServeOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://node.tail.test":           "https://node.tail.test",
		"https://node.tail.test:8443":      "https://node.tail.test:8443",
		"https://node.tail.test:":          "https://node.tail.test",
		"https://xn--mnchen-3ya.tail.test": "https://xn--mnchen-3ya.tail.test",
		"https://100.64.0.1":               "https://100.64.0.1",
		"https://100.64.0.1:8443":          "https://100.64.0.1:8443",
		"https://[fd7a:115c:a1e0::1]:8443": "https://[fd7a:115c:a1e0::1]:8443",
		"https://[FD7A:115C:A1E0:0:0::1]":  "https://[fd7a:115c:a1e0::1]",
		"https://[::ffff:100.64.0.1]":      "https://[::ffff:6440:1]",
	} {
		if got, err := parsePrivateOrigin(raw); err != nil || got != want {
			t.Errorf("parsePrivateOrigin(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}

	for _, raw := range []string{
		"", "node.tail.test", "http://node.tail.test", "https://", "https://:8443",
		"https://node.tail.test:443", "https://node.tail.test:0",
		"https://node.tail.test:08443", "https://node.tail.test:65536", "https://node.tail.test/",
		"https://node.tail.test/approve", "https://node.tail.test?", "https://node.tail.test#",
		"https://owner@node.tail.test", "https://Node.tail.test", "https://node.tail.test.",
		"https://node..test", "https://node_tail.test", "https://-node.tail.test", "https://münchen.tail.test",
		"https://node.123", "https://100.064.0.1", "https://0x64.0x40.0.1", "https://[fe80::1%25eth0]",
		"https://fd7a:115c:a1e0::1", "https://node%2Etail.test",
	} {
		t.Run(raw, func(t *testing.T) {
			args := []string{"serve", "--tailnet-url", raw}
			if err := run(t.Context(), args, io.Discard, owneroauth.Defaults()); err == nil || err.Error() != "invalid arguments" {
				t.Fatal("invalid tailnet origin did not fail flag parsing")
			}
		})
	}
}

func TestTailnetServeStartup(t *testing.T) {
	config := writeServerConfig(t, fixtureBridge(t))
	dir := httpStateDir(t)
	tlsDir := t.TempDir()
	testTLS(t, tlsDir)
	cert, key := filepath.Join(tlsDir, "cert.pem"), filepath.Join(tlsDir, "key.pem")
	cli := t.TempDir()
	if err := os.WriteFile(filepath.Join(cli, "tailscale"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", cli)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bind := probe.Addr().String()
	probe.Close()

	const (
		badBind   = "use --tailnet-bind with this node's Tailscale IP and a port other than 443"
		badOrigin = "tailnet approval needs --tailnet-url and --tailnet-id"
		badOwner  = "use --tailnet-owner with the owner's numeric Tailscale user ID"
		badPort   = "--tailnet-url must use the port of --tailnet-bind"
	)
	serve := func(flags map[string]string) []string {
		args := []string{"serve", "--config", config, "--authorizer", "owner", "--state-dir", dir, "--bind", bind}
		for name, value := range flags {
			args = append(args, "--"+name, value)
		}
		return args
	}
	valid := func(edit map[string]string) map[string]string {
		flags := map[string]string{
			"tailnet-bind": "100.64.0.0:8443", "tailnet-url": "https://node.tail.test:8443", "tailnet-id": "Towner.test",
			"tailnet-owner": "7", "tailnet-tls-cert": cert, "tailnet-tls-key": key,
		}
		for name, value := range edit {
			if value == "" {
				delete(flags, name)
			} else {
				flags[name] = value
			}
		}
		return flags
	}

	type startup struct {
		name  string
		flags map[string]string
		want  string
	}
	tests := []startup{
		{"id only", map[string]string{"tailnet-id": "Towner.test"}, badBind},
		{"owner only", map[string]string{"tailnet-owner": "7"}, badBind},
		{"cert only", map[string]string{"tailnet-tls-cert": cert}, badBind},
		{"missing url", valid(map[string]string{"tailnet-url": ""}), badOrigin},
		{"missing id", valid(map[string]string{"tailnet-id": ""}), badOrigin},
		{"bad id", valid(map[string]string{"tailnet-id": "T owner"}), badOrigin},
		{"default port", valid(map[string]string{"tailnet-url": "https://node.tail.test"}), badPort},
		{"other port", valid(map[string]string{"tailnet-url": "https://node.tail.test:9443"}), badPort},
		{"missing owner", valid(map[string]string{"tailnet-owner": ""}), badOwner},
		{"missing cert", valid(map[string]string{"tailnet-tls-cert": ""}), "tailnet TLS unavailable"},
		{"missing key", valid(map[string]string{"tailnet-tls-key": ""}), "tailnet TLS unavailable"},
		{"swapped TLS", valid(map[string]string{"tailnet-tls-cert": key, "tailnet-tls-key": cert}), "tailnet TLS unavailable"},
		// Neither address is ever assigned to a node, so validation passes and binding fails.
		{"IPv4", valid(nil), "tailnet listener unavailable"},
		{"IPv6", valid(map[string]string{"tailnet-bind": "[fd7a:115c:a1e0::]:8443", "tailnet-url": "https://[fd7a:115c:a1e0::1]:8443"}), "tailnet listener unavailable"},
	}
	for _, bad := range []string{
		"100.64.0.1", "100.64.0.1:0", "100.64.0.1:443", "[fd7a:115c:a1e0::1]:443", "100.64.0.1:65536", ":8443", "0.0.0.0:8443", "[::]:8443", "127.0.0.1:8443",
		"192.0.2.1:8443", "100.63.255.255:8443", "100.128.0.1:8443", "[fd7a:115c:a1e1::1]:8443",
		"[fd7a:115c:a1e0::1%eth0]:8443", "[::ffff:100.64.0.1]:8443", "node.tail.test:8443",
	} {
		tests = append(tests, startup{"bind " + bad, valid(map[string]string{"tailnet-bind": bad}), badBind})
	}
	for _, bad := range []string{"0", "-7", "07", "+7", "owner.test", "9223372036854775808"} {
		tests = append(tests, startup{"owner " + bad, valid(map[string]string{"tailnet-owner": bad}), badOwner})
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := run(ctx, serve(test.flags), io.Discard, owneroauth.Defaults()); err == nil || err.Error() != test.want {
				t.Fatalf("startup error = %v, want %s", err, test.want)
			}
		})
	}

	t.Run("missing CLI", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if err := run(t.Context(), serve(valid(nil)), io.Discard, owneroauth.Defaults()); err == nil || err.Error() != "cannot find the Tailscale CLI. Check PATH" {
			t.Fatalf("startup error = %v, want missing CLI", err)
		}
	})

	t.Run("settings", func(t *testing.T) {
		tailnet := owneroauth.Tailnet{Origin: "https://node.tail.test:8443", TailnetID: "Towner.test"}
		private, err := tailnetApproval("100.64.0.1:8443", "7", cert, key, &tailnet)
		if err != nil {
			t.Fatal(err)
		}
		if private.address.String() != "100.64.0.1:8443" || len(private.tls.Certificates) != 1 ||
			tailnet.Owner != 7 || tailnet.CLI != filepath.Join(cli, "tailscale") {
			t.Fatal("tailnet approval did not carry the validated settings")
		}
	})
}

func TestTailnetDraftCallback(t *testing.T) {
	const (
		callback = "https://client.test/callback"
		alone    = "--tailnet-draft-callback needs every other --tailnet flag"
		invalid  = "use --tailnet-draft-callback with one exact HTTPS redirect URL"
		unread   = "cannot read --tailnet-draft-callback. Check the flags before it"
	)
	config := writeServerConfig(t, fixtureBridge(t))
	dir := httpStateDir(t)
	missing := filepath.Join(t.TempDir(), "missing.pem")
	others := []string{
		"--tailnet-bind=100.64.0.0:8443", "--tailnet-url=https://node.tail.test:8443", "--tailnet-id=Towner.test",
		"--tailnet-owner=7", "--tailnet-tls-cert=" + missing, "--tailnet-tls-key=" + missing,
	}
	requireError := func(t *testing.T, want string, flags ...string) {
		t.Helper()
		args := append([]string{"serve", "--config", config, "--authorizer", "owner", "--state-dir", dir}, flags...)
		if err := run(t.Context(), args, io.Discard, owneroauth.Defaults()); err == nil || err.Error() != want {
			t.Errorf("%q: startup error = %v, want %s", flags, err, want)
		}
	}
	with := func(value string, flags ...string) []string {
		return append([]string{"--tailnet-draft-callback", value}, flags...)
	}

	// The missing settings are reported before unrelated ones.
	requireError(t, alone, with(callback)...)
	requireError(t, alone, with(callback, "--config=", "--authorizer=", "--bind=")...)
	requireError(t, alone, with(callback, "--bind")...)
	for i, other := range others {
		// Each other setting is needed, whether it is left out, empty or bare.
		name, _, _ := strings.Cut(other, "=")
		rest := slices.Delete(slices.Clone(others), i, i+1)
		requireError(t, alone, with(callback, rest...)...)
		requireError(t, alone, with(callback, append([]string{name + "="}, rest...)...)...)
		requireError(t, alone, append([]string{name + "="}, with(callback, rest...)...)...)
		requireError(t, alone, with(callback, append(slices.Clone(rest), name)...)...)
		// Bare before the callback flag, it takes that flag as its value.
		requireError(t, unread, append([]string{name, "--tailnet-draft-callback=" + callback}, rest...)...)
		requireError(t, unread, append([]string{name, "-tailnet-draft-callback", callback}, rest...)...)
	}
	requireError(t, unread, append([]string{"--pending-limit=x"}, with(callback, others...)...)...)
	// A setting that is given but wrong is not reported as missing, and a
	// valid one before or after it does not hide it.
	badURL := "--tailnet-url=http://node.tail.test:8443"
	requireError(t, "invalid arguments", with(callback, append(slices.Clone(others), badURL)...)...)
	requireError(t, "invalid arguments", with(callback, append([]string{badURL}, others...)...)...)
	requireError(t, "invalid arguments", with(callback, append([]string{badURL}, slices.Delete(slices.Clone(others), 1, 2)...)...)...)
	requireError(t, "invalid arguments", with(callback, append(slices.Clone(others), "--bind")...)...)
	// Nor is one that the parser never reached.
	requireError(t, "invalid arguments", with(callback, append([]string{"--pending-limit=x"}, others...)...)...)
	for _, value := range []string{
		"", "client.test/callback", "http://client.test/callback", "http://127.0.0.1/callback", "app.test:/callback", "https://", "https:///callback",
		callback + "#", callback + "#part", "https://owner@client.test/callback", "https://client.test:0/callback", callback + "?code=1",
		callback + " https://other.test/callback", callback + "?source=test https://other.test/callback", " " + callback, "https://client.test/" + strings.Repeat("a", 2048),
	} {
		requireError(t, invalid, with(value, others...)...)
		// A valid callback before or after it does not hide it.
		requireError(t, invalid, with(value, with(callback, others...)...)...)
		requireError(t, invalid, with(callback, with(value, others...)...)...)
		requireError(t, invalid, append([]string{"--tailnet-url="}, with(value)...)...)
	}
	// Without its value, the flag ends the command or takes the next flag as one.
	for _, bare := range []string{"--tailnet-draft-callback", "-tailnet-draft-callback"} {
		requireError(t, invalid, append(slices.Clone(others), bare)...)
	}
	requireError(t, invalid, with("--bind", append([]string{"127.0.0.1:8787"}, others...)...)...)
	// An accepted callback leaves startup to the next check, the missing certificate.
	for _, value := range []string{callback, callback + "/", callback + "?source=test", "https://client.test:8443/callback"} {
		requireError(t, "tailnet TLS unavailable", with(value, others...)...)
	}
}

func TestSameTabStartup(t *testing.T) {
	const (
		callback = "https://client.test/callback"
		alone    = "--tailnet-same-tab-callback needs --tailnet-bind, --tailnet-url, --tailnet-id, --tailnet-owner, --tailnet-tls-cert and --tailnet-tls-key"
		invalid  = "use --tailnet-same-tab-callback with one exact HTTPS redirect URL on a host name"
		unread   = "cannot read --tailnet-same-tab-callback. Check the flags before it"
	)
	config := writeServerConfig(t, fixtureBridge(t))
	dir := httpStateDir(t)
	missing := filepath.Join(t.TempDir(), "missing.pem")
	others := []string{
		"--tailnet-bind=100.64.0.0:8443", "--tailnet-url=https://node.tail.test:8443", "--tailnet-id=Towner.test",
		"--tailnet-owner=7", "--tailnet-tls-cert=" + missing, "--tailnet-tls-key=" + missing,
	}
	requireError := func(want string, flags ...string) {
		t.Helper()
		args := append([]string{"serve", "--config", config, "--authorizer", "owner", "--state-dir", dir}, flags...)
		if err := run(t.Context(), args, io.Discard, owneroauth.Defaults()); err == nil || err.Error() != want {
			t.Errorf("%q: startup error = %v, want %s", flags, err, want)
		}
	}
	with := func(value string, flags ...string) []string {
		return append([]string{"--tailnet-same-tab-callback", value}, flags...)
	}

	requireError(alone, with(callback)...)
	requireError(alone, with(callback, "--tailnet-draft-callback", callback)...)
	for i, other := range others {
		name, _, _ := strings.Cut(other, "=")
		rest := slices.Delete(slices.Clone(others), i, i+1)
		requireError(alone, with(callback, rest...)...)
		requireError(unread, append([]string{name}, append(with(callback), rest...)...)...)
	}
	for _, value := range []string{
		"", "client.test/callback", "http://client.test/callback", "http://127.0.0.1/callback", callback + "#part", "https://owner@client.test/callback",
		"https://client.test:0/callback", callback + "?code=1", callback + " https://other.test/callback", callback + "," + callback,
		"https://127.0.0.1/callback", "https://192.0.2.1/callback", "https://192.0.2.1./callback", "https://[2001:db8::1]/callback", "https://0x7f.1/callback",
		"https://client.test./callback", "https://client_app.test/callback", "https://*.client.test/callback", "https://client.test;/callback", "https://b\u00fccher.test/callback",
	} {
		requireError(invalid, with(value, others...)...)
		requireError(invalid, with(value, with(callback, others...)...)...)
	}
	requireError(invalid, append(slices.Clone(others), "--tailnet-same-tab-callback")...)
	// An accepted callback leaves startup to the next check, the missing
	// certificate, with or without a draft callback.
	for _, value := range []string{callback, callback + "?source=test", "https://Client.test:8443/callback"} {
		requireError("tailnet TLS unavailable", with(value, others...)...)
		requireError("tailnet TLS unavailable", with(value, append([]string{"--tailnet-draft-callback=https://other.test/callback"}, others...)...)...)
	}
}
