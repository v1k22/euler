package chatgpt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func visit(link string, expect int) error {
	rsp, err := http.Get(link)
	if err != nil {
		return err
	}
	defer rsp.Body.Close()
	if rsp.StatusCode != expect {
		return fmt.Errorf("callback status %d", rsp.StatusCode)
	}
	return nil
}

func TestFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	p := &Profile{dir: dir, file: filepath.Join(dir, "fake.dat")}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var auth url.Values
	var called, refreshed, revoked int
	var badNonce, noPlan bool
	old := client
	defer func() { client = old }()
	client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		out := json.NewEncoder(w)
		switch r.URL.String() {
		case issuer + "/.well-known/openid-configuration":
			_ = out.Encode(map[string]string{"issuer": issuer, "jwks_uri": issuer + "/keys", "revocation_endpoint": issuer + "/revoke"})
		case issuer + "/keys":
			_ = out.Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey}}})
		case tokenURL:
			called++
			_ = r.ParseForm()
			if r.Form.Get("client_id") != "issued" || r.Form.Get("resource") != resource || r.Form.Has("client_secret") {
				t.Error("invalid exchange")
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				refreshed++
				if r.Form.Get("refresh_token") != "refresh1" {
					t.Error("wrong refresh token")
				}
				_ = out.Encode(tokens{Access: "access2", Refresh: "refresh2", Type: "Bearer", Seconds: 3600})
				break
			}
			if r.Form.Get("code") != "fake" || r.Form.Get("redirect_uri") != auth.Get("redirect_uri") || oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) != auth.Get("code_challenge") {
				t.Error("incorrect PKCE or callback")
			}
			nonce := auth.Get("nonce")
			if badNonce {
				nonce = "bad"
			}
			raw, _ := json.Marshal(map[string]any{"sub": "example", "iss": issuer, "aud": "issued", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": nonce})
			signed, _ := signer.Sign(raw)
			id, _ := signed.CompactSerialize()
			grant := scope
			if noPlan {
				grant = "openid email"
			}
			_ = out.Encode(tokens{Access: "access1", ID: id, Refresh: "refresh1", Type: "Bearer", Scope: grant, Seconds: 3600})
		case resource + "/models":
			if r.Header.Get("Authorization") != "Bearer access2" {
				t.Error("wrong bearer")
			}
			_, _ = io.WriteString(w, `{"models":[{"slug":"sample","visibility":"list"},{"slug":"private","visibility":"hide"}]}`)
		case resource + "/responses":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["store"] != false || req["stream"] != true || req["model"] != "sample" {
				t.Error("invalid request")
			}
			fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"OK"}`)
			fmt.Fprintln(w, `data: {"type":"response.completed"}`)
		case issuer + "/revoke":
			_ = r.ParseForm()
			if r.Form.Get("token") != "refresh2" {
				t.Error("wrong revocation token")
			}
			revoked++
		default:
			t.Fatal("unexpected destination:", r.URL.String())
		}
		return w.Result(), nil
	})}

	var host string
	browser := func(s string) error {
		u, err := url.Parse(s)
		if err != nil {
			return err
		}
		auth = u.Query()
		if host == "" {
			host = auth.Get("ext_agent_host_id")
		}
		if host == "" || host != auth.Get("ext_agent_host_id") || auth.Get("scope") != scope || auth.Get("code_challenge_method") != "S256" {
			t.Error("invalid request")
		}
		if auth.Get("client_id") == dynamic && auth.Get("agent_name_hint") != "Euler" {
			t.Error("app name missing")
		}
		if auth.Get("client_id") == "issued" && auth.Has("agent_name_hint") {
			t.Error("name on reauth")
		}
		dest := auth.Get("redirect_uri")
		if err = visit(dest+"?state=wrong&code=fake&client_id=issued", 400); err != nil {
			return err
		}
		return visit(dest+"?state="+auth.Get("state")+"&code=fake&client_id=issued", 200)
	}

	badNonce = true
	if err = p.Login(ctx, browser); err == nil {
		t.Fatal("accepted bad nonce")
	}
	if _, err = os.Stat(p.file); !os.IsNotExist(err) {
		t.Fatal("stored invalid credentials")
	}

	badNonce = false
	noPlan = true
	if err = p.Login(ctx, browser); err != ErrNoPlan {
		t.Fatalf("scope check: %v", err)
	}
	if p.IsLoggedIn() {
		t.Fatal("expected IsLoggedIn=false when plan scope was not granted")
	}
	if _, err = p.AccessToken(ctx); err == nil {
		t.Fatal("no plan access expected")
	}

	noPlan = false
	if err = p.Login(ctx, browser); err != nil {
		t.Fatal(err)
	}
	if !p.IsLoggedIn() {
		t.Fatal("expected IsLoggedIn=true after successful login")
	}
	if auth.Get("client_id") != "issued" {
		t.Fatal("registration lost")
	}
	if err = p.locked(ctx, func(s *session) error { s.Expires = time.Now(); return p.save(s) }); err != nil {
		t.Fatal(err)
	}
	m, err := p.Models(ctx)
	if err != nil || len(m) != 1 {
		t.Fatal("catalog", err)
	}
	if reply, err := p.Check(ctx, m[0].Slug); err != nil || reply != "OK" {
		t.Fatal("stream", err)
	}
	if err = p.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	if p.IsLoggedIn() {
		t.Fatal("expected IsLoggedIn=false after logout")
	}
	if _, err = p.AccessToken(ctx); err == nil || refreshed != 1 || revoked != 1 || called != 4 {
		t.Fatal("session handling failed")
	}
}

func TestCallbackRejection(t *testing.T) {
	for _, query := range []string{"error=access_denied", "code=fake&client_id=wrong", "code=fake&iss=https://example.com", "code=1&code=2"} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _, _, _, err := listenForCode(ctx, "example", "issued", func(link string) error {
			u, _ := url.Parse(link)
			q := u.Query()
			return visit(q.Get("redirect_uri")+"?state="+q.Get("state")+"&"+query, 400)
		}, nil)
		cancel()
		if err == nil || strings.Contains(err.Error(), "status") || err == context.DeadlineExceeded {
			t.Fatal(query, err)
		}
	}
}

func TestManualCallbackFlowForRemoteSSH(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manualCh := make(chan string, 1)

	cb, redirect, verifier, nonce, err := listenForCode(ctx, "example", "", func(link string) error {
		u, err := url.Parse(link)
		if err != nil {
			return err
		}
		q := u.Query()
		// Simulate user pasting the redirected localhost URL from their laptop browser.
		manualCh <- q.Get("redirect_uri") + "?state=" + q.Get("state") + "&code=remote_code&client_id=issued_remote"
		return nil
	}, manualCh)
	if err != nil {
		t.Fatalf("listenForCode manual: %v", err)
	}
	if cb.code != "remote_code" || cb.id != "issued_remote" || redirect == "" || verifier == "" || nonce == "" {
		t.Fatalf("unexpected manual callback result: cb=%+v redirect=%q", cb, redirect)
	}
}

func TestDefaultDirUsesDotEuler(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EULER_CHATGPT_DIR", "")
	got, err := DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir: %v", err)
	}
	want := filepath.Join(home, ".euler", "chatgpt")
	if got != want {
		t.Fatalf("DefaultDir() = %q, want %q", got, want)
	}
}
