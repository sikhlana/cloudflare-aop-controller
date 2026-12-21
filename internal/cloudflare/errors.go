package cloudflare

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cloudflare/cloudflare-go/v7/origin_tls_client_auth"
)

// Error is a call Cloudflare answered with an error: the operation, the HTTP status and Cloudflare's own error codes
// and messages. It never holds the request or the raw response, so neither the token nor a private key reaches an
// error, a log or an Event.
type Error struct {
	// Op names the call, such as "read hostname".
	Op string

	// StatusCode is the HTTP status Cloudflare answered.
	StatusCode int

	// Messages are Cloudflare's errors, each as code and message.
	Messages []string
}

// Error returns the operation, the status and Cloudflare's messages.
func (e *Error) Error() string {
	s := fmt.Sprintf("%s: %d %s", e.Op, e.StatusCode, http.StatusText(e.StatusCode))

	if len(e.Messages) > 0 {
		s += ": " + strings.Join(e.Messages, "; ")
	}

	return s
}

// wrap turns the SDK's error into an Error, dropping the request and the raw body it carries, and names op on any
// other error.
func wrap(op string, err error) error {
	// The service packages alias the SDK's one error type, so this matches zone calls' errors too.
	apiErr, ok := errors.AsType[*origin_tls_client_auth.Error](err)

	if !ok {
		return fmt.Errorf("%s: %w", op, err)
	}

	e := &Error{Op: op, StatusCode: apiErr.StatusCode}

	for _, d := range apiErr.Errors {
		e.Messages = append(e.Messages, strconv.FormatInt(d.Code, 10)+" "+d.Message)
	}

	return e
}

// isNotFound reports whether Cloudflare answered 404.
func isNotFound(err error) bool {
	e, ok := errors.AsType[*Error](err)

	return ok && e.StatusCode == http.StatusNotFound
}
