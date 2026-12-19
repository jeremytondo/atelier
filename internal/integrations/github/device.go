// Package github logs in to GitHub with the OAuth device flow, as `gh auth
// login --web` does, so that setup can show the address as a QR code for a
// phone to approve.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ClientID is gh's own OAuth app, so the token is one gh could have made
// itself.
const ClientID = "178c6fc778ccc68e1d6a"

// Scopes are the scopes setup asks for: the ones `gh auth login` asks for,
// plus workflow for pushing workflow changes, read:project for gh projects,
// and read:packages for pulling private images. Setup leaves out
// delete_repo, admin:org and admin:repo_hook, and write:packages, which could
// replace the published Atelier OS image every machine updates from. Add
// those by hand, with `gh auth refresh -s`, when they're needed.
var Scopes = []string{"repo", "read:org", "gist", "workflow", "read:project", "read:packages"}

// broader are the scopes that include another one, as GitHub grants them.
var broader = map[string][]string{
	"public_repo":     {"repo"},
	"repo:status":     {"repo"},
	"repo:invite":     {"repo"},
	"repo_deployment": {"repo"},
	"security_events": {"repo"},
	"read:user":       {"user"},
	"user:email":      {"user"},
	"user:follow":     {"user"},
	"read:org":        {"write:org", "admin:org"},
	"write:org":       {"admin:org"},
	"read:project":    {"project"},
	"read:packages":   {"write:packages"},
}

// Missing reports setup's scopes and any previous grants the token lacks.
func Missing(granted []string, previous ...string) []string {
	return uncovered(Keeping(previous), granted)
}

// AddsScopes reports whether a replacement goes beyond setup's request and
// the previous grant. GitHub may omit narrower scopes implied by broader ones.
func AddsScopes(granted, previous []string) bool {
	return len(uncovered(granted, Keeping(previous))) != 0
}

func uncovered(required, granted []string) []string {
	var missing []string
	for _, want := range required {
		covered := slices.Contains(granted, want)
		for _, scope := range broader[want] {
			covered = covered || slices.Contains(granted, scope)
		}
		if !covered {
			missing = append(missing, want)
		}
	}
	return missing
}

var (
	ErrExpired = errors.New("the code expired")
	ErrDenied  = errors.New("the login was cancelled on GitHub")
)

// DeviceFlow talks to GitHub's device flow endpoints.
type DeviceFlow struct {
	// BaseURL is https://github.com outside tests.
	BaseURL string
	Client  *http.Client
}

// Keeping returns Scopes plus the granted scopes they don't have, so a new
// login keeps any scope added by hand.
func Keeping(granted []string) []string {
	scopes := slices.Clone(Scopes)
	for _, scope := range granted {
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

// Code is a device code and what the user needs to approve it.
type Code struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// URI is the address to open. GitHub sends no verification_uri_complete
// today; it's used if it ever does.
func (c Code) URI() string {
	if c.VerificationURIComplete != "" {
		return c.VerificationURIComplete
	}
	return c.VerificationURI
}

// Request asks GitHub for a new device code, for a token with scopes.
func (f DeviceFlow) Request(ctx context.Context, scopes []string) (Code, error) {
	var code Code
	err := f.post(ctx, "/login/device/code", url.Values{"client_id": {ClientID}, "scope": {strings.Join(scopes, " ")}}, &code)
	if err != nil {
		return Code{}, fmt.Errorf("requesting a device code: %w", err)
	}
	if code.DeviceCode == "" || code.UserCode == "" {
		return Code{}, errors.New("requesting a device code: GitHub sent no code")
	}
	return code, nil
}

// Wait polls GitHub until the code is approved and returns the token. It
// returns ErrExpired when the code expires first, and ErrDenied when the user
// cancels.
func (f DeviceFlow) Wait(ctx context.Context, code Code) (string, error) {
	interval := time.Duration(code.Interval) * time.Second
	deadline := time.Now().Add(time.Duration(code.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
		var reply struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			Interval    int    `json:"interval"`
		}
		err := f.post(ctx, "/login/oauth/access_token", url.Values{
			"client_id":   {ClientID},
			"device_code": {code.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}, &reply)
		if err != nil {
			// A dropped request is retried at the next poll.
			continue
		}
		switch reply.Error {
		case "":
			if reply.AccessToken == "" {
				return "", errors.New("GitHub sent no token")
			}
			return reply.AccessToken, nil
		case "authorization_pending":
		case "slow_down":
			if reply.Interval > 0 {
				interval = time.Duration(reply.Interval) * time.Second
			} else {
				interval += 5 * time.Second
			}
		case "expired_token":
			return "", ErrExpired
		case "access_denied":
			return "", ErrDenied
		default:
			return "", fmt.Errorf("GitHub refused the login: %s", reply.Error)
		}
	}
	return "", ErrExpired
}

func (f DeviceFlow) post(ctx context.Context, path string, form url.Values, reply any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.BaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := f.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(reply)
}
