package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"ash/internal/config"
	"ash/internal/mcpx"
)

// Logging in to an MCP server that wants OAuth, from the web interface: the
// same flow as `ashx mcp login`. The page asks for the login page, opens it
// in a new tab and polls until the browser comes back to the redirect
// listener on 127.0.0.1. That redirect goes to the machine the browser runs
// on, so the login is offered only when the interface is on loopback --
// which is also where the tokens it stores belong.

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
	Error      string     `json:"error,omitempty"`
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
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if s.public {
		writeError(w, http.StatusForbidden, fmt.Errorf("log in from the machine ASH runs on (`ashx mcp login %s`): "+
			"the login redirect comes back to 127.0.0.1, and the tokens are stored for this machine's user", req.Server))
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
		if err := mcpx.Logout(spec); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"logged_out": true})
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
	flow, err := mcpx.StartLogin(context.Background(), spec)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	logins.Lock()
	logins.flows[req.Server] = &webLogin{flow: flow, started: time.Now()}
	logins.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"auth_url": flow.AuthURL})
}
