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
//     browser (with PKCE), catches the redirect on the configured loopback
//     redirect URI -- or, for a hosted callback, takes the address the
//     browser landed on, pasted back -- exchanges the code for tokens and
//     stores them, readable only by this user;
//   - from then on every connection renews the access token with the stored
//     refresh token, and stores what the server sends back (refresh tokens
//     may rotate);
//   - `ashx mcp logout <server>` revokes the refresh token at the server's
//     revocation endpoint, when it has one, and forgets the tokens.
//
// The endpoints are discovered the way the MCP authorisation spec describes:
// the server's protected-resource metadata (RFC 9728) names its
// authorisation server, whose metadata (RFC 8414) names the endpoints.

// ErrNotLoggedIn is returned when a server needs a login that has not
// happened, or whose tokens no longer work.
var ErrNotLoggedIn = errors.New("not logged in")

// endpoints are an authorisation server's URLs.
type endpoints struct {
	AuthURL       string `json:"auth_url"`
	TokenURL      string `json:"token_url"`
	RevocationURL string `json:"revocation_url,omitempty"`
}

// serverEndpoints are a server's endpoints: the configured ones, the rest
// discovered. Revocation is optional, so only the other two force a
// discovery.
func serverEndpoints(ctx context.Context, spec *config.MCPServer) (endpoints, error) {
	a := spec.Auth
	ep := endpoints{AuthURL: a.AuthURL, TokenURL: a.TokenURL, RevocationURL: a.RevocationURL}
	if ep.AuthURL != "" && ep.TokenURL != "" {
		return ep, nil
	}
	found, err := discover(ctx, spec.URL)
	if err != nil {
		return ep, fmt.Errorf("finding the OAuth endpoints (set auth_url and token_url to skip discovery): %w", err)
	}
	if ep.AuthURL == "" {
		ep.AuthURL = found.AuthURL
	}
	if ep.TokenURL == "" {
		ep.TokenURL = found.TokenURL
	}
	if ep.RevocationURL == "" {
		ep.RevocationURL = found.RevocationURL
	}
	return ep, nil
}

// oauthConfig builds the oauth2 configuration for a server, discovering
// what the config does not give.
func oauthConfig(ctx context.Context, spec *config.MCPServer) (*oauth2.Config, error) {
	a := spec.Auth
	ep, err := serverEndpoints(ctx, spec)
	if err != nil {
		return nil, err
	}
	secret := a.Secret()
	if a.ClientSecretEnv != "" && secret == "" {
		return nil, fmt.Errorf("mcp server %q: client_secret_env names %s, which is not set", spec.Name, a.ClientSecretEnv)
	}
	return &oauth2.Config{
		ClientID: a.ClientID, ClientSecret: secret, Scopes: a.Scopes,
		Endpoint:    oauth2.Endpoint{AuthURL: ep.AuthURL, TokenURL: ep.TokenURL, AuthStyle: authStyle(a, secret)},
		RedirectURL: a.Redirect(),
	}, nil
}

