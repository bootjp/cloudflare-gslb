package webui

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type oauthTransport func(*http.Request) (*http.Response, error)

func (f oauthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGitHubOAuthFlow(t *testing.T) {
	for _, account := range []struct {
		id   string
		want int
	}{{"42", http.StatusSeeOther}, {"43", http.StatusForbidden}} {
		t.Run(account.id, func(t *testing.T) {
			callback, err := url.Parse("https://gslb.example.com" + callbackPath)
			if err != nil {
				t.Fatal(err)
			}
			auth := &githubAuth{id: "client", secret: "test-secret", callback: callback, allowed: map[string]bool{"42": true}}
			handler := auth.guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			login := httptest.NewRecorder()
			handler.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "https://"+callback.Host+loginPath, nil))
			location, err := url.Parse(login.Header().Get("Location"))
			if err != nil || login.Code != http.StatusSeeOther {
				t.Fatalf("OAuth start = %d, %v", login.Code, err)
			}
			params := location.Query()
			cookies := login.Result().Cookies()
			if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || params.Get("state") == "" ||
				params.Get("code_challenge_method") != "S256" {
				t.Fatal("missing OAuth flow protections")
			}

			auth.client = &http.Client{Transport: oauthTransport(func(r *http.Request) (*http.Response, error) {
				body := ""
				switch r.URL.String() {
				case githubExchangeURL:
					if err := r.ParseForm(); err != nil {
						t.Fatal(err)
					}
					sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
					if base64.RawURLEncoding.EncodeToString(sum[:]) != params.Get("code_challenge") {
						t.Error("incorrect PKCE verifier")
					}
					body = `{"access_token":"fake-access"}`
				case githubUser:
					if r.Header.Get("Authorization") != "Bearer fake-access" {
						t.Error("wrong GitHub authorization")
					}
					body = `{"id":` + account.id + `}`
				default:
					t.Fatalf("unexpected request %s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			respond := func(state string) *httptest.ResponseRecorder {
				response := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, callback.String()+"?code=test&state="+url.QueryEscape(state), nil)
				request.AddCookie(cookies[0])
				handler.ServeHTTP(response, request)
				return response
			}
			if result := respond("mismatch"); result.Code != http.StatusBadRequest {
				t.Fatalf("invalid state status = %d", result.Code)
			}
			result := respond(params.Get("state"))
			if result.Code != account.want {
				t.Fatalf("callback status = %d, want %d", result.Code, account.want)
			}
			if account.want == http.StatusSeeOther {
				req := httptest.NewRequest(http.MethodGet, "https://"+callback.Host+"/", nil)
				for _, cookie := range result.Result().Cookies() {
					req.AddCookie(cookie)
				}
				page := httptest.NewRecorder()
				handler.ServeHTTP(page, req)
				if page.Code != http.StatusNoContent {
					t.Fatalf("valid session denied: %d", page.Code)
				}
			}
		})
	}
}
