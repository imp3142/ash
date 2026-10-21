package mcpx

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"ash/internal/config"
)

// OAuth for MCP servers that want a person to log in, ServiceNow's among
// them. Their metadata offers the authorisation-code and refresh-token grants
// and nothing a service could use on its own, so the flow is:
//
//   - once, `ashx mcp login <server>` opens the authorisation page in the
//     browser (with PKCE), catches the redirect on 127.0.0.1, exchanges the
//     code for tokens and stores them, readable only by this user;
//   - from then on every connection renews the access token with the stored
//     refresh token, and stores what the server sends back (refresh tokens
//     may rotate).
//
// The endpoints are discovered the way the MCP authorisation spec describes:
// the server's protected-resource metadata (RFC 9728) names its
// authorisation server, whose metadata (RFC 8414) names the endpoints.

// ErrNotLoggedIn is returned when a server needs a login that has not
// happened, or whose tokens no longer work.
var ErrNotLoggedIn = errors.New("not logged in")

// endpoints are an authorisation server's two URLs.
type endpoints struct {
	AuthURL  string `json:"auth_url"`
	TokenURL string `json:"token_url"`
}

// oauthConfig builds the oauth2 configuration for a server, discovering
// what the config does not give.
func oauthConfig(ctx context.Context, spec *config.MCPServer) (*oauth2.Config, error) {
	a := spec.Auth
	ep := endpoints{AuthURL: a.AuthURL, TokenURL: a.TokenURL}
	if ep.AuthURL == "" || ep.TokenURL == "" {
		found, err := discover(ctx, spec.URL)
		if err != nil {
			return nil, fmt.Errorf("finding the OAuth endpoints (set auth_url and token_url to skip discovery): %w", err)
		}
		if ep.AuthURL == "" {
			ep.AuthURL = found.AuthURL
		}
		if ep.TokenURL == "" {
			ep.TokenURL = found.TokenURL
		}
	}
	style := oauth2.AuthStyleAutoDetect
	if a.ClientSecret == "" {
		style = oauth2.AuthStyleInParams // a public client sends only its ID
	}
	return &oauth2.Config{
		ClientID: a.ClientID, ClientSecret: a.ClientSecret, Scopes: a.Scopes,
		Endpoint:    oauth2.Endpoint{AuthURL: ep.AuthURL, TokenURL: ep.TokenURL, AuthStyle: style},
		RedirectURL: fmt.Sprintf("http://127.0.0.1:%d/callback", a.Port()),
	}, nil
}

// resourceParam is the RFC 8707 resource parameter for a server.
func resourceParam(spec *config.MCPServer) []oauth2.AuthCodeOption {
	switch r := spec.Auth.Resource; r {
	case "-":
		return nil
	case "":
		return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("resource", spec.URL)}
	default:
		return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("resource", r)}
	}
}

var resourceMetadataRe = regexp.MustCompile(`resource_metadata="([^"]+)"`)

// discover follows the MCP authorisation spec from a server URL to its
// authorisation and token endpoints.
func discover(ctx context.Context, serverURL string) (endpoints, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return endpoints{}, err
	}
	origin := u.Scheme + "://" + u.Host

	// The protected-resource metadata: named by the server's 401, else at
	// the well-known path for the server's path, else at the origin.
	var candidates []string
	if resp, err := request(ctx, http.MethodPost, serverURL); err == nil {
		if m := resourceMetadataRe.FindStringSubmatch(resp.Header.Get("WWW-Authenticate")); m != nil {
			candidates = append(candidates, m[1])
		}
		resp.Body.Close()
	}
	if p := strings.TrimSuffix(u.Path, "/"); p != "" {
		candidates = append(candidates, origin+"/.well-known/oauth-protected-resource"+p)
	}
	candidates = append(candidates, origin+"/.well-known/oauth-protected-resource")
	servers := []string{origin}
	for _, c := range candidates {
		var meta struct {
			AuthorizationServers []string `json:"authorization_servers"`
		}
		if getJSON(ctx, c, &meta) == nil && len(meta.AuthorizationServers) > 0 {
			servers = meta.AuthorizationServers
			break
		}
	}
	for _, as := range servers {
		a, err := url.Parse(as)
		if err != nil {
			continue
		}
		base, p := a.Scheme+"://"+a.Host, strings.TrimSuffix(a.Path, "/")
		for _, wk := range []string{
			base + "/.well-known/oauth-authorization-server" + p,
			base + "/.well-known/openid-configuration" + p,
			strings.TrimSuffix(as, "/") + "/.well-known/openid-configuration",
		} {
			var meta struct {
				AuthorizationEndpoint string `json:"authorization_endpoint"`
				TokenEndpoint         string `json:"token_endpoint"`
			}
			if getJSON(ctx, wk, &meta) == nil && meta.TokenEndpoint != "" && meta.AuthorizationEndpoint != "" {
				return endpoints{AuthURL: meta.AuthorizationEndpoint, TokenURL: meta.TokenEndpoint}, nil
			}
		}
	}
	return endpoints{}, fmt.Errorf("no authorisation-server metadata found for %s", serverURL)
}

