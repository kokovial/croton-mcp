// Command croton-mcp serves mail tools over stdio or terminal-paired loopback HTTP.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/config"
	"github.com/kokovial/croton-mcp/internal/forwardpolicy"
	"github.com/kokovial/croton-mcp/internal/mcpserver"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/stdioframe"
)

var errNoOwnerTerminal = errors.New("owner terminal unavailable")

// watchAfter starts watch-inbox's waits. Only tests change it.
var watchAfter = time.After

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stderr, owneroauth.Defaults()); err != nil {
		// An audit line stalled on stderr may still hold its write lock, so
		// the error gets the same one-second bound before exit.
		waitForCleanup(func() { fmt.Fprintf(os.Stderr, "croton-mcp: %v\n", err) })
		os.Exit(1)
	}
}

func run(ctx context.Context, arguments []string, stderr io.Writer, settings owneroauth.Settings) error {
	return runCLI(ctx, arguments, stderr, settings, confirmFunnel)
}

func runCLI(ctx context.Context, arguments []string, stderr io.Writer, settings owneroauth.Settings, confirm func(context.Context, tailscaleFunnel) error) error {
	command := ""
	forwardOwner := false
	if len(arguments) > 0 && !strings.HasPrefix(arguments[0], "-") {
		command, arguments = arguments[0], arguments[1:]
		switch command {
		case "setup", "pair", "approve", "clients", "unpair", "upload-pair", "upload-unpair", "watch-inbox", "webhook-test":
			tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
			if err != nil {
				return errNoOwnerTerminal
			}
			defer tty.Close()

			if command == "setup" {
				return runSetup(arguments, tty)
			}
			if command == "watch-inbox" {
				terminal := watchTerminal{tty, int(tty.Fd())}
				return runWatchInbox(ctx, arguments, terminal, terminal.foreground, stderr, watchAfter)
			}
			if command == "webhook-test" {
				return runHookTest(ctx, arguments, tty)
			}
			if strings.HasPrefix(command, "upload-") {
				return runUpload(ctx, command, arguments, tty, uploadClient, openKeychain)
			}
			return runOwnerCommand(ctx, command, arguments, tty)
		case "upload":
			// A local agent runs this without a terminal: stdout gets the handle alone.
			return runUpload(ctx, command, arguments, os.Stdout, uploadClient, openKeychain)
		case "upload-local":
			return runLocalUpload(ctx, arguments, os.Stdout)
		case "limits", "allow", "forget":
			forwardOwner = true
		case "serve", "init-forward-state", "doctor", "setup-send":
		default:
			return errors.New("invalid command")
		}
	}

	flags := flag.NewFlagSet("croton-mcp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var configPath, bind, authorizer, cert, key, dir, publicOrigin, publicMode string
	var tailnetBind, tailnetOwner, tailnetCert, tailnetKey string
	// Any value given was invalid, even if a later one is not.
	var badTailnetURL, badDraftCallback, badSameTabCallback bool
	var localUpload bool
	flags.StringVar(&configPath, "config", "", "absolute path to the Croton configuration file")
	if command == "serve" {
		flags.Func("base-path", "absolute URL path prefix for MCP and owner OAuth", func(raw string) error {
			path, err := url.ParseRequestURI(raw)
			if err != nil || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasSuffix(raw, "/") ||
				strings.ContainsAny(raw, "%?#[]") || path.EscapedPath() != raw {
				return errors.New("invalid base path")
			}
			for segment := range strings.SplitSeq(path.Path, "/") {
				if segment == "." || segment == ".." {
					return errors.New("invalid base path")
				}
			}

			settings.BasePath = path.Path
			return nil
		})
		flags.StringVar(&publicMode, "public", "", "publish with tailscale")
		flags.Func("public-url", "external HTTPS origin of the owner-managed proxy", func(raw string) error {
			var err error
			publicOrigin, err = parsePublicOrigin(raw)
			return err
		})
		flags.StringVar(&dir, "state-dir", "", "private owner state directory")
		flags.StringVar(&bind, "bind", "127.0.0.1:8787", "loopback IP and port")
		flags.StringVar(&authorizer, "authorizer", "", "owner")
		flags.StringVar(&cert, "tls-cert", "", "HTTPS certificate")
		flags.StringVar(&key, "tls-key", "", "HTTPS private key")
		flags.StringVar(&tailnetBind, "tailnet-bind", "", "Tailscale IP and port for private owner approval")
		// Bad values of this and the callbacks are reported after parsing, so
		// the error can name the callback's flag.
		flags.Func("tailnet-url", "HTTPS origin of the private approval listener", func(raw string) error {
			origin, err := parsePrivateOrigin(raw)
			if err != nil {
				origin, badTailnetURL = raw, true
			}
			settings.Tailnet.Origin = origin
			return nil
		})
		flags.StringVar(&settings.Tailnet.TailnetID, "tailnet-id", "", "stable ID of the owner's tailnet")
		flags.StringVar(&tailnetOwner, "tailnet-owner", "", "owner's Tailscale user ID")
		flags.StringVar(&tailnetCert, "tailnet-tls-cert", "", "private approval HTTPS certificate")
		flags.StringVar(&tailnetKey, "tailnet-tls-key", "", "private approval HTTPS private key")
		flags.Func("tailnet-draft-callback", "the one HTTPS redirect that private approval may grant mail.read and mail.draft", func(raw string) error {
			settings.Tailnet.DraftCallback = raw
			badDraftCallback = badDraftCallback || !owneroauth.ValidCallback(raw)
			return nil
		})
		flags.Func("tailnet-same-tab-callback", "the one HTTPS redirect whose sign-in the owner may approve in the same browser tab", func(raw string) error {
			settings.Tailnet.SameTabCallback = raw
			badSameTabCallback = badSameTabCallback || !validSameTabCallback(raw)
			return nil
		})
		flags.BoolVar(&localUpload, "local-upload", false, "let every program of the serving user stage draft files on this Linux host")
		flags.DurationVar(&settings.PairingWindow, "pairing-window", settings.PairingWindow, "registration and authorization window")
		flags.IntVar(&settings.PendingLimit, "pending-limit", settings.PendingLimit, "maximum pending registrations")
		flags.DurationVar(&settings.CodeLifetime, "code-lifetime", settings.CodeLifetime, "authorization code lifetime")
		flags.DurationVar(&settings.AccessLifetime, "access-lifetime", settings.AccessLifetime, "access token lifetime")
	}
	// Accept the owner operand on either side of --config.
	if forwardOwner && len(arguments) > 1 {
		name, _, _ := strings.Cut(arguments[0], "=")
		if name != "--config" && name != "-config" && name != "--" {
			arguments = append(arguments[1:], "--", arguments[0])
		}
	}
	err := flags.Parse(arguments)
	// The callbacks are checked before other argument errors, because a flag
	// without its value ends the command or takes the next flag as one. When it
	// ends the command, every flag before it was read.
	bare := err != nil && strings.HasPrefix(err.Error(), "flag needs an argument: ")
	alone := tailnetBind == "" || tailnetOwner == "" || tailnetCert == "" || tailnetKey == "" || settings.Tailnet.Origin == "" || settings.Tailnet.TailnetID == ""
	for _, callback := range []struct {
		flag, value, form, needs string
		bad                      bool
	}{
		{"-tailnet-same-tab-callback", settings.Tailnet.SameTabCallback, "one exact HTTPS redirect URL on a host name",
			"--tailnet-bind, --tailnet-url, --tailnet-id, --tailnet-owner, --tailnet-tls-cert and --tailnet-tls-key", badSameTabCallback},
		{"-tailnet-draft-callback", settings.Tailnet.DraftCallback, "one exact HTTPS redirect URL", "every other --tailnet flag", badDraftCallback},
	} {
		if callback.bad || bare && strings.HasSuffix(err.Error(), " "+callback.flag) {
			return errors.New("use -" + callback.flag + " with " + callback.form)
		}
		if command == "serve" && callback.value == "" && slices.ContainsFunc(arguments, func(arg string) bool {
			return strings.HasPrefix(arg, "-"+callback.flag) || strings.HasPrefix(arg, callback.flag)
		}) {
			return errors.New("cannot read -" + callback.flag + ". Check the flags before it")
		}
		if callback.value != "" && (err == nil || bare) && alone {
			return errors.New("-" + callback.flag + " needs " + callback.needs)
		}
	}
	if err != nil || badTailnetURL || (!forwardOwner && flags.NArg() != 0) {
		return errors.New("invalid arguments")
	}
	if command == "serve" && dir == "" {
		var err error
		dir, err = owneroauth.DefaultDir()
		if err != nil {
			return err
		}
	}
	if configPath == "" {
		return errors.New("usage: croton-mcp --config <absolute path>")
	}

	// Only the servers need graceful shutdown. Keep terminal prompts interruptible.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()

	loaded, err := config.Load(configPath)
	if err != nil {
		return err
	}

	auditor := mcpserver.NewAuditor(loaded.Audit, stderr)

	if command == "serve" {
		if authorizer != "owner" {
			return errors.New("HTTP authorizer unavailable")
		}
		if loaded.Forward.Enabled {
			return errors.New("HTTP requires forward.enabled to be false")
		}
		address, err := netip.ParseAddrPort(bind)
		if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 {
			return errors.New("invalid loopback bind")
		}
		if localUpload && runtime.GOOS != "linux" {
			return errLocalUploadOS
		}

		var private *privateListener
		if tailnetBind != "" || tailnetOwner != "" || tailnetCert != "" || tailnetKey != "" || settings.Tailnet != (owneroauth.Tailnet{}) {
			private, err = tailnetApproval(tailnetBind, tailnetOwner, tailnetCert, tailnetKey, &settings.Tailnet)
			if err != nil {
				return err
			}
		}

		var funnel *tailscaleFunnel
		if publicMode != "" {
			if publicMode != "tailscale" || publicOrigin != "" || cert != "" || key != "" {
				return errors.New("use --public=tailscale with a plain loopback backend and no --public-url")
			}

			funnel, err = approveFunnel(ctx, address, settings.BasePath, func(ctx context.Context, f tailscaleFunnel) error {
				// Refuse a host name serveHTTP would refuse before asking the owner to publish it.
				if settings.Tailnet.SameTabCallback != "" && !sameHostName("https://"+f.node.host, settings.Tailnet.Origin) {
					return errSameTabHost
				}
				return confirm(ctx, f)
			})
			if err != nil {
				return err
			}
			publicOrigin = "https://" + funnel.node.host
		}

		return serveHTTP(ctx, loaded, address, dir, cert, key, publicOrigin, settings, auditor, funnel, private, localUpload)
	}

	if command == "doctor" {
		return runDoctor(ctx, loaded, stderr)
	}
	if command == "setup-send" {
		return runSetupSend(ctx, loaded, stderr)
	}

	if command == "init-forward-state" || forwardOwner {
		validated, err := bridge.ValidateConfig(loaded)
		if err != nil {
			return err
		}
		// Remote forwards share this state without enabling stdio submission.
		if !loaded.Forward.SMTPConfigured() {
			return errors.New("forward SMTP settings missing")
		}
		if err := loaded.Forward.ValidateSMTP(validated.IMAP.Host); err != nil {
			return err
		}

		if command == "init-forward-state" {
			return forwardpolicy.Initialize(loaded.Forward.StateDir)
		}

		return runForwardOwner(ctx, loaded.Forward, validated.IMAP, command, flags.Args(), stderr)
	}

	adapter, err := bridge.NewAdapter(loaded)
	if err != nil {
		return err
	}
	adapter.AuditGate(auditor.Gate)
	// Logout keeps its command timeout; then queued audit lines, the close
	// gate line included, get one second to reach stderr.
	defer func() {
		_ = adapter.Close()
		waitForCleanup(auditor.Flush)
	}()

	options := mcpserver.Options{Mail: adapter, Triage: adapter, Forward: mcpserver.NewForwardPreviews(adapter), Audit: auditor, Writes: loaded.Writes.On(), WriteGroups: loaded.Writes.Groups, ExportDir: loaded.Attachments.ExportDir}
	options.Forward.Submission = loaded.Forward

	server := mcpserver.New(options)

	return mcpserver.Serve(ctx, server, stdioframe.NewTransport(os.Stdin, os.Stdout))
}

func runOwnerCommand(ctx context.Context, command string, args []string, tty io.ReadWriter) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("state-dir", "", "private owner state directory")

	// A client ID on either side of --state-dir can start with a dash.
	var id string
	if command == "unpair" && len(args) > 0 {
		flagName, _, _ := strings.Cut(args[0], "=")
		if flagName == "--state-dir" || flagName == "-state-dir" || flagName == "--" {
			id, args = args[len(args)-1], args[:len(args)-1]
		} else {
			id, args = args[0], args[1:]
		}
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("invalid arguments")
	}

	if *dir == "" {
		var err error
		*dir, err = owneroauth.DefaultDir()
		if err != nil {
			return err
		}
	}

	if command == "clients" || command == "unpair" {
		return owneroauth.Admin(ctx, *dir, command, id, tty)
	}

	return owneroauth.Terminal(ctx, *dir, command, tty)
}

