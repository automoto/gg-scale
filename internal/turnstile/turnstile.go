// Package turnstile checks Cloudflare Turnstile tokens on the public forms
// that send mail to an address the visitor types, and on the login forms. It
// is off unless both keys are set.
package turnstile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	// ResponseField is the hidden form field the widget fills with the token.
	ResponseField = "cf-turnstile-response"
	// Origin serves the widget script and frame, and the siteverify API.
	Origin = "https://challenges.cloudflare.com"

	maxTokenLen  = 2048
	maxBodyBytes = 65536
)

// Actions name each form. The widget sends one and siteverify returns it, so a
// token solved on one form cannot pass on another.
const (
	ActionPlayerSignup  = "player_signup"
	ActionPlayerReset   = "player_reset"
	ActionTenantRequest = "tenant_request"
	ActionCPReset       = "cp_reset"
	ActionPlayerLogin   = "player_login"
	ActionCPLogin       = "cp_login"
)

// ErrFailed means the token is missing, malformed, or Cloudflare rejected it.
var ErrFailed = errors.New("turnstile: challenge failed")

// Verifier checks tokens against siteverify. A nil Verifier is off.
type Verifier struct {
	siteKey  string
	secret   string
	hostname string
	endpoint string
	client   *http.Client
}

// New returns nil, which turns the check off, unless both keys are set.
// hostname is the site the widget must have been solved on.
func New(siteKey, secret, hostname string) *Verifier {
	if siteKey == "" || secret == "" {
		return nil
	}
	return &Verifier{
		siteKey:  siteKey,
		secret:   secret,
		hostname: hostname,
		endpoint: Origin + "/turnstile/v0/siteverify",
		client:   &http.Client{Timeout: 5 * time.Second},
	}
}

// NewWithEndpoint is New with another siteverify URL, for tests that fake
// Cloudflare.
func NewWithEndpoint(siteKey, secret, hostname, endpoint string) *Verifier {
	v := New(siteKey, secret, hostname)
	if v != nil {
		v.endpoint = endpoint
	}
	return v
}

// Key returns the public site key, or "" when the check is off.
func (v *Verifier) Key() string {
	if v == nil {
		return ""
	}
	return v.siteKey
}

// Verify accepts everything when v is nil. Otherwise it fails closed:
// ErrFailed for a bad token or a hostname or action that does not match,
// another error when siteverify cannot answer.
func (v *Verifier) Verify(ctx context.Context, token, remoteIP, action string) error {
	if v == nil {
		return nil
	}
	if token == "" || len(token) > maxTokenLen {
		return ErrFailed
	}
	form := url.Values{"secret": {v.secret}, "response": {token}}
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("turnstile: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("turnstile: siteverify: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("turnstile: siteverify status %d", resp.StatusCode)
	}
	var out struct {
		Success  bool     `json:"success"`
		Codes    []string `json:"error-codes"`
		Hostname string   `json:"hostname"`
		Action   string   `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&out); err != nil {
		return fmt.Errorf("turnstile: decode: %w", err)
	}
	if out.Success {
		// A solved token for another host or form is rare from a bot and
		// common after a config mistake, so log it.
		if out.Hostname != v.hostname || out.Action != action {
			slog.WarnContext(ctx, "turnstile token for another hostname or action",
				"hostname", out.Hostname, "want_hostname", v.hostname, "action", out.Action, "want_action", action)
			return fmt.Errorf("%w: hostname %q action %q", ErrFailed, out.Hostname, out.Action)
		}
		return nil
	}
	// Cloudflare says internal-error is worth a retry: it is not the visitor's fault.
	if slices.Contains(out.Codes, "internal-error") {
		return fmt.Errorf("turnstile: siteverify internal-error")
	}
	return fmt.Errorf("%w: %v", ErrFailed, out.Codes)
}

// Messages shown on the form when the check does not pass.
const (
	FailedMessage      = "Complete the human check and try again."
	UnavailableMessage = "The human check is unavailable. Try again shortly."
)

// Check verifies the token posted with r, whose form must already be parsed.
// It returns status 0 when the form may go on; otherwise the status and the
// message to show on the re-rendered form.
func (v *Verifier) Check(r *http.Request, remoteIP, action string) (int, string) {
	err := v.Verify(r.Context(), r.PostForm.Get(ResponseField), remoteIP, action)
	switch {
	case err == nil:
		return 0, ""
	case errors.Is(err, ErrFailed):
		return http.StatusForbidden, FailedMessage
	default:
		slog.ErrorContext(r.Context(), "turnstile check unavailable", "err", err)
		return http.StatusServiceUnavailable, UnavailableMessage
	}
}