func request(ctx context.Context, method, u string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

func getJSON(ctx context.Context, u string, out any) error {
	resp, err := request(ctx, http.MethodGet, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// ---------------------------------------------------------------------------
// the token store
// ---------------------------------------------------------------------------

// TokenDir is where tokens are kept: ~/.config/ash/tokens, readable only by
// this user. A variable so tests can move it.
var TokenDir = func() string {
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "ash", "tokens")
	}
	return filepath.Join(os.TempDir(), "ash-tokens")
}

// tokenPath names a server's token file by its name and URL, so pointing a
// name at another server does not reuse the old server's tokens.
func tokenPath(spec *config.MCPServer) string {
	h := sha256.Sum256([]byte(spec.URL + "\x00" + spec.Auth.ClientID))
	safe := regexp.MustCompile(`[^A-Za-z0-9_.-]`).ReplaceAllString(spec.Name, "_")
	return filepath.Join(TokenDir(), safe+"-"+hex.EncodeToString(h[:])[:12]+".json")
}

func loadToken(spec *config.MCPServer) (*oauth2.Token, error) {
	b, err := os.ReadFile(tokenPath(spec))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotLoggedIn
	}
	if err != nil {
		return nil, err
	}
	var t oauth2.Token
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s: %w", tokenPath(spec), err)
	}
	return &t, nil
}

