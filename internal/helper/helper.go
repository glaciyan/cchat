// Package helper is the per-machine process between local sessions and the
// server. It keeps mail in memory so hooks never wait on the network, holds the
// waiters that wake idle sessions, and queues posts while the server is away.
package helper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

type (
	// Event is what a hook reports. Kind is start, prompt, tool or end.
	Event struct {
		Kind    string `json:"kind"`
		Session string `json:"session"`
		AgentID string `json:"agent_id,omitempty"`
		PID     int    `json:"pid,omitempty"`
		Project string `json:"project,omitempty"`
	}
	EventResp struct {
		Joined bool           `json:"joined"`
		Mail   []api.Delivery `json:"mail,omitempty"`
	}
	WaitReplyReq struct {
		api.Caller
		MessageID int64 `json:"message_id"`
		WaitMS    int64 `json:"wait_ms"`
	}
)

type session struct {
	Name   string          `json:"name"`
	PID    int             `json:"pid"`
	State  string          `json:"state"`
	Active int64           `json:"active"`
	Subs   map[string]bool `json:"subs,omitempty"` // running subagents that have a name
}

type outItem struct {
	Path string          `json:"path"`
	Body json.RawMessage `json:"body"`
}

type persisted struct {
	Sessions map[string]*session `json:"sessions"`
	Outbox   []outItem           `json:"outbox,omitempty"`
}

type Helper struct {
	Machine string
	// OpenIssues asks GitHub for a project's open issues; nil for none.
	OpenIssues func(project string) ([]api.Issue, error)

	server *api.Client
	file   string

	mu      sync.Mutex
	st      persisted
	mail    map[string][]api.Delivery // by session
	waiters map[string]chan struct{}  // closed to dismiss
	acks    []int64
	after   int64
	changed chan struct{} // closed and replaced when mail arrives

	synced   map[string]time.Time // last GitHub refresh by project
	flushMu  sync.Mutex
	presence chan struct{}
}

func New(machine, dir string, server *api.Client) *Helper {
	h := &Helper{Machine: machine, server: server, file: filepath.Join(dir, "helper.json"),
		mail: map[string][]api.Delivery{}, waiters: map[string]chan struct{}{}, synced: map[string]time.Time{},
		changed: make(chan struct{}), presence: make(chan struct{}, 1)}
	if b, err := os.ReadFile(h.file); err == nil {
		if err := json.Unmarshal(b, &h.st); err != nil {
			log.Printf("ignoring unreadable %s: %v", h.file, err)
		}
	}
	if h.st.Sessions == nil {
		h.st.Sessions = map[string]*session{}
	}
	for _, s := range h.st.Sessions {
		if s.State == api.Idle { // its waiter reconnects if it is still there
			s.State = api.Unreachable
		}
	}
	return h
}

// save must be called with mu held.
func (h *Helper) save() {
	b, _ := json.Marshal(h.st)
	tmp := h.file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Print(err)
		return
	}
	if err := os.Rename(tmp, h.file); err != nil {
		log.Print(err)
	}
}

func (h *Helper) kick() {
	select {
	case h.presence <- struct{}{}:
	default:
	}
}

// setState must be called with mu held.
func (h *Helper) setState(s *session, state string) {
	s.Active = time.Now().Unix()
	if s.State != state {
		s.State = state
		h.save()
		h.kick()
	}
}

// Run talks to the server until ctx ends.
func (h *Helper) Run(ctx context.Context) {
	go h.presenceLoop(ctx)
	go h.reapLoop(ctx)
	go h.flushLoop(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		h.mu.Lock()
		after := h.after
		h.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 40*time.Second)
		var resp api.PullResp
		err := h.server.Call(c, "/v1/pull", api.PullReq{Machine: h.Machine, After: after, WaitMS: 25000}, &resp)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("pull: %v (retry in %s)", err, backoff)
			}
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
			}
			backoff = min(backoff*2, 15*time.Second)
			continue
		}
		if backoff > time.Second {
			h.kick() // the server may have missed state changes
		}
		backoff = time.Second
		if len(resp.Deliveries) > 0 {
			h.receive(resp.Deliveries)
		}
	}
}

