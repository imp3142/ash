package mcpx_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ash/internal/config"
	"ash/internal/mcpx"
)

// fakeSN is an MCP server behind an OAuth authorisation server that offers
// only the authorisation-code and refresh-token grants, as ServiceNow's do.
type fakeSN struct {
	URL       string
	mu        sync.Mutex
	codes     map[string]string // code -> PKCE challenge
	access    map[string]bool
	refresh   map[string]bool
	n         int
	refreshes int
	expiresIn int
}

func newFakeSN(t *testing.T) *fakeSN {
	t.Helper()
	f := &fakeSN{codes: map[string]string{}, access: map[string]bool{}, refresh: map[string]bool{}, expiresIn: 3600}
	s := mcp.NewServer(&mcp.Implementation{Name: "sn", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "get_ticket", Description: "Fetch a support ticket"},
		func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ticket"}}}, nil, nil
		})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp/server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": f.URL, "authorization_servers": []string{f.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/mcp/server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"authorization_endpoint": srv.URL + "/oauth_auth.do",
			"token_endpoint": srv.URL + "/oauth_token.do", "grant_types_supported": []string{"authorization_code", "refresh_token"}})
	})
	// The browser lands here; a logged-in user is sent straight back.
	mux.HandleFunc("/oauth_auth.do", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != "ash" || q.Get("code_challenge_method") != "S256" || q.Get("resource") != f.URL {
			http.Error(w, "bad authorisation request", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.n++
		code := fmt.Sprintf("code-%d", f.n)
		f.codes[code] = q.Get("code_challenge")
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/oauth_token.do", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		id, sec, ok := r.BasicAuth()
		if !ok {
			id, sec = r.Form.Get("client_id"), r.Form.Get("client_secret")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if id != "ash" || sec != "s3cret" {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			ch, ok := f.codes[r.Form.Get("code")]
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if !ok || ch != base64.RawURLEncoding.EncodeToString(sum[:]) {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			delete(f.codes, r.Form.Get("code"))
		case "refresh_token":
			if !f.refresh[r.Form.Get("refresh_token")] {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			delete(f.refresh, r.Form.Get("refresh_token")) // rotated
			f.refreshes++
		default:
			http.Error(w, `{"error":"unsupported_grant_type"}`, http.StatusBadRequest)
			return
		}
		f.n++
		at, rt := fmt.Sprintf("jwt-%d", f.n), fmt.Sprintf("refresh-%d", f.n)
		f.access[at], f.refresh[rt] = true, true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":%d}`, at, rt, f.expiresIn)
	})
	mux.HandleFunc("/mcp/server", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ok := f.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource/mcp/server"`)
			http.Error(w, `{"error":"Authorization header not found"}`, http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.URL = srv.URL + "/mcp/server"
	return f
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// playBrowser stands in for the person: it opens the login page and follows
// the redirect back to ASH's listener.
func playBrowser(t *testing.T) {
	old := mcpx.OpenBrowser
	mcpx.OpenBrowser = func(u string) error {
		go func() {
			resp, err := http.Get(u)
			if err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
	t.Cleanup(func() { mcpx.OpenBrowser = old })
}

func connected(t *testing.T, spec *config.MCPServer) (*mcpx.Pool, error) {
	t.Helper()
	pool, err := mcpx.Connect(context.Background(), cfgWith(map[string]*config.MCPServer{"tickets": spec}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return pool, pool.Servers()[0].Err
}

func TestOAuthLoginThenConnect(t *testing.T) {
	old := mcpx.TokenDir
	dir := t.TempDir()
	mcpx.TokenDir = func() string { return dir }
	t.Cleanup(func() { mcpx.TokenDir = old })
	playBrowser(t)

	f := newFakeSN(t)
	spec := &config.MCPServer{Name: "tickets", URL: f.URL,
		Auth: &config.MCPAuth{Type: "oauth", ClientID: "ash", ClientSecret: "s3cret", RedirectPort: freePort(t)}}

	// Before logging in, the server is down and says what to do.
	pool, err := connected(t, spec)
	pool.Close()
	if !errors.Is(err, mcpx.ErrNotLoggedIn) || !strings.Contains(err.Error(), "ashx mcp login tickets") {
		t.Fatalf("before login: %v", err)
	}
	if mcpx.LoginStatus(spec).LoggedIn {
		t.Fatal("logged in before logging in")
	}

	if err := mcpx.Login(context.Background(), spec, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if st := mcpx.LoginStatus(spec); !st.LoggedIn || !st.CanRenew {
		t.Fatalf("status after login: %+v", st)
	}
	pool, err = connected(t, spec)
	if err != nil {
		t.Fatalf("after login: %v", err)
	}
	if len(pool.Servers()[0].Tools) != 1 {
		t.Errorf("tools: %+v", pool.Servers()[0].Tools)
	}
	pool.Close()

	// The access token is revoked: the 401 renews it with the refresh
	// token, and the rotated refresh token is stored for next time.
	f.mu.Lock()
	f.access = map[string]bool{}
	f.mu.Unlock()
	pool, err = connected(t, spec)
	if err != nil {
		t.Fatalf("after revocation: %v", err)
	}
	pool.Close()
	pool, err = connected(t, spec) // with the rotated refresh token
	if err != nil || f.refreshes < 1 {
		t.Fatalf("second renewal: %v (refreshes %d)", err, f.refreshes)
	}
	pool.Close()

	// Logging out forgets the tokens.
	if err := mcpx.Logout(spec); err != nil {
		t.Fatal(err)
	}
	if mcpx.LoginStatus(spec).LoggedIn {
		t.Error("still logged in after logout")
	}
}

// The web interface starts the login and polls; the flow finishes on its
// own when the browser comes back.
func TestStartLoginFinishesOnItsOwn(t *testing.T) {
	old := mcpx.TokenDir
	dir := t.TempDir()
	mcpx.TokenDir = func() string { return dir }
	t.Cleanup(func() { mcpx.TokenDir = old })

	f := newFakeSN(t)
	spec := &config.MCPServer{Name: "tickets", URL: f.URL,
		Auth: &config.MCPAuth{Type: "oauth", ClientID: "ash", ClientSecret: "s3cret", RedirectPort: freePort(t)}}
	flow, err := mcpx.StartLogin(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if done, _ := flow.Done(); done {
		t.Fatal("done before the browser came back")
	}
	resp, err := http.Get(flow.AuthURL) // the person, in the other tab
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := flow.Wait(); err != nil {
		t.Fatal(err)
	}
	if done, err := flow.Done(); !done || err != nil {
		t.Errorf("done %v, %v", done, err)
	}
	if !mcpx.LoginStatus(spec).LoggedIn {
		t.Error("not logged in after the flow finished")
	}
}