// authStyle is how the client authenticates at the token endpoint.
func authStyle(a *config.MCPAuth, secret string) oauth2.AuthStyle {
	switch {
	case a.TokenAuthMethod == "client_secret_basic":
		return oauth2.AuthStyleInHeader
	case a.TokenAuthMethod == "client_secret_post", a.TokenAuthMethod == "none", secret == "":
		// A public client sends only its ID, in the form.
		return oauth2.AuthStyleInParams
	}
	return oauth2.AuthStyleAutoDetect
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
				RevocationEndpoint    string `json:"revocation_endpoint"`
			}
			if getJSON(ctx, wk, &meta) == nil && meta.TokenEndpoint != "" && meta.AuthorizationEndpoint != "" {
				return endpoints{AuthURL: meta.AuthorizationEndpoint, TokenURL: meta.TokenEndpoint,
					RevocationURL: meta.RevocationEndpoint}, nil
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

// Logout revokes a server's refresh token, when the server has a
// revocation endpoint, and forgets its tokens. A revocation that fails does
// not keep the tokens: the result says what happened to it.
func Logout(ctx context.Context, spec *config.MCPServer) (revoked string, err error) {
	if t, lerr := loadToken(spec); lerr == nil {
		revoked = revoke(ctx, spec, t)
	}
	err = os.Remove(tokenPath(spec))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return revoked, err
}

// revoke asks the server to revoke a token (RFC 7009), the refresh token
// when there is one, and says how it went.
func revoke(ctx context.Context, spec *config.MCPServer, t *oauth2.Token) string {
	ep, err := serverEndpoints(ctx, spec)
	if err != nil || ep.RevocationURL == "" {
		return "not revoked: the server names no revocation endpoint (set revocation_url)"
	}
	tok, hint := t.RefreshToken, "refresh_token"
	if tok == "" {
		tok, hint = t.AccessToken, "access_token"
	}
	form := url.Values{"token": {tok}, "token_type_hint": {hint}}
	a := spec.Auth
	secret := a.Secret()
	basic := secret != "" && authStyle(a, secret) != oauth2.AuthStyleInParams
	if !basic {
		form.Set("client_id", a.ClientID)
		if secret != "" {
			form.Set("client_secret", secret)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.RevocationURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "not revoked: " + err.Error()
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basic {
		req.SetBasicAuth(url.QueryEscape(a.ClientID), url.QueryEscape(secret))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "not revoked: " + err.Error()
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "not revoked: the server answered " + resp.Status
	}
	return "revoked at " + ep.RevocationURL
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
// wait for the browser to come back. Manual is set for a hosted redirect
// URI, which ASH cannot listen on: the person pastes the address the browser
// landed on, and Complete finishes the login with it.
type LoginFlow struct {
	AuthURL string
	Manual  bool
	// Delivered is set when the caller receives the browser's return trip
	// itself -- the web interface, when the redirect URI is its own address
	// -- and hands it to Complete.
	Delivered bool
	Redirect  string
	finished  chan struct{}
	err       error
	got       chan callback
}

// callback is what came back from the authorisation page.
type callback struct {
	code string
	err  error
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

// Complete finishes a login with the address the browser was sent back to
// (or just its query string), and waits for the token exchange.
func (f *LoginFlow) Complete(address string) error {
	if done, _ := f.Done(); done {
		return errors.New("this login has already finished")
	}
	address = strings.TrimSpace(address)
	q, err := url.ParseQuery(address)
	if u, perr := url.Parse(address); perr == nil && (u.RawQuery != "" || u.Scheme != "") {
		q, err = u.Query(), nil
	}
	if err != nil {
		return fmt.Errorf("that is not the address the login sent the browser to: %w", err)
	}
	select {
	case f.got <- f.parse(q):
	default:
		return errors.New("this login has already finished")
	}
	return f.Wait()
}

// parse reads a callback's query; state is the value the flow sent.
func (f *LoginFlow) parse(q url.Values) callback {
	switch {
	case q.Get("error") != "":
		return callback{err: fmt.Errorf("the server refused the login: %s %s", q.Get("error"), q.Get("error_description"))}
	case q.Get("state") != f.state():
		return callback{err: errors.New("the login came back with the wrong state; try again")}
	case q.Get("code") == "":
		return callback{err: errors.New("the login came back without a code")}
	}
	return callback{code: q.Get("code")}
}

// Owns reports whether a request to the redirect URI is this flow's: the
// path the flow redirects to, carrying the state it sent.
func (f *LoginFlow) Owns(path string, q url.Values) bool {
	u, err := url.Parse(f.Redirect)
	if err != nil {
		return false
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	return path == p && q.Get("state") != "" && q.Get("state") == f.state()
}

// state is the flow's anti-forgery value, read back from its own page URL.
func (f *LoginFlow) state() string {
	u, err := url.Parse(f.AuthURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("state")
}

// StartLogin begins the browser login for one server and returns the page
// to open. For a loopback redirect URI it listens there -- on both IPv4 and
// IPv6 for "localhost", which a browser may resolve either way -- and the
// flow finishes on its own when the browser comes back; for a hosted one,
// Complete finishes it. Either way the code is exchanged for tokens, which
// are stored. A login not completed within five minutes (fifteen when the
// address is pasted) fails. The CLI opens the page and waits; the web
// interface opens it in a new tab and polls.
func StartLogin(ctx context.Context, spec *config.MCPServer) (*LoginFlow, error) {
	return StartLoginWith(ctx, spec, LoginOptions{})
}

// LoginOptions change how a login receives the browser's return trip.
type LoginOptions struct {
	// Deliver means the caller already serves the redirect URI's address
	// and will pass the return trip to Complete: no listener is opened.
	Deliver bool
}

// StartLoginWith is StartLogin with options.
func StartLoginWith(ctx context.Context, spec *config.MCPServer, opts LoginOptions) (*LoginFlow, error) {
	if spec.Auth == nil {
		return nil, fmt.Errorf("mcp server %q has no auth configured", spec.Name)
	}
	cfg, err := oauthConfig(ctx, spec)
	if err != nil {
		return nil, err
	}
	redirect, err := url.Parse(cfg.RedirectURL)
	if err != nil {
		return nil, fmt.Errorf("redirect_uri: %w", err)
	}
	verifier := oauth2.GenerateVerifier()
	codeOpts := append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}, resourceParam(spec)...)
	flow := &LoginFlow{AuthURL: cfg.AuthCodeURL(randomState(), codeOpts...), Redirect: cfg.RedirectURL,
		finished: make(chan struct{}), got: make(chan callback, 1)}

	timeout := 5 * time.Minute
	var srvs []*http.Server
	switch {
	case opts.Deliver:
		flow.Delivered = true
	case config.IsLoopback(redirect.Hostname()):
		lns, err := listen(redirect)
		if err != nil {
			return nil, err
		}
		path := redirect.Path
		if path == "" {
			path = "/"
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			res := flow.parse(r.URL.Query())
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if res.err != nil {
				fmt.Fprintf(w, "<p>ASH: login failed: %s</p>", html.EscapeString(res.err.Error()))
			} else {
				fmt.Fprint(w, "<p>ASH: logged in. You can close this tab.</p><script>setTimeout(()=>window.close(),1500)</script>")
			}
			select {
			case flow.got <- res:
			default:
			}
		})
		for _, ln := range lns {
			srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: h}
			srvs = append(srvs, srv)
			go srv.Serve(ln)
		}
	default:
		flow.Manual = true
		timeout = 15 * time.Minute
	}

	go func() {
		defer func() {
			for _, srv := range srvs {
				srv.Close()
			}
		}()
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		var res callback
		select {
		case res = <-flow.got:
		case <-wait.Done():
			select { // anything pasted later is too late
			case flow.got <- callback{}:
			default:
			}
			flow.finish(fmt.Errorf("no login within %s", timeout))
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

// listen opens the listeners a loopback redirect URI needs.
func listen(redirect *url.URL) ([]net.Listener, error) {
	host, port := redirect.Hostname(), redirect.Port()
	// "localhost" is IPv4 and IPv6, and a browser may try either. IPv4 is
	// required: listening on IPv6 alone while something else holds the
	// IPv4 port would send the browser to that something else.
	required, optional := host, ""
	if strings.EqualFold(host, "localhost") {
		required, optional = "127.0.0.1", "::1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(required, port))
	if err != nil {
		return nil, fmt.Errorf("listening for the login redirect on %s: %w -- another login, or `ashx serve` on that port "+
			"(log in from its web interface then, which takes the redirect itself); the port must be the one registered in redirect_uri",
			redirect.Host, err)
	}
	lns := []net.Listener{ln}
	if optional != "" {
		if ln6, err := net.Listen("tcp", net.JoinHostPort(optional, port)); err == nil {
			lns = append(lns, ln6)
		}
	}
	return lns, nil
}

// Login runs the browser login from a terminal: it opens the page and waits
// for the browser to come back, or, for a hosted redirect URI, asks for the
// address the browser landed on.
func Login(ctx context.Context, spec *config.MCPServer, say func(string), ask func(string) (string, error)) error {
	flow, err := StartLogin(ctx, spec)
	if err != nil {
		return err
	}
	say("Opening the login page in your browser. If it does not open, visit:\n\n  " + flow.AuthURL + "\n")
	if err := OpenBrowser(flow.AuthURL); err != nil {
		say("(could not open a browser: " + err.Error() + ")")
	}
	if !flow.Manual {
		return flow.Wait()
	}
	addr, err := ask("After logging in, the browser is sent to " + flow.Redirect + "?code=...\nPaste that whole address here: ")
	if err != nil {
		return err
	}
	return flow.Complete(addr)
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