func serveHTTP(ctx context.Context, cfg bridge.Config, address netip.AddrPort, dir, cert, key, publicOrigin string, settings owneroauth.Settings, auditor *mcpserver.Auditor, funnel *tailscaleFunnel, private *privateListener, localUpload bool) (err error) {
	hostPort := net.JoinHostPort(httpHostname(address.Addr()), strconv.Itoa(int(address.Port())))
	origin := "http://" + strings.TrimSuffix(hostPort, ":80")
	var tlsConfig *tls.Config
	if cert != "" || key != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return errors.New("HTTP TLS unavailable")
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		origin = "https://" + strings.TrimSuffix(hostPort, ":443")
	}

	if publicOrigin != "" {
		origin = publicOrigin
		settings.BehindHTTPSProxy = true
	}
	// The private listener recognizes the browser by the public page's cookie.
	if settings.Tailnet.SameTabCallback != "" && !sameHostName(origin, settings.Tailnet.Origin) {
		return errSameTabHost
	}

	validated, err := bridge.ValidateConfig(cfg)
	if err != nil {
		return err
	}
	adapter, err := bridge.NewAdapter(cfg)
	if err != nil {
		return err
	}
	adapter.AuditGate(auditor.Gate)
	// Close gets one second. With auditing on, the flush then gets one more,
	// first for a late Close to queue its gate line and then for queued lines
	// to reach stderr.
	closed := make(chan struct{})
	if auditor != nil {
		defer waitForCleanup(func() {
			<-closed
			auditor.Flush()
		})
	}
	defer waitForCleanup(func() {
		_ = adapter.Close()
		close(closed)
	})

	settings.SetWrites(cfg.Writes)
	settings.RemoteForward = settings.RemoteWrites && cfg.Forward.SMTPConfigured()
	var forward *bridge.ForwardConfig
	if settings.RemoteForward {
		if err := cfg.Forward.ValidateSMTP(validated.IMAP.Host); err != nil {
			return err
		}
		forward = &cfg.Forward
	}
	exportDir := settings.SetExport(cfg.Attachments)
	if auditor != nil {
		settings.Audit = auditor.OAuth
	}
	authority, err := owneroauth.Open(dir, origin, settings)
	if err != nil {
		return err
	}
	var stopOwner func()
	defer waitForCleanup(func() {
		if stopOwner != nil {
			stopOwner()
		}
		_ = authority.Close()
	})

	var dispatchWrite func(string, string, func()) bool
	if settings.RemoteWrites {
		dispatchWrite = authority.DispatchWrite
	}
	localUpload = localUpload && settings.RemoteWrites
	// Only the private listener and the upload socket take files, so only
	// with one of them does create_draft take an upload. They share one slot.
	var uploads *mcpserver.DraftUploads
	if private != nil || localUpload {
		uploads = mcpserver.NewDraftUploads(adapter, authority.UploadRoutes(localUpload))
	}
	handler, err := mcpserver.NewHTTP(origin, settings, publicOrigin != "", adapter, dispatchWrite, forward, exportDir, uploads, auditor, time.Duration(validated.IMAP.CommandTimeoutMs)*time.Millisecond, validated.Bounds, authority.Access, authority)
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", address.String())
	if err != nil {
		return errors.New("HTTP listener unavailable")
	}
	defer listener.Close()

	// Each dedicated listener runs as long as the main one: when any of them
	// stops, all do.
	ctx, cancel := context.WithCancel(ctx)
	var dedicated []chan error
	defer func() {
		cancel()
		for _, done := range dedicated {
			err = errors.Join(err, <-done)
		}
	}()
	serveDedicated := func(listener net.Listener, handler http.Handler) {
		done := make(chan error, 1)
		dedicated = append(dedicated, done)
		go func() {
			done <- runHTTP(ctx, listener, handler)
			cancel()
		}()
	}
	if private != nil {
		// A dedicated listener, never behind a proxy, so each peer is the accepted socket.
		raw, listenErr := net.Listen("tcp", private.address.String())
		if listenErr != nil {
			return errors.New("tailnet listener unavailable")
		}
		serveDedicated(tls.NewListener(raw, private.tls), authority.PrivateHandler(uploads))
	}
	if localUpload {
		socket, listenErr := authority.ListenUpload()
		if listenErr != nil {
			return errors.New("upload socket unavailable")
		}
		serveDedicated(socket, authority.LocalHandler(uploads))
	}
	stopOwner, err = authority.ListenOwner(ctx)
	if err != nil {
		return err
	}
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}

	if funnel == nil {
		return runHTTP(ctx, listener, handler)
	}

	if funnel.stale {
		// Hold the bind without accepting requests from the existing route.
		if err := funnel.recheck(ctx, funnel.published, true); err != nil {
			return err
		}
		if err := funnel.clear(ctx); err != nil {
			return err
		}
	}

	return funnel.serve(ctx, listener, handler)
}