func (h *Helper) receive(ds []api.Delivery) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range ds {
		if d.ID > h.after {
			h.after = d.ID
			h.mail[d.Session] = append(h.mail[d.Session], d)
		}
	}
	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Helper) presenceLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		h.mu.Lock()
		req := api.PresenceReq{Machine: h.Machine}
		for id, s := range h.st.Sessions {
			req.Sessions = append(req.Sessions, api.SessionPresence{Session: id, State: s.State, Active: s.Active})
		}
		h.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := h.server.Call(c, "/v1/presence", req, &api.Empty{})
		cancel()
		if err == nil { // closed sessions are reported once, then forgotten
			h.mu.Lock()
			for _, p := range req.Sessions {
				if s := h.st.Sessions[p.Session]; p.State == api.Closed && s != nil && s.State == api.Closed {
					delete(h.st.Sessions, p.Session)
					h.save()
				}
			}
			h.mu.Unlock()
		}
		select {
		case <-t.C:
		case <-h.presence:
		case <-ctx.Done():
			return
		}
	}
}

// reapLoop notices sessions that died without a SessionEnd hook.
func (h *Helper) reapLoop(ctx context.Context) {
	for {
		select {
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
			return
		}
		h.mu.Lock()
		for id, s := range h.st.Sessions {
			if s.PID > 0 && s.State != api.Closed && errors.Is(syscall.Kill(s.PID, 0), syscall.ESRCH) {
				h.dismiss(id)
				h.setState(s, api.Closed)
			}
		}
		h.mu.Unlock()
	}
}

