// Package chatgpt implements personal, local Sign in with ChatGPT (SIWC) OAuth 2.0 + OIDC for Euler.
package chatgpt

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	issuer     = "https://auth.openai.com"
	resource   = "https://api.openai.com/v1"
	authURL    = issuer + "/api/accounts/authorize"
	tokenURL   = issuer + "/api/accounts/oauth/token"
	permission = "chatgpt.tokens.use.direct"
	scope      = "openid profile email offline_access resource.invoke " + permission
	dynamic    = "dynamic_agent_client"
)

// ResourceBaseURL is OpenAI's public Responses / Models base URL for ChatGPT OAuth tokens.
const ResourceBaseURL = resource

var client = &http.Client{
	Timeout:       45 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ErrNoPlan is returned when the user did not grant ChatGPT plan usage scope.
var ErrNoPlan = errors.New("ChatGPT plan usage was not granted. Review app permissions in ChatGPT Settings, then sign in again")

type callback struct {
	code, id string
	err      error
}

// validateCallbackQuery validates state, error, code, client_id, and optional iss
// identically for both automatic loopback callbacks and pasted remote callback URLs.
func validateCallbackQuery(rawQuery, expectedState, existingClientID string) (callback, bool) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil || len(q["state"]) != 1 || q.Get("state") != expectedState {
		return callback{}, false
	}
	cb := callback{code: q.Get("code"), id: q.Get("client_id")}
	switch {
	case q.Has("error"):
		cb.err = errors.New("authorization declined or cancelled")
	case len(q["code"]) != 1 || cb.code == "" || len(q["client_id"]) > 1 || (q.Has("iss") && q.Get("iss") != issuer):
		cb.err = errors.New("invalid callback")
	case existingClientID != "" && q.Has("client_id") && cb.id != existingClientID:
		cb.err = errors.New("unexpected client ID")
	case existingClientID != "":
		cb.id = existingClientID
	case cb.id == "" || cb.id == dynamic:
		cb.err = errors.New("no issued client ID")
	}
	return cb, true
}

func parseManualCallbackInput(raw, expectedState, existingClientID string) (callback, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return callback{}, errors.New("callback URL cannot be empty")
	}
	var rawQuery string
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return callback{}, errors.New("invalid callback URL")
		}
		rawQuery = u.RawQuery
	} else {
		rawQuery = strings.TrimPrefix(trimmed, "?")
	}
	cb, stateOK := validateCallbackQuery(rawQuery, expectedState, existingClientID)
	if !stateOK {
		return callback{}, errors.New("callback state mismatch (make sure you copied the full redirect URL from this sign-in attempt)")
	}
	return cb, cb.err
}

func listenForCode(ctx context.Context, hostID, id string, open func(string) error, manualCh <-chan string) (callback, string, string, string, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return callback{}, "", "", "", err
	}
	addr := ln.Addr().String()
	redirect := "http://" + addr + "/auth/callback"
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	params := url.Values{
		"redirect_uri":          {redirect},
		"response_type":         {"code"},
		"scope":                 {scope},
		"resource":              {resource},
		"state":                 {state},
		"nonce":                 {nonce},
		"ext_agent_host_id":     {hostID},
		"code_challenge_method": {"S256"},
		"code_challenge":        {oauth2.S256ChallengeFromVerifier(verifier)},
	}
	if id == "" {
		params.Set("client_id", dynamic)
		params.Set("agent_name_hint", "Euler")
	} else {
		params.Set("client_id", id)
	}

	result := make(chan callback, 1)
	var once sync.Once
	srv := &http.Server{
		ReadTimeout:    5 * time.Second,
		WriteTimeout:   5 * time.Second,
		MaxHeaderBytes: 16384,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
			if r.Method != "GET" || r.Host != addr || r.URL.Path != "/auth/callback" {
				http.NotFound(w, r)
				return
			}
			cb, stateOK := validateCallbackQuery(r.URL.RawQuery, state, id)
			if !stateOK {
				http.Error(w, "Unrecognized request. Return to Euler.", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if cb.err != nil {
				http.Error(w, "Sign-in stopped. Return to Euler.", http.StatusBadRequest)
			} else {
				fmt.Fprintln(w, "Callback received. Return to Euler to check plan access. You can close this tab.")
			}
			once.Do(func() { result <- cb })
		}),
	}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			once.Do(func() { result <- callback{err: err} })
		}
	}()
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
		_ = srv.Close()
	}()

	if err = open(authURL + "?" + params.Encode()); err != nil {
		return callback{}, "", "", "", err
	}

	for {
		select {
		case cb := <-result:
			return cb, redirect, verifier, nonce, cb.err
		case rawManual, ok := <-manualCh:
			if !ok {
				manualCh = nil
				continue
			}
			cb, parseErr := parseManualCallbackInput(rawManual, state, id)
			if parseErr != nil {
				return callback{}, "", "", "", parseErr
			}
			return cb, redirect, verifier, nonce, nil
		case <-ctx.Done():
			return callback{}, "", "", "", ctx.Err()
		}
	}
}

