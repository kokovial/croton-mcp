package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// hookClient reaches only the address it is given: its transport takes no
// proxy from the environment, and it follows no redirect. Each request has a
// new connection, which the transport never retries.
var hookClient = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// hookEvent is the whole body of an event. It never holds mail.
type hookEvent struct {
	Type     string `json:"type"`
	EventID  string `json:"eventId"`
	IssuedAt int64  `json:"issuedAt"`
	Count    int    `json:"count"`
}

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
	destination := fmt.Sprintf("http://127.0.0.1:%d/croton/events", hook.Port)

	if _, err := fmt.Fprintf(tty, "webhook-test sends one signed test event, which holds no mail, to\n%s\n\nType yes to send it: ", destination); err != nil {
		return errNoOwnerTerminal
	}
	line, err := bufio.NewReader(tty).ReadSlice('\n')
	if err != nil || strings.TrimSpace(string(line)) != "yes" {
		return errors.New("webhook-test cancelled; nothing was sent")
	}

	status, err := sendHookTest(ctx, destination, hook.Key)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("webhook-test failed: the receiver answered HTTP %d, not 2xx. The event is not sent again", status)
	}
	if _, err := fmt.Fprintf(tty, "\nThe receiver answered HTTP %d. That alone does not prove that it checked the signature.\n", status); err != nil {
		return errNoOwnerTerminal
	}
	return nil
}

// sendHookTest posts one signed test event and returns only the status of the
// reply.
func sendHookTest(ctx context.Context, destination string, key []byte) (int, error) {
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails
	body, err := json.Marshal(hookEvent{Type: "webhook_test", EventID: hex.EncodeToString(id), IssuedAt: time.Now().Unix()})
	if err != nil {
		return 0, err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, destination, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Croton-Signature", hex.EncodeToString(mac.Sum(nil)))

	// The transport logs what a receiver sends before it gets the request.
	log.SetOutput(io.Discard)
	response, err := hookClient.Do(request)
	if err != nil {
		// The client's own error can quote the reply.
		return 0, errors.New("webhook-test failed: no valid HTTP reply from the receiver within 5 seconds. It may still have received the event, which is not sent again")
	}
	_ = response.Body.Close()
	return response.StatusCode, nil
}