// After the one-second HTTP drain, owner IPC and database cleanup share one
// second, and Bridge logout has another even if owner cleanup stalls.
func waitForCleanup(cleanup func()) {
	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
	}
}

func runHTTP(parent context.Context, listener net.Listener, handler http.Handler) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var sockets sync.Map // net.Conn to underlying transport

	server := &http.Server{
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      70 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
		ConnState: func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				raw := conn
				if secured, ok := conn.(*tls.Conn); ok {
					raw = secured.NetConn()
				}
				sockets.Store(conn, raw)
			case http.StateClosed:
				sockets.Delete(conn)
			}
		},
	}
	// The upload socket takes one request per connection.
	server.SetKeepAlivesEnabled(listener.Addr().Network() != "unix")
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	err := server.Serve(listener)
	cancel()

	// Reserve time for owner IPC and Bridge logout within the CLI exit budget.
	drain, stopDrain := context.WithTimeout(context.Background(), time.Second)
	defer stopDrain()
	drained := make(chan struct{})
	go func() {
		if server.Shutdown(drain) == nil {
			close(drained)
		}
	}()

	select {
	case <-drained:
	case <-drain.Done():
		// Close underneath TLS even if Shutdown is stuck writing close_notify.
		sockets.Range(func(_, raw any) bool {
			_ = raw.(net.Conn).Close()
			return true
		})
	}

	if !errors.Is(err, net.ErrClosed) || parent.Err() == nil {
		return errors.New("HTTP listener unavailable")
	}
	return nil
}
