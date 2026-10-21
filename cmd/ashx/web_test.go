package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := &server{base: options{db: "ash.db", dir: "."}, cache: map[string]*analysed{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/catalogue", s.handleCatalogue)
	mux.HandleFunc("POST /api/analyse", s.handleAnalyse)
	ts := httptest.NewServer(s.guard(mux))
	t.Cleanup(ts.Close)
	return ts
}

// The listener is on loopback, which any page open in the engineer's browser
// can reach. These are the three ways one would try.
func TestGuardRefusesOtherOrigins(t *testing.T) {
	ts := testServer(t)
	cases := []struct {
		name   string
		mutate func(*http.Request)
		want   int
	}{
		{"cross-origin", func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }, http.StatusForbidden},
		{"rebound host", func(r *http.Request) { r.Host = "evil.example" }, http.StatusForbidden},
		{"form post", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		{"same origin", func(r *http.Request) { r.Header.Set("Origin", ts.URL) }, http.StatusBadRequest}, // reaches the handler: no dir
	}
	for _, c := range cases {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/analyse", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		c.mutate(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: status %d, want %d", c.name, resp.StatusCode, c.want)
		}
	}
}

func TestCatalogueCarriesPacks(t *testing.T) {
	ts := testServer(t)
	resp, err := http.Get(ts.URL + "/api/catalogue")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Features, Classifiers, Clusters []struct{ Name, Pack string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	for kind, items := range map[string][]struct{ Name, Pack string }{
		"features": doc.Features, "classifiers": doc.Classifiers, "clusters": doc.Clusters,
	} {
		if len(items) == 0 {
			t.Errorf("no %s in the catalogue", kind)
			continue
		}
		if items[0].Name == "" || items[0].Pack == "" {
			t.Errorf("%s: first entry is missing its name or pack: %+v", kind, items[0])
		}
	}
}

// Every stored ticket gets a shape computed the way stage #4 computes the new
// problem's, and the page can open any one of them.
func TestTicketShapes(t *testing.T) {
	const db = "../../01.db"
	if _, err := os.Stat(db); err != nil {
		t.Skip("sample history not present")
	}
	s := &server{base: options{db: db, dir: "."}, cache: map[string]*analysed{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tickets", s.handleTickets)
	mux.HandleFunc("GET /api/ticket", s.handleTicket)
	ts := httptest.NewServer(s.guard(mux))
	t.Cleanup(ts.Close)

	get := func(path string, v any) int {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if v != nil {
			json.NewDecoder(resp.Body).Decode(v)
		}
		return resp.StatusCode
	}
	var doc struct {
		Cutoff  float64
		Tickets []ticketShape
	}
	if code := get("/api/tickets?cutoff=0.5", &doc); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if doc.Cutoff != 0.5 || len(doc.Tickets) == 0 {
		t.Fatalf("cutoff %v, %d tickets", doc.Cutoff, len(doc.Tickets))
	}
	shapes := map[string]bool{"single_cluster": true, "multi_cluster": true, "diffuse": true, "none": true}
	for _, tk := range doc.Tickets {
		if !shapes[tk.Shape] {
			t.Errorf("%s: shape %q", tk.Ticket, tk.Shape)
		}
		for _, c := range tk.Clusters {
			if c.Degree <= 0 || c.Degree > 1 {
				t.Errorf("%s: %s has degree %v", tk.Ticket, c.Cluster, c.Degree)
			}
		}
	}

	var one struct{ Shape string }
	if code := get("/api/ticket?cutoff=0.5&ticket="+url.QueryEscape(doc.Tickets[0].Ticket), &one); code != http.StatusOK || one.Shape != doc.Tickets[0].Shape {
		t.Errorf("detail: status %d, shape %q, want %q", code, one.Shape, doc.Tickets[0].Shape)
	}
	if code := get("/api/ticket?ticket=no-such-ticket", nil); code != http.StatusNotFound {
		t.Errorf("unknown ticket: status %d", code)
	}
	if code := get("/api/tickets?db=no-such.db", nil); code != http.StatusBadRequest {
		t.Errorf("missing database: status %d", code)
	}
}

// A ticket stored now carries the obvious actions it was evaluated with, and
// both the list and the detail page return them as stored.
func TestTicketActionsAreStored(t *testing.T) {
	const dir = "../../abcd"
	if _, err := os.Stat(dir); err != nil {
		t.Skip("collection abcd not present")
	}
	if testing.Short() {
		t.Skip("stores a whole collection, which takes most of a minute")
	}
	db := filepath.Join(t.TempDir(), "h.db")
	if err := run([]string{"store", "-db", db, "-ticket", "T-1", dir}); err != nil {
		t.Fatal(err)
	}
	s := &server{base: options{db: db, dir: "."}, cache: map[string]*analysed{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tickets", s.handleTickets)
	mux.HandleFunc("GET /api/ticket", s.handleTicket)
	ts := httptest.NewServer(s.guard(mux))
	t.Cleanup(ts.Close)

	var list struct{ Tickets []ticketShape }
	if resp, err := http.Get(ts.URL + "/api/tickets"); err != nil {
		t.Fatal(err)
	} else {
		json.NewDecoder(resp.Body).Decode(&list)
		resp.Body.Close()
	}
	if len(list.Tickets) != 1 || list.Tickets[0].Actions["medium"] == 0 {
		t.Fatalf("list: %+v, want T-1 with medium actions counted", list.Tickets)
	}

	var one struct {
		Recorded bool `json:"actions_recorded"`
		Actions  []struct {
			Name, Do string
			Fired    bool
		} `json:"obvious_actions"`
	}
	resp, err := http.Get(ts.URL + "/api/ticket?ticket=T-1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(&one)
	found := false
	for _, a := range one.Actions {
		if !a.Fired {
			t.Errorf("%s returned although it did not fire", a.Name)
		}
		if a.Name == "action.thp_enabled" && a.Do != "" {
			found = true
		}
	}
	if !one.Recorded || !found {
		t.Errorf("detail: recorded=%v, actions %+v; want action.thp_enabled with its text", one.Recorded, one.Actions)
	}
}