// Login opens the authorization URL using the caller's system browser launcher
// and waits for the local loopback callback.
func (p *Profile) Login(ctx context.Context, open func(string) error) error {
	return p.LoginWithManualCallback(ctx, open, nil)
}

// LoginWithManualCallback runs Sign in with ChatGPT, accepting EITHER an automatic
// local 127.0.0.1 callback OR a pasted callback URL delivered on manualCh (useful
// when running Euler on a remote SSH server whose browser runs on another machine).
func (p *Profile) LoginWithManualCallback(ctx context.Context, open func(string) error, manualCh <-chan string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return p.locked(ctx, func(s *session) error {
		host, err := p.hostID()
		if err != nil {
			return err
		}
		cb, redirect, verifier, nonce, err := listenForCode(ctx, host, s.Client, open, manualCh)
		if err != nil {
			return err
		}
		t, err := exchange(ctx, url.Values{
			"grant_type":    {"authorization_code"},
			"client_id":     {cb.id},
			"redirect_uri":  {redirect},
			"resource":      {resource},
			"code":          {cb.code},
			"code_verifier": {verifier},
		})
		if err != nil {
			return err
		}
		sub, err := verify(ctx, t.ID, cb.id, nonce)
		if err != nil {
			return err
		}
		if s.Subject != "" && s.Subject != sub {
			return errors.New("account changed, choose another profile")
		}
		next := &session{Client: cb.id, Subject: sub}
		if !hasPlan(t) {
			if s.Client == "" {
				if err = p.save(next); err != nil {
					return err
				}
			}
			return ErrNoPlan
		}
		if t.Refresh == "" {
			return errors.New("offline access was not granted")
		}
		next.Expires = time.Now().Add(time.Duration(t.Seconds) * time.Second)
		next.Tokens = t
		return p.save(next)
	})
}

func verify(ctx context.Context, raw, id, nonce string) (string, error) {
	ctx = oidc.ClientContext(ctx, client)
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return "", errors.New("OpenAI identity discovery failed")
	}
	var config struct {
		Keys string `json:"jwks_uri"`
	}
	if provider.Claims(&config) != nil || !strings.HasPrefix(config.Keys, issuer+"/") {
		return "", errors.New("unexpected signing key URL")
	}
	v := provider.VerifierContext(ctx, &oidc.Config{
		ClientID:             id,
		SupportedSigningAlgs: []string{oidc.RS256},
	})
	token, err := v.Verify(ctx, raw)
	if err != nil || token.Subject == "" || nonce == "" || token.Nonce != nonce {
		return "", errors.New("ID token verification failed")
	}
	return token.Subject, nil
}

func hasPlan(t tokens) bool { return slices.Contains(strings.Fields(t.Scope), permission) }

