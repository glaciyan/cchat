// Package api holds the types shared by server, helper and CLI, and the HTTP client.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Agent states as reported by helpers. Offline is derived by the server when a
// machine has not been heard from.
const (
	Working     = "working"     // in a turn; mail arrives after the current tool call
	Idle        = "idle"        // turn finished, waiter connected: can be woken
	Unreachable = "unreachable" // turn finished, no waiter: cannot be woken
	Closed      = "closed"
	Offline     = "offline"
)

// Caller identifies a Claude session, or a subagent within it.
type Caller struct {
	Session string `json:"session"`
	AgentID string `json:"agent_id,omitempty"`
	Machine string `json:"machine,omitempty"`
}

type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	URL    string `json:"url"`
}

// Target names a thread. An empty Ref means the caller's most recently joined one.
type Target struct {
	Project string `json:"project,omitempty"`
	Ref     string `json:"ref,omitempty"`
}

func (t Target) String() string {
	if t.Ref == "general" {
		return t.Project + " general"
	}
	return t.Project + "#" + t.Ref
}

type (
	JoinReq struct {
		Caller
		Target
		Place
		Issue *Issue `json:"issue,omitempty"`
	}
	PostReq struct {
		Caller
		Target
		Type     string   `json:"type"`
		Body     string   `json:"body"`
		To       []string `json:"to,omitempty"`
		Wake     bool     `json:"wake,omitempty"` // wake To whatever the type
		ReplyTo  int64    `json:"reply_to,omitempty"`
		ClientID string   `json:"client_id"`        // makes retries safe
		Result   string   `json:"result,omitempty"` // for type result: one of Results
		Task     int64    `json:"task,omitempty"`   // the task a result belongs to
		Finish   bool     `json:"finish,omitempty"` // the result finishes Task
	}
	Recipient struct {
		Name string `json:"name"`
		How  string `json:"how"`
	}
	PostResp struct {
		ID         int64       `json:"id"`
		Thread     Target      `json:"thread"`
		Recipients []Recipient `json:"recipients,omitempty"`
		Unknown    []string    `json:"unknown,omitempty"`
		Released   bool        `json:"released,omitempty"`
		Finished   bool        `json:"finished,omitempty"`
		Notes      []string    `json:"notes,omitempty"`
		Ready      []Task      `json:"ready,omitempty"` // after finishing a task: what can start now
		Queued     bool        `json:"queued,omitempty"`
	}
	StatusReq struct {
		Caller
		Target
		Place
		State string   `json:"state"`
		Text  string   `json:"text"`
		Files []string `json:"files,omitempty"`
	}
	TextReq struct {
		Caller
		Target
		Place
		Text string `json:"text,omitempty"`
	}
	ShowReq struct {
		Caller
		Target
		Limit int `json:"limit,omitempty"` // 0 = default, <0 = all
	}
	ListReq struct {
		Project string `json:"project,omitempty"` // empty = all projects
		Past    bool   `json:"past,omitempty"`    // also closed and long quiet ones
	}
	SyncReq struct {
		Project string  `json:"project"`
		Open    []Issue `json:"open"` // every open issue; tracked ones missing here are closed
	}
	SubReq struct {
		Caller
		Type string `json:"type"`
		Stop bool   `json:"stop,omitempty"`
	}
	MessageReq struct {
		ID int64 `json:"id"`
	}
	ResolveReq struct {
		Caller
		ID int64 `json:"id"`
	}
	PresenceReq struct {
		Machine  string            `json:"machine"`
		Sessions []SessionPresence `json:"sessions"`
	}
	SessionPresence struct {
		Session string `json:"session"`
		State   string `json:"state"`
		Active  int64  `json:"active"`
	}
	AckReq struct {
		IDs []int64 `json:"ids"`
	}
	Empty struct{}
)

type Agent struct {
	Name    string `json:"name"`
	Machine string `json:"machine"`
	Project string `json:"project"`
	State   string `json:"state"`
	Active  int64  `json:"active"`
	Place
}

type Status struct {
	Agent   string   `json:"agent"`
	State   string   `json:"state"`
	Text    string   `json:"text"`
	Files   []string `json:"files,omitempty"`
	Updated int64    `json:"updated"`
	Stale   bool     `json:"stale,omitempty"`
}

type Message struct {
	ID      int64  `json:"id"`
	Thread  Target `json:"thread"`
	Author  string `json:"author"`
	Type    string `json:"type"`
	Body    string `json:"body"`
	ReplyTo int64  `json:"reply_to,omitempty"`
	Created int64  `json:"created"`
	Result  string `json:"result,omitempty"`
	Task    int64  `json:"task,omitempty"`
}

type Delivery struct {
	ID int64 `json:"id"`
	Caller
	Wake    bool    `json:"wake"`
	Message Message `json:"message"`
}

type Thread struct {
	Target
	Title       string `json:"title,omitempty"`
	IssueState  string `json:"issue_state,omitempty"`
	URL         string `json:"url,omitempty"`
	Summary     string `json:"summary,omitempty"`
	Claim       string `json:"claim,omitempty"`
	ReservedFor string `json:"reserved_for,omitempty"`
	Updated     int64  `json:"updated"`
	Active      int    `json:"active"` // member sessions that are not closed
}

type View struct {
	Thread    Thread    `json:"thread"`
	You       string    `json:"you,omitempty"`
	Agents    []Agent   `json:"agents,omitempty"`
	Statuses  []Status  `json:"statuses,omitempty"`
	Tasks     []Task    `json:"tasks,omitempty"`    // unfinished ones
	Finished  int       `json:"finished,omitempty"` // number of finished tasks
	Tried     int       `json:"tried,omitempty"`    // number of log entries
	Handoff   *Message  `json:"handoff,omitempty"`  // only while nobody picked it up
	Questions []Message `json:"questions,omitempty"`
	Messages  []Message `json:"messages,omitempty"`
	Total     int       `json:"total"`
}

type Me struct {
	Name    string   `json:"name,omitempty"` // empty: not joined
	Threads []Thread `json:"threads,omitempty"`
}

// Error is a reply from the server, as opposed to a failure to reach it.
type Error struct {
	Status int    `json:"-"`
	Msg    string `json:"error"`
}

func (e *Error) Error() string { return e.Msg }

func Errorf(status int, format string, a ...any) *Error {
	return &Error{status, fmt.Sprintf(format, a...)}
}

type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// Call posts req as JSON and decodes the answer into resp.
func (c *Client) Call(ctx context.Context, path string, req, resp any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.Base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
	res, err := c.HTTP.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		e := &Error{Status: res.StatusCode}
		if json.Unmarshal(data, e) != nil || e.Msg == "" {
			e.Msg = fmt.Sprintf("server answered %s", res.Status)
		}
		return e
	}
	return json.Unmarshal(data, resp)
}

type PullReq struct {
	Machine string `json:"machine"`
	After   int64  `json:"after"`
	WaitMS  int64  `json:"wait_ms"`
}

type PullResp struct {
	Deliveries []Delivery `json:"deliveries"`
}

func WriteJSON(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		e, ok := err.(*Error)
		if !ok {
			e = &Error{http.StatusInternalServerError, err.Error()}
		}
		w.WriteHeader(e.Status)
		v = e
	}
	json.NewEncoder(w).Encode(v)
}

func Ago(unix int64, now time.Time) string {
	d := now.Sub(time.Unix(unix, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}