// flushLoop retries what could not be sent, independent of the long poll.
func (h *Helper) flushLoop(ctx context.Context) {
	for {
		h.flush(ctx)
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

// flush sends queued posts in order, then acknowledgements.
func (h *Helper) flush(ctx context.Context) {
	h.flushMu.Lock()
	defer h.flushMu.Unlock()
	for {
		h.mu.Lock()
		if len(h.st.Outbox) == 0 {
			h.mu.Unlock()
			break
		}
		item := h.st.Outbox[0]
		h.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		var resp json.RawMessage
		err := h.server.Call(c, item.Path, item.Body, &resp)
		cancel()
		var refused *api.Error
		if errors.As(err, &refused) && refused.Status < 500 && refused.Status != 401 {
			log.Printf("server refused a queued %s, dropping it: %v: %s", item.Path, err, item.Body)
		} else if err != nil {
			return
		}
		h.mu.Lock()
		h.st.Outbox = h.st.Outbox[1:]
		h.save()
		h.mu.Unlock()
	}
	h.mu.Lock()
	acks := slices.Clone(h.acks)
	h.mu.Unlock()
	if len(acks) == 0 {
		return
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if h.server.Call(c, "/v1/ack", api.AckReq{IDs: acks}, &api.Empty{}) == nil {
		h.mu.Lock()
		h.acks = h.acks[len(acks):]
		h.mu.Unlock()
	}
}

// take removes and returns mail that match selects. mu must be held.
func (h *Helper) take(id string, match func(api.Delivery) bool) (out []api.Delivery) {
	var keep []api.Delivery
	for _, d := range h.mail[id] {
		if match(d) {
			out = append(out, d)
			h.acks = append(h.acks, d.ID)
		} else {
			keep = append(keep, d)
		}
	}
	h.mail[id] = keep
	if len(out) > 0 {
		go h.flush(context.Background())
	}
	return out
}

// forMain selects mail the session itself should see, which includes mail for
// subagents that are no longer running. mu must be held while it is used.
func (h *Helper) forMain(id string) func(api.Delivery) bool {
	return func(d api.Delivery) bool {
		s := h.st.Sessions[id]
		return d.AgentID == "" || s == nil || !s.Subs[d.AgentID]
	}
}

// dismiss ends a session's waiter without waking it. mu must be held.
func (h *Helper) dismiss(id string) {
	if w := h.waiters[id]; w != nil {
		close(w)
		delete(h.waiters, id)
	}
}

func (h *Helper) event(ctx context.Context, e Event) (r EventResp, err error) {
	if e.Kind == "start" {
		// The waiter starts at the same moment on resume and after compaction, so
		// leave the state and the mail to it, or to the next prompt or tool call.
		h.restore(ctx, e)
		go h.syncIssues(e.Project)
		h.mu.Lock()
		defer h.mu.Unlock()
		r.Joined = h.st.Sessions[e.Session] != nil
		return r, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.st.Sessions[e.Session]
	if s == nil {
		return r, nil
	}
	r.Joined = true
	if e.AgentID != "" { // a subagent's activity says nothing about its idle parent
		r.Mail = h.take(e.Session, func(d api.Delivery) bool { return d.AgentID == e.AgentID })
		return r, nil
	}
	if e.PID > 0 {
		s.PID = e.PID
	}
	if e.Kind == "end" {
		h.dismiss(e.Session)
		h.setState(s, api.Closed)
		return r, nil
	}
	h.dismiss(e.Session)
	h.setState(s, api.Working)
	r.Mail = h.take(e.Session, h.forMain(e.Session))
	return r, nil
}

// restore looks up a resumed session that joined something earlier.
func (h *Helper) restore(ctx context.Context, e Event) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var me api.Me
	if err := h.server.Call(ctx, "/v1/me", api.Caller{Session: e.Session}, &me); err == nil && len(me.Threads) > 0 {
		h.remember(e.Session, me.Name, e.PID)
	}
}

// syncIssues refreshes titles and open/closed state of tracked issues.
func (h *Helper) syncIssues(project string) {
	h.mu.Lock()
	fresh := time.Since(h.synced[project]) < 10*time.Minute
	h.mu.Unlock()
	if fresh || project == "" || h.OpenIssues == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var tracked []api.Thread
	if h.server.Call(ctx, "/v1/list", api.ListReq{Project: project}, &tracked) != nil || len(tracked) == 0 {
		return
	}
	open, err := h.OpenIssues(project)
	if err != nil {
		log.Printf("issues of %s: %v", project, err)
		return
	}
	if h.server.Call(ctx, "/v1/sync", api.SyncReq{Project: project, Open: open}, &api.Empty{}) == nil {
		h.mu.Lock()
		h.synced[project] = time.Now()
		h.mu.Unlock()
	}
}

func (h *Helper) remember(id, name string, pid int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.st.Sessions[id]
	if s == nil {
		s = &session{Subs: map[string]bool{}}
		h.st.Sessions[id] = s
	}
	s.Name = name
	if pid > 0 {
		s.PID = pid
	}
	if h.waiters[id] == nil {
		h.setState(s, api.Working)
	}
	h.save()
}

// wait blocks until a message that may wake the session arrives. An empty
// answer means the waiter is no longer needed.
func (h *Helper) wait(ctx context.Context, e Event) (r EventResp, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.st.Sessions[e.Session]; s == nil || s.State == api.Closed {
		h.mu.Unlock()
		h.restore(ctx, e)
		h.mu.Lock()
	}
	s := h.st.Sessions[e.Session]
	if s == nil {
		return r, nil
	}
	r.Joined = true
	if e.PID > 0 {
		s.PID = e.PID
	}
	h.dismiss(e.Session)
	mine := make(chan struct{})
	h.waiters[e.Session] = mine
	h.setState(s, api.Idle)
	for {
		match := h.forMain(e.Session)
		if slices.ContainsFunc(h.mail[e.Session], func(d api.Delivery) bool { return d.Wake && match(d) }) {
			delete(h.waiters, e.Session)
			h.setState(s, api.Working)
			r.Mail = h.take(e.Session, match)
			return r, nil
		}
		changed := h.changed
		h.mu.Unlock()
		select {
		case <-changed:
		case <-mine:
		case <-ctx.Done():
		}
		h.mu.Lock()
		if h.waiters[e.Session] != mine { // dismissed or replaced
			return r, nil
		}
		if ctx.Err() != nil { // the hook process went away: timeout or a dying session
			delete(h.waiters, e.Session)
			h.setState(s, api.Unreachable)
			return r, nil
		}
	}
}

// waitReply lets `cchat ask --wait` collect its own answer.
func (h *Helper) waitReply(ctx context.Context, r WaitReplyReq) (out EventResp, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.WaitMS)*time.Millisecond)
	defer cancel()
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		out.Mail = h.take(r.Session, func(d api.Delivery) bool {
			return d.Message.ReplyTo == r.MessageID && d.AgentID == r.AgentID
		})
		if len(out.Mail) > 0 || ctx.Err() != nil {
			return out, nil
		}
		changed := h.changed
		h.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
		}
		h.mu.Lock()
	}
}

