package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"ash/internal/config"
	"ash/internal/mcpx"
	"ash/internal/testfixture"
)

// A login whose redirect URI is the web interface's own address comes back
// to the interface, which finishes it; any other request on that path goes
// on to the page as usual.
func TestWebInterfaceTakesTheLoginCallback(t *testing.T) {
	dir := t.TempDir()
	old := mcpx.TokenDir
	mcpx.TokenDir = func() string { return dir }
	t.Cleanup(func() { mcpx.TokenDir = old })

	// A token endpoint that accepts any code from a public client.
	sn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.URL.Path != "/oauth_token.do" || r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("client_id") != "pub" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"a","refresh_token":"r","token_type":"Bearer","expires_in":1800}`)
	}))
	t.Cleanup(sn.Close)

	s := &server{port: "8347"}
	spec := &config.MCPServer{Name: "tickets", URL: sn.URL + "/mcp", Auth: &config.MCPAuth{Type: "oauth", ClientID: "pub",
		TokenAuthMethod: "none", RedirectURI: "http://localhost:8347/callback",
		AuthURL: sn.URL + "/oauth_auth.do", TokenURL: sn.URL + "/oauth_token.do"}}
	if !s.redirectsHere(spec) {
		t.Fatal("localhost:8347 is this interface")
	}
	other := *spec.Auth
	other.RedirectURI = "http://localhost:8765/callback"
	if s.redirectsHere(&config.MCPServer{Auth: &other}) {
		t.Fatal("another port is not this interface")
	}

	flow, err := mcpx.StartLoginWith(context.Background(), spec, mcpx.LoginOptions{Deliver: true})
	if err != nil {
		t.Fatal(err)
	}
	if !flow.Delivered || flow.Manual {
		t.Fatalf("delivered %v, manual %v", flow.Delivered, flow.Manual)
	}
	logins.Lock()
	logins.flows["tickets"] = &webLogin{flow: flow}
	logins.Unlock()
	t.Cleanup(func() { logins.Lock(); delete(logins.flows, "tickets"); logins.Unlock() })

	passed := 0
	h := s.loginCallback(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { passed++ }))

	// A request with someone else's state is not the login's.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/callback?code=x&state=forged", nil))
	if passed != 1 {
		t.Fatal("a forged state should go on to the page, not finish the login")
	}

	// The browser, sent back by ServiceNow with the flow's state.
	au, _ := url.Parse(flow.AuthURL)
	q := url.Values{"code": {"the-code"}, "state": {au.Query().Get("state")}}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/callback?"+q.Encode(), nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "logged in to tickets") {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body.String())
	}
	if passed != 1 {
		t.Error("the callback leaked through to the page")
	}
	if done, err := flow.Done(); !done || err != nil {
		t.Errorf("flow done %v, %v", done, err)
	}
	if !mcpx.LoginStatus(spec).LoggedIn {
		t.Error("tokens not stored")
	}
}

// A pmm-dump keeps its data in VictoriaMetrics chunks, not in files: the
// web interface must still find something to read in one given on its own.
func TestWebAnalysesAPMMDumpOnItsOwn(t *testing.T) {
	dump := t.TempDir()
	if err := testfixture.WritePMMDump(dump); err != nil {
		t.Fatal(err)
	}
	s := &server{base: options{db: filepath.Join(t.TempDir(), "none.db"), unpackDir: t.TempDir()}, cache: map[string]*analysed{}}
	a, _, err := s.analysis(dump, false)
	if err != nil {
		t.Fatalf("a pmm-dump on its own: %v", err)
	}
	if a.p.coll.Kind() != "pmm-dump" || a.p.empty() {
		t.Errorf("kind %s, empty %v", a.p.coll.Kind(), a.p.empty())
	}
}
