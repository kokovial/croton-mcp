package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/kokovial/croton-mcp/internal/config"
)

// hookTransport reaches only the address it is given: it takes no proxy from
// the environment. Each request has a new connection, which it never retries.
// An http.Client would parse a redirect's Location even if told not to follow
// it, and lose the reply's status when that fails.
var hookTransport = &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10}

// runHookTest sends one synthetic event to the owner's loopback receiver after
// confirmation on the owner's terminal. It reads no mail configuration.
func runHookTest(ctx context.Context, arguments []string, tty io.ReadWriter) error {
	flags := flag.NewFlagSet("webhook-test", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("hook", "", "absolute path to the webhook file")
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return errors.New("invalid arguments")
	}
	if *path == "" {
		return errors.New("usage: croton-mcp webhook-test --hook <absolute path>")
	}

	hook, err := config.LoadHook(*path)
	if err != nil {
		return err
	}

	if _, err := fmt.Fprintf(tty, "webhook-test sends one signed test event, which holds no mail, to\n%s\n\nType yes to send it: ", hookDestination(hook)); err != nil {
		return errNoOwnerTerminal
	}
	line, err := bufio.NewReader(tty).ReadSlice('\n')
	if err != nil || strings.TrimSpace(string(line)) != "yes" {
		return errors.New("webhook-test cancelled; nothing was sent")
	}

	status := newHookEvent(hook, "webhook_test", 0).post(ctx)
	if status == 0 {
		return errors.New("webhook-test failed: no valid HTTP reply from the receiver within 5 seconds. It may still have received the event, which is not sent again")
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("webhook-test failed: the receiver answered HTTP %d, not 2xx. The event is not sent again", status)
	}
	if _, err := fmt.Fprintf(tty, "\nThe receiver answered HTTP %d. That alone does not prove that it checked the signature.\n", status); err != nil {
		return errNoOwnerTerminal
	}
	return nil
}

func hookDestination(hook config.Hook) string {
	return fmt.Sprintf("http://127.0.0.1:%d/croton/events", hook.Port)
}

// hookEvent is one signed event. Every post of it sends the same bytes.
type hookEvent struct {
	destination, signature string
	body                   []byte
}

func newHookEvent(hook config.Hook, kind string, count int) hookEvent {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	body := fmt.Appendf(nil, `{"type":%q,"eventId":"%x","issuedAt":%d,"count":%d}`, kind, id, time.Now().Unix(), count)
	mac := hmac.New(sha256.New, hook.Key)
	mac.Write(body)
	return hookEvent{hookDestination(hook), hex.EncodeToString(mac.Sum(nil)), body}
}

// post sends the event once and returns the reply's status, or 0 without a
// valid reply. The transport's own error can quote the reply, so it is dropped.
func (e hookEvent) post(ctx context.Context) int {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.destination, bytes.NewReader(e.body))
	if err != nil {
		return 0
	}
	// Without this, closing an unread reply reads on into its body.
	request.Close = true
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Croton-Signature", e.signature)

	// The transport logs what a receiver sends before it gets the request.
	log.SetOutput(io.Discard)
	response, err := hookTransport.RoundTrip(request)
	if err != nil {
		return 0
	}
	_ = response.Body.Close()
	return response.StatusCode
}
