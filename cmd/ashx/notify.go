package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"ash/internal/casework"
	"ash/internal/config"
	"ash/internal/guard"
)

// ---------------------------------------------------------------------------
// Notifications and the server log
// ---------------------------------------------------------------------------
//
// watchCases follows every case's events. It writes a line to the server log
// for what matters (a status change, an approval asked for, an error) and
// sends what the configured channels subscribe to: a draft ready, a call
// waiting for approval, a decline, a failure, a conclusion.

// notifyEvents are the events a channel can subscribe to.
var notifyEvents = []string{"drafted", "approval", "declined", "failed", "concluded"}

var defaultNotifyEvents = []string{"drafted", "approval", "failed"}

type notice struct {
	Event  string `json:"event"`
	Case   int64  `json:"case_id"`
	Ticket string `json:"ticket,omitempty"`
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
	Text   string `json:"text"`
	Link   string `json:"link,omitempty"`
}

func (s *server) watchCases(ctx context.Context) {
	ch, cancel := s.bus.Subscribe(0)
	defer cancel()
	status := map[int64]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			switch e.Type {
			case "case":
				c := e.Data.(*casework.Case)
				if status[c.ID] == c.Status {
					continue
				}
				status[c.ID] = c.Status
				line := fmt.Sprintf("case %d%s: %s", c.ID, ticketSuffix(c.Ticket), c.Status)
				if c.Error != "" {
					line += ": " + c.Error
				}
				fmt.Fprintln(os.Stderr, line)
				switch c.Status {
				case casework.StatusDrafted:
					s.notify(notice{Event: "drafted", Case: c.ID, Ticket: c.Ticket, Title: c.Title, Status: c.Status, Text: "The draft reply is ready for review."})
				case casework.StatusDeclined:
					s.notify(notice{Event: "declined", Case: c.ID, Ticket: c.Ticket, Title: c.Title, Status: c.Status,
						Text: "Stage #4 found no precedents to reason from: " + strings.Join(c.Reasons, "; ")})
				case casework.StatusFailed:
					s.notify(notice{Event: "failed", Case: c.ID, Ticket: c.Ticket, Title: c.Title, Status: c.Status, Text: "The case failed: " + c.Error})
				}
			case "activity":
				a := e.Data.(*casework.Activity)
				switch a.Kind {
				case "error", "tool_error", "refused":
					fmt.Fprintf(os.Stderr, "case %d: %s %s: %s\n", a.Case, a.Role, a.Kind, oneLine(truncateTo(a.Text, 300)))
				case "concluded":
					fmt.Fprintf(os.Stderr, "case %d: planner concluded: %s\n", a.Case, oneLine(truncateTo(a.Text, 300)))
					s.notify(notice{Event: "concluded", Case: a.Case, Text: "The planner concluded: " + a.Text})
				}
			case "approval":
				d := e.Data.(map[string]any)
				r := d["request"].(*guard.Request)
				if decided, _ := d["decided"].(bool); decided {
					fmt.Fprintf(os.Stderr, "case %d: %s decided (allowed: %v)\n", r.Case, r.Tool, d["allowed"])
					continue
				}
				fmt.Fprintf(os.Stderr, "case %d: %s asks to call %s\n", r.Case, r.Role, r.Tool)
				s.notify(notice{Event: "approval", Case: r.Case, Text: fmt.Sprintf("%s wants to call %s and is waiting for approval.", r.Role, r.Tool)})
			}
		}
	}
}

func ticketSuffix(t string) string {
	if t == "" {
		return ""
	}
	return " (" + t + ")"
}

// notify sends a notice to every enabled channel subscribed to its event.
func (s *server) notify(n notice) {
	o := s.base
	cfg, err := loadConfig(&o)
	if err != nil || len(cfg.Notify.Channels) == 0 {
		return
	}
	if n.Ticket == "" || n.Title == "" {
		if c, err := s.cases.Store.Case(n.Case); err == nil {
			n.Ticket, n.Title = c.Ticket, c.Title
		}
	}
	if base := strings.TrimRight(cfg.Notify.BaseURL, "/"); base != "" {
		n.Link = fmt.Sprintf("%s/#/cases/%d", base, n.Case)
	}
	for i := range cfg.Notify.Channels {
		ch := cfg.Notify.Channels[i]
		if ch.Disabled || !subscribed(ch, n.Event) {
			continue
		}
		go func() {
			if err := send(cfg, &ch, n); err != nil {
				fmt.Fprintf(os.Stderr, "notify %s: %v\n", ch.Name, err)
			}
		}()
	}
}

func subscribed(ch config.Channel, event string) bool {
	events := ch.Events
	if len(events) == 0 {
		events = defaultNotifyEvents
	}
	for _, e := range events {
		if e == event {
			return true
		}
	}
	return false
}

// send delivers one notice in the channel's format.
func send(cfg *config.Config, ch *config.Channel, n notice) error {
	url := ch.Endpoint()
	if url == "" {
		return fmt.Errorf("no URL (is %s set?)", ch.URLEnv)
	}
	head := fmt.Sprintf("ASH case %d", n.Case)
	if n.Ticket != "" {
		head += " · " + n.Ticket
	}
	if n.Title != "" {
		head += " · " + n.Title
	}
	text := head + "\n" + n.Text
	if n.Link != "" {
		text += "\n" + n.Link
	}
	var body any
	switch ch.Kind {
	case "slack", "teams":
		body = map[string]string{"text": text}
	default:
		body = n
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	hc, err := cfg.HTTPClient("", 20*time.Second, false)
	if err != nil {
		return err
	}
	resp, err := hc.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// ---------------------------------------------------------------------------
// the server log, kept for the Logs page
// ---------------------------------------------------------------------------

type logLine struct {
	N    int64     `json:"n"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// logRing keeps the last lines written to stderr.
type logRing struct {
	mu    sync.Mutex
	next  int64
	lines []logLine
}

const logKeep = 3000

var serverLog = &logRing{}

func (l *logRing) add(text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	l.lines = append(l.lines, logLine{N: l.next, At: time.Now(), Text: text})
	if len(l.lines) > logKeep {
		l.lines = append([]logLine(nil), l.lines[len(l.lines)-logKeep:]...)
	}
}

func (l *logRing) since(after int64) []logLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []logLine{}
	for _, ln := range l.lines {
		if ln.N > after {
			out = append(out, ln)
		}
	}
	return out
}

// captureStderr copies everything written to stderr into the log ring as
// well as to the terminal.
func captureStderr() {
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	os.Stderr = w
	go func() {
		buf := make([]byte, 32<<10)
		var pending []byte
		for {
			n, err := r.Read(buf)
			if n > 0 {
				orig.Write(buf[:n])
				pending = append(pending, buf[:n]...)
				for {
					i := bytes.IndexByte(pending, '\n')
					if i < 0 {
						break
					}
					serverLog.add(string(pending[:i]))
					pending = pending[i+1:]
				}
			}
			if err != nil {
				return
			}
		}
	}()
}

func (s *server) handleLogs(w http.ResponseWriter, r *http.Request) {
	var after int64
	fmt.Sscan(r.URL.Query().Get("after"), &after)
	writeJSON(w, http.StatusOK, map[string]any{"lines": serverLog.since(after)})
}