func saveToken(spec *config.MCPServer, t *oauth2.Token) error {
	p := tokenPath(spec)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Logout forgets a server's tokens.
func Logout(spec *config.MCPServer) error {
	err := os.Remove(tokenPath(spec))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------------------
// using the tokens
// ---------------------------------------------------------------------------

// oauthSource hands out access tokens, renewing them with the refresh token
// and storing what the server returns.
type oauthSource struct {
	spec *config.MCPServer
	cfg  *oauth2.Config
	mu   sync.Mutex
	tok  *oauth2.Token
}

func newOAuthSource(ctx context.Context, spec *config.MCPServer) (*oauthSource, error) {
	tok, err := loadToken(spec)
	if err != nil {
		if errors.Is(err, ErrNotLoggedIn) {
			return nil, fmt.Errorf("%w: run `ashx mcp login %s` once to log in in the browser", ErrNotLoggedIn, spec.Name)
		}
		return nil, err
	}
	cfg, err := oauthConfig(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &oauthSource{spec: spec, cfg: cfg, tok: tok}, nil
}

// token returns a valid access token, renewing it first when it has
// expired or force is set (the server refused the last one).
func (s *oauthSource) token(ctx context.Context, force bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.tok.Valid() {
		return s.tok.AccessToken, nil
	}
	if s.tok.RefreshToken == "" {
		return "", fmt.Errorf("%w: the access token expired and there is no refresh token; run `ashx mcp login %s`", ErrNotLoggedIn, s.spec.Name)
	}
	old := *s.tok
	old.Expiry = time.Unix(1, 0) // make the library refresh
	fresh, err := s.cfg.TokenSource(context.WithoutCancel(ctx), &old).Token()
	if err != nil {
		return "", fmt.Errorf("%w: renewing the access token failed (%v); run `ashx mcp login %s`", ErrNotLoggedIn, err, s.spec.Name)
	}
	if fresh.RefreshToken == "" {
		fresh.RefreshToken = s.tok.RefreshToken // kept unless rotated
	}
	s.tok = fresh
	if err := saveToken(s.spec, fresh); err != nil {
		return "", fmt.Errorf("storing the renewed token: %w", err)
	}
	return fresh.AccessToken, nil
}

// bearerTransport adds the access token to every request, and on a 401
// renews it and retries once: a token can be revoked before it expires.
type bearerTransport struct {
	base http.RoundTripper
	src  *oauthSource
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.send(req, false)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || (req.Body != nil && req.GetBody == nil) {
		return resp, err
	}
	resp.Body.Close()
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		if retry.Body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	return t.send(retry, true)
}

func (t bearerTransport) send(req *http.Request, force bool) (*http.Response, error) {
	tok, err := t.src.token(req.Context(), force)
	if err != nil {
		return nil, err
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return t.base.RoundTrip(r)
}

// ---------------------------------------------------------------------------
// logging in
// ---------------------------------------------------------------------------

// OpenBrowser opens a URL for the person to log in; a variable so tests can
// play the browser.
var OpenBrowser = openBrowser

// LoginFlow is a login in progress: the page the person must visit, and the
// wait for the browser to come back.
type LoginFlow struct {
	AuthURL  string
	finished chan struct{}
	err      error
}

func (f *LoginFlow) finish(err error) {
	f.err = err
	close(f.finished)
}

// Wait blocks until the login completes, fails or times out.
func (f *LoginFlow) Wait() error {
	<-f.finished
	return f.err
}

// Done reports, without blocking, whether the login has finished and how.
func (f *LoginFlow) Done() (bool, error) {
	select {
	case <-f.finished:
		return true, f.err
	default:
		return false, nil
	}
}

// StartLogin begins the browser login for one server: it listens for the
// redirect on 127.0.0.1 and returns the page to open. The flow finishes on
// its own when the browser comes back -- exchanging the code and storing the
// tokens -- or after five minutes. The CLI opens the page and waits; the web
// interface opens it in a new tab and polls.
func StartLogin(ctx context.Context, spec *config.MCPServer) (*LoginFlow, error) {
	if spec.Auth == nil {
		return nil, fmt.Errorf("mcp server %q has no auth configured", spec.Name)
	}
	cfg, err := oauthConfig(ctx, spec)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", spec.Auth.Port()))
	if err != nil {
		return nil, fmt.Errorf("listening for the login redirect on port %d (another login running? or set redirect_port to another port the OAuth app allows): %w", spec.Auth.Port(), err)
	}

	verifier := oauth2.GenerateVerifier()
	state := randomState()
	opts := append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}, resourceParam(spec)...)
	flow := &LoginFlow{AuthURL: cfg.AuthCodeURL(state, opts...), finished: make(chan struct{})}

	type result struct {
		code string
		err  error
	}
	got := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		var res result
		switch {
		case q.Get("error") != "":
			res.err = fmt.Errorf("the server refused the login: %s %s", q.Get("error"), q.Get("error_description"))
		case q.Get("state") != state:
			res.err = errors.New("the login came back with the wrong state; try again")
		case q.Get("code") == "":
			res.err = errors.New("the login came back without a code")
		default:
			res.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if res.err != nil {
			fmt.Fprintf(w, "<p>ASH: login failed: %s</p>", html.EscapeString(res.err.Error()))
		} else {
			fmt.Fprint(w, "<p>ASH: logged in. You can close this tab.</p><script>setTimeout(()=>window.close(),1500)</script>")
		}
		select {
		case got <- res:
		default:
		}
	})}
	go srv.Serve(ln)

	go func() {
		defer srv.Close()
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		var res result
		select {
		case res = <-got:
		case <-wait.Done():
			flow.finish(errors.New("no login within five minutes"))
			return
		}
		if res.err != nil {
			flow.finish(res.err)
			return
		}
		exch := append([]oauth2.AuthCodeOption{oauth2.VerifierOption(verifier)}, resourceParam(spec)...)
		tok, err := cfg.Exchange(wait, res.code, exch...)
		if err != nil {
			flow.finish(fmt.Errorf("exchanging the login code for tokens: %w", err))
			return
		}
		flow.finish(saveToken(spec, tok))
	}()
	return flow, nil
}

// Login runs the browser login from a terminal: it opens the page and waits.
func Login(ctx context.Context, spec *config.MCPServer, say func(string)) error {
	flow, err := StartLogin(ctx, spec)
	if err != nil {
		return err
	}
	say("Opening the login page in your browser. If it does not open, visit:\n\n  " + flow.AuthURL + "\n")
	if err := OpenBrowser(flow.AuthURL); err != nil {
		say("(could not open a browser: " + err.Error() + ")")
	}
	return flow.Wait()
}

// Status is what is known about a server's login.
type Status struct {
	LoggedIn   bool      `json:"logged_in"`
	Expiry     time.Time `json:"expiry,omitempty"`
	CanRenew   bool      `json:"can_renew"`
	TokenStore string    `json:"token_store"`
}

// LoginStatus reports whether a server has stored tokens.
func LoginStatus(spec *config.MCPServer) Status {
	st := Status{TokenStore: tokenPath(spec)}
	t, err := loadToken(spec)
	if err != nil {
		return st
	}
	st.LoggedIn = t.Valid() || t.RefreshToken != ""
	st.Expiry, st.CanRenew = t.Expiry, t.RefreshToken != ""
	return st
}

func randomState() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
