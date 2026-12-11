package webui

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	githubAuthorize   = "https://github.com/login/oauth/authorize"
	githubExchangeURL = "https://github.com/login/oauth/access_token"
	githubUser        = "https://api.github.com/user"
	loginPath         = "/auth/github"
	callbackPath      = "/auth/github/callback"
	flowCookie        = "gslb_oauth"
	sessionCookie     = "gslb_session"
	sessionTTL        = 8 * time.Hour
	flowTTL           = 10 * time.Minute
)

type githubAuth struct {
	id       string
	secret   string
	callback *url.URL
	allowed  map[string]bool
	client   *http.Client
}

func FromEnvironment(listen string) (*githubAuth, error) {
	id := os.Getenv("GSLB_GITHUB_CLIENT_ID")
	secret := os.Getenv("GSLB_GITHUB_CLIENT_SECRET")
	rawCallback := os.Getenv("GSLB_GITHUB_CALLBACK_URL")
	ids := os.Getenv("GSLB_GITHUB_ALLOWED_IDS")
	if id+secret+rawCallback+ids == "" {
		if !isLoopback(listen) {
			return nil, errors.New("a non-loopback Web UI listener requires GitHub OAuth")
		}
		return nil, nil
	}
	callback, err := url.Parse(rawCallback)
	if id == "" || secret == "" || err != nil || !validCallback(callback) || ids == "" {
		return nil, errors.New("configure GitHub client ID, secret, callback URL and allowed account IDs")
	}
	allowed, err := parseAllowedIDs(ids)
	if err != nil {
		return nil, err
	}
	return &githubAuth{
		id: id, secret: secret, callback: callback, allowed: allowed,
		client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func parseAllowedIDs(ids string) (map[string]bool, error) {
	allowed := make(map[string]bool)
	for _, value := range strings.Split(ids, ",") {
		value = strings.TrimSpace(value)
		account, err := strconv.ParseUint(value, 10, 64)
		if err != nil || account == 0 {
			return nil, errors.New("GSLB_GITHUB_ALLOWED_IDS must contain numeric GitHub account IDs")
		}
		allowed[strconv.FormatUint(account, 10)] = true
	}
	return allowed, nil
}

func validCallback(callback *url.URL) bool {
	return callback.Hostname() != "" && callback.Path == callbackPath && callback.User == nil &&
		callback.RawQuery == "" && callback.Fragment == "" &&
		(callback.Scheme == "https" || (callback.Scheme == "http" && isLoopback(callback.Host)))
}

func isLoopback(host string) bool {
	if value, _, err := net.SplitHostPort(host); err == nil {
		host = value
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || (err == nil && addr.IsLoopback())
}

func (a *githubAuth) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil {
			if !isLoopback(r.Host) || !isLoopback(r.RemoteAddr) {
				http.Error(w, "Local access only.", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !strings.EqualFold(r.Host, a.callback.Host) {
			http.Error(w, "Use the configured Web UI hostname.", http.StatusForbidden)
			return
		}
		a.route(w, r, next)
	})
}

func (a *githubAuth) route(w http.ResponseWriter, r *http.Request, next http.Handler) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == loginPath:
		a.login(w, r)
	case r.Method == http.MethodGet && r.URL.Path == callbackPath:
		a.finish(w, r)
	case a.allowed[a.readCookie(r, sessionCookie)]:
		next.ServeHTTP(w, r)
	case r.Method == http.MethodGet:
		http.Redirect(w, r, loginPath, http.StatusSeeOther)
	default:
		http.Error(w, "GitHub sign-in required.", http.StatusUnauthorized)
	}
}

func (a *githubAuth) login(w http.ResponseWriter, r *http.Request) {
	state := rand.Text()
	verifier := rand.Text() + rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	a.setCookie(w, flowCookie, state+":"+verifier, flowTTL)
	params := url.Values{
		"client_id": {a.id}, "redirect_uri": {a.callback.String()},
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, githubAuthorize+"?"+params.Encode(), http.StatusSeeOther)
}

func (a *githubAuth) finish(w http.ResponseWriter, r *http.Request) {
	flow := a.readCookie(r, flowCookie)
	a.setCookie(w, flowCookie, "", -time.Second)
	state, verifier, ok := strings.Cut(flow, ":")
	code := r.URL.Query().Get("code")
	if !ok || code == "" || !hmac.Equal([]byte(state), []byte(r.URL.Query().Get("state"))) {
		http.Error(w, "GitHub sign-in expired or invalid.", http.StatusBadRequest)
		return
	}
	id, err := a.accountID(r.Context(), code, verifier)
	if err != nil {
		http.Error(w, "Could not complete GitHub sign-in.", http.StatusBadGateway)
		return
	}
	if !a.allowed[id] {
		http.Error(w, "GitHub account is not allowed.", http.StatusForbidden)
		return
	}
	a.setCookie(w, sessionCookie, id, sessionTTL)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *githubAuth) accountID(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{
		"client_id": {a.id}, "client_secret": {a.secret}, "code": {code},
		"redirect_uri": {a.callback.String()}, "code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubExchangeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var token struct {
		Access string `json:"access_token"`
	}
	if err := a.decode(req, &token); err != nil {
		return "", err
	}
	if token.Access == "" {
		return "", errors.New("missing GitHub access token")
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, githubUser, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token.Access)
	req.Header.Set("Accept", "application/vnd.github+json")
	var user struct {
		ID uint64 `json:"id"`
	}
	if err := a.decode(req, &user); err != nil {
		return "", err
	}
	return strconv.FormatUint(user.ID, 10), nil
}

func (a *githubAuth) decode(req *http.Request, result any) error {
	response, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return errors.New("GitHub OAuth request rejected")
	}
	return json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(result)
}

func (a *githubAuth) signature(name, payload string) string {
	mac := hmac.New(sha256.New, []byte(a.secret))
	mac.Write([]byte(name + "." + payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *githubAuth) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	payload := value + "." + strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)
	// #nosec G124 -- insecure cookies are allowed only for loopback HTTP.
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: payload + "." + a.signature(name, payload), Path: "/",
		MaxAge: int(ttl.Seconds()), HttpOnly: true, Secure: a.callback.Scheme == "https", SameSite: http.SameSiteLaxMode,
	})
}

func (a *githubAuth) readCookie(r *http.Request, name string) string {
	cookie, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(a.signature(name, parts[0]+"."+parts[1]))) {
		return ""
	}
	expiry, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() >= expiry {
		return ""
	}
	return parts[0]
}