func (h *Helper) sub(ctx context.Context, r api.SubReq) (me api.Me, err error) {
	h.mu.Lock()
	s := h.st.Sessions[r.Session]
	if s == nil || r.Stop && !s.Subs[r.AgentID] {
		h.mu.Unlock()
		return me, nil // not joined, or an internal agent we never saw start
	}
	if r.Stop {
		delete(s.Subs, r.AgentID)
		h.save()
		close(h.changed) // its unread mail now belongs to the session
		h.changed = make(chan struct{})
	}
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	r.Machine = h.Machine
	if err := h.server.Call(ctx, "/v1/sub", r, &me); err != nil || r.Stop {
		return me, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.Subs == nil {
		s.Subs = map[string]bool{}
	}
	s.Subs[r.AgentID] = true
	h.save()
	return me, nil
}

// proxy forwards a CLI call, adding this machine's name, and queues what can
// safely be sent later.
func (h *Helper) proxy(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		api.WriteJSON(w, nil, api.Errorf(400, "bad request: %v", err))
		return
	}
	req["machine"] = h.Machine
	body, _ := json.Marshal(req)
	queueable := r.URL.Path == "/v1/post" || r.URL.Path == "/v1/status"
	if queueable {
		h.mu.Lock()
		waiting := len(h.st.Outbox) > 0
		h.mu.Unlock()
		if waiting { // keep the order
			h.flush(r.Context())
			h.mu.Lock()
			if len(h.st.Outbox) > 0 {
				h.st.Outbox = append(h.st.Outbox, outItem{r.URL.Path, body})
				h.save()
				h.mu.Unlock()
				api.WriteJSON(w, map[string]bool{"queued": true}, nil)
				return
			}
			h.mu.Unlock()
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var resp json.RawMessage
	err := h.server.Call(ctx, r.URL.Path, json.RawMessage(body), &resp)
	var refused *api.Error
	if err != nil && !errors.As(err, &refused) {
		if queueable {
			h.mu.Lock()
			h.st.Outbox = append(h.st.Outbox, outItem{r.URL.Path, body})
			h.save()
			h.mu.Unlock()
			api.WriteJSON(w, map[string]bool{"queued": true}, nil)
			return
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		err = api.Errorf(503, "the cchat server can't be reached (%v). Carry on without it and try again later", err)
	}
	if err == nil && r.URL.Path == "/v1/join" {
		var v api.View
		id, _ := req["session"].(string)
		if json.Unmarshal(resp, &v) == nil {
			h.mu.Lock()
			name := v.You
			if s := h.st.Sessions[id]; s != nil {
				name = s.Name
			}
			h.mu.Unlock()
			h.remember(id, name, 0) // the next hook supplies the pid
		}
	}
	api.WriteJSON(w, resp, err)
}

func local[Req, Resp any](f func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			api.WriteJSON(w, nil, api.Errorf(400, "bad request: %v", err))
			return
		}
		// Reading on lets net/http notice when the hook process disappears.
		io.Copy(io.Discard, r.Body)
		resp, err := f(r.Context(), req)
		api.WriteJSON(w, resp, err)
	}
}

func (h *Helper) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /local/event", local(h.event))
	mux.HandleFunc("POST /local/wait", local(h.wait))
	mux.HandleFunc("POST /local/waitreply", local(h.waitReply))
	mux.HandleFunc("POST /local/sub", local(h.sub))
	mux.HandleFunc("POST /local/info", local(func(context.Context, api.Empty) (map[string]any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return map[string]any{"pid": os.Getpid(), "machine": h.Machine, "server": h.server.Base,
			"sessions": slices.Sorted(maps.Keys(h.st.Sessions)), "queued": len(h.st.Outbox)}, nil
	}))
	mux.HandleFunc("POST /v1/", h.proxy)
	return mux
}

// Serve answers on a unix socket that only this user can open.
func (h *Helper) Serve(ctx context.Context, socket string) error {
	os.Remove(socket) // the caller holds the lock, so a leftover is stale
	old := syscall.Umask(0o177)
	l, err := net.Listen("unix", socket)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go h.Run(runCtx)
	srv := &http.Server{Handler: h.Handler()}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
