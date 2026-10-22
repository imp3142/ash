package main

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"ash/internal/config"
	"ash/internal/mcpx"
)

// Logging in to an MCP server that wants OAuth, from the web interface: the
// same flow as `ashx mcp login`. The page asks for the login page, opens it
// in a new tab and polls until the browser comes back to the redirect URI.
// When that URI is this interface's own address -- localhost on the port it
// serves -- the interface takes the return trip itself (loginCallback);
// otherwise the login listens on the URI's port, or, for a hosted URI, the
// address the browser lands on is pasted back. The redirect goes to the
// machine the browser runs on, so the login is offered only when the
// interface is on loopback -- which is also where the tokens belong.

// logins are the web logins in progress, by server name.
var logins = struct {
	sync.Mutex
	flows map[string]*webLogin
}{flows: map[string]*webLogin{}}

type webLogin struct {
	flow    *mcpx.LoginFlow
	started time.Time
}

type authOut struct {
	Server     string     `json:"server"`
	URL        string     `json:"url"`
	LoggedIn   bool       `json:"logged_in"`
	Expiry     *time.Time `json:"expiry,omitempty"`
	CanRenew   bool       `json:"can_renew"`
	InProgress bool       `json:"in_progress,omitempty"`
	AuthURL    string     `json:"auth_url,omitempty"`
	// Manual is set while a login to a hosted redirect URI waits for the
	// address the browser landed on to be pasted back.
	Manual   bool   `json:"manual,omitempty"`
	Redirect string `json:"redirect,omitempty"`
	Error    string `json:"error,omitempty"`
}

func (s *server) authServers() (*config.Config, []authOut, error) {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil {
		return nil, nil, err
	}
	var out []authOut
	names := cfg.ServerNames()
	sort.Strings(names)
	logins.Lock()
	defer logins.Unlock()
	for _, n := range names {
		spec := cfg.MCPServers[n]
		if spec.Auth == nil {
			continue
		}
		st := mcpx.LoginStatus(spec)
		a := authOut{Server: n, URL: spec.URL, LoggedIn: st.LoggedIn, CanRenew: st.CanRenew}
		if !st.Expiry.IsZero() {
			e := st.Expiry
			a.Expiry = &e
		}
		if l := logins.flows[n]; l != nil {
			if done, err := l.flow.Done(); !done {
				a.InProgress, a.AuthURL = true, l.flow.AuthURL
				a.Manual, a.Redirect = l.flow.Manual, l.flow.Redirect
			} else {
				if err != nil {
					a.Error = err.Error()
				}
				delete(logins.flows, n)
			}
		}
		out = append(out, a)
	}
	return cfg, out, nil
}

func (s *server) handleMCPAuth(w http.ResponseWriter, r *http.Request) {
	_, out, err := s.authServers()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if out == nil {
		out = []authOut{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out, "login_allowed": !s.public})
}

func (s *server) handleMCPLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Server string `json:"server"`
		Logout bool   `json:"logout"`
		// Callback is the address the browser landed on, for a login to a
		// hosted redirect URI.
		Callback string `json:"callback"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.public {
		writeError(w, http.StatusForbidden, fmt.Errorf("log in from the machine ASH runs on (`ashx mcp login %s`): "+
			"the login redirect comes back to this machine, and the tokens are stored for its user", req.Server))
		return
	}
	cfg, _, err := s.authServers()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	spec, ok := cfg.MCPServers[req.Server]
	if !ok || spec.Auth == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("no MCP server %q with auth configured", req.Server))
		return
	}
	if req.Logout {
		revoked, err := mcpx.Logout(r.Context(), spec)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"logged_out": true, "revoked": revoked})
		return
	}
	if req.Callback != "" {
		logins.Lock()
		l := logins.flows[req.Server]
		logins.Unlock()
		if l == nil {
			writeError(w, http.StatusConflict, fmt.Errorf("no login to %s is waiting for an address; start it again", req.Server))
			return
		}
		if err := l.flow.Complete(req.Callback); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"logged_in": true})
		return
	}
	logins.Lock()
	if l := logins.flows[req.Server]; l != nil {
		if done, _ := l.flow.Done(); !done {
			logins.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"auth_url": l.flow.AuthURL})
			return
		}
	}
	logins.Unlock()
	// The login outlives this request: it ends when the browser comes back.
	flow, err := mcpx.StartLoginWith(context.Background(), spec, mcpx.LoginOptions{Deliver: s.redirectsHere(spec)})
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	logins.Lock()
	logins.flows[req.Server] = &webLogin{flow: flow, started: time.Now()}
	logins.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"auth_url": flow.AuthURL})
}

// redirectsHere reports whether a server's redirect URI is this interface:
// a loopback host on the port it listens on. The login then cannot listen
// there -- the interface holds the port -- and the interface takes the
// browser's return trip instead.
func (s *server) redirectsHere(spec *config.MCPServer) bool {
	if spec.Auth == nil || s.port == "" {
		return false
	}
	u, err := url.Parse(spec.Auth.Redirect())
	if err != nil || u.Scheme != "http" {
		return false
	}
	return config.IsLoopback(u.Hostname()) && u.Port() == s.port
}

// loginCallback serves the browser's return trip for a login whose redirect
// URI is this interface. Only a request on the redirect path carrying the
// state of a login in progress is taken; anything else goes on to the page
// and the API as usual.
func (s *server) loginCallback(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("state") == "" {
			next.ServeHTTP(w, r)
			return
		}
		q := r.URL.Query()
		var name string
		var flow *mcpx.LoginFlow
		logins.Lock()
		for n, l := range logins.flows {
			if l.flow.Delivered && l.flow.Owns(r.URL.Path, q) {
				name, flow = n, l.flow
			}
		}
		logins.Unlock()
		if flow == nil {
			next.ServeHTTP(w, r)
			return
		}
		err := flow.Complete(r.URL.RawQuery)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "<p>ASH: logging in to %s failed: %s</p><p><a href=\"/\">Back to ASH</a></p>",
				html.EscapeString(name), html.EscapeString(err.Error()))
			return
		}
		fmt.Fprintf(w, "<p>ASH: logged in to %s. You can close this tab.</p><p><a href=\"/\">Back to ASH</a></p>"+
			"<script>setTimeout(()=>window.close(),1500)</script>", html.EscapeString(name))
	})
}