func post(ctx context.Context, endpoint string, data url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return client.Do(req)
}

func exchange(ctx context.Context, data url.Values) (tokens, error) {
	res, err := post(ctx, tokenURL, data)
	if err != nil {
		return tokens{}, errors.New("could not reach the OpenAI token endpoint")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return tokens{}, fmt.Errorf("OAuth returned HTTP %d. Try login again", res.StatusCode)
	}
	var t tokens
	if json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&t) != nil ||
		t.Access == "" ||
		!strings.EqualFold(t.Type, "Bearer") ||
		t.Seconds < 1 || t.Seconds > 86400 {
		return tokens{}, errors.New("invalid token response")
	}
	return t, nil
}

// AccessToken returns a valid Bearer access token for api.openai.com/v1,
// transparently refreshing and persisting rotated refresh tokens when < 1m remains.
func (p *Profile) AccessToken(ctx context.Context) (string, error) {
	return p.access(ctx)
}

func (p *Profile) access(ctx context.Context) (string, error) {
	var access string
	err := p.locked(ctx, func(s *session) error {
		if s.Tokens.Access == "" {
			return errors.New("not signed in to ChatGPT — run /login chatgpt")
		}
		if !hasPlan(s.Tokens) {
			return ErrNoPlan
		}
		if time.Until(s.Expires) < time.Minute {
			t, err := exchange(ctx, url.Values{
				"grant_type":    {"refresh_token"},
				"client_id":     {s.Client},
				"refresh_token": {s.Tokens.Refresh},
				"resource":      {resource},
			})
			if err != nil {
				return err
			}
			if t.Refresh == "" {
				return errors.New("missing rotated refresh token, run /login chatgpt")
			}
			if t.Scope == "" {
				t.Scope = s.Tokens.Scope
			}
			// Only retain the verified sign-in ID token. Refresh does not switch identities.
			t.ID = s.Tokens.ID
			s.Tokens = t
			s.Expires = time.Now().Add(time.Duration(t.Seconds) * time.Second)
			if err = p.save(s); err != nil {
				return err
			}
			if !hasPlan(t) {
				return ErrNoPlan
			}
		}
		access = s.Tokens.Access
		return nil
	})
	return access, err
}

// Logout revokes the renewable ChatGPT refresh token at OpenAI and clears local tokens
// while preserving the dynamic client registration for future sign-ins.
func (p *Profile) Logout(ctx context.Context) error {
	return p.locked(ctx, func(s *session) error {
		if s.Tokens.Access == "" {
			return nil
		}
		confirmed := false
		for i := 0; i < 3; i++ {
			if i > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(i) * time.Second):
				}
			}
			if ctx.Err() != nil {
				break
			}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/.well-known/openid-configuration", nil)
			rsp, err := client.Do(req)
			if err != nil {
				continue
			}
			var cfg struct {
				Issuer string
				Revoke string `json:"revocation_endpoint"`
			}
			err = json.NewDecoder(io.LimitReader(rsp.Body, 1<<20)).Decode(&cfg)
			rsp.Body.Close()
			if err != nil || rsp.StatusCode != http.StatusOK || cfg.Issuer != issuer || !strings.HasPrefix(cfg.Revoke, issuer+"/") {
				continue
			}
			rsp, err = post(ctx, cfg.Revoke, url.Values{
				"client_id":       {s.Client},
				"token":           {s.Tokens.Refresh},
				"token_type_hint": {"refresh_token"},
			})
			if err != nil {
				continue
			}
			rsp.Body.Close()
			confirmed = rsp.StatusCode == http.StatusOK
			if rsp.StatusCode < 500 {
				break
			}
		}
		s.Tokens = tokens{}
		s.Expires = time.Time{}
		if err := p.save(s); err != nil {
			return err
		}
		if !confirmed {
			return errors.New("signed out locally. Remote revocation unconfirmed, disconnect Euler in ChatGPT Settings")
		}
		return nil
	})
}
