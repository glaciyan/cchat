package helper

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glaciyan/cchat/internal/api"
	"github.com/glaciyan/cchat/internal/server"
)

type rig struct {
	*testing.T
	h    *Helper
	dir  string
	srv  *api.Client
	cli  *api.Client
	down atomic.Bool
}

func setup(t *testing.T) *rig {
	r := &rig{T: t, dir: t.TempDir()}
	s, err := server.Open(filepath.Join(r.dir, "db"), "")
	if err != nil {
		t.Fatal(err)
	}
	inner := s.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if r.down.Load() {
			panic(http.ErrAbortHandler) // drops the connection, like an unreachable server
		}
		inner.ServeHTTP(w, q)
	}))
	r.srv = &api.Client{Base: srv.URL, HTTP: &http.Client{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); srv.CloseClientConnections(); srv.Close(); s.Close() })
	r.h = New("desk", r.dir, r.srv)
	go r.h.Run(ctx)
	local := httptest.NewServer(r.h.Handler())
	t.Cleanup(func() { local.CloseClientConnections(); local.Close() })
	r.cli = &api.Client{Base: local.URL, HTTP: &http.Client{}}
	return r
}

var item = api.Target{Project: "me/app", Ref: "12"}

func (r *rig) call(path string, req, resp any) {
	r.Helper()
	if err := r.cli.Call(context.Background(), path, req, resp); err != nil {
		r.Fatalf("%s: %v", path, err)
	}
}

func (r *rig) join(id string) string {
	r.Helper()
	var v api.View
	r.call("/v1/join", api.JoinReq{Caller: api.Caller{Session: id}, Target: item}, &v)
	return v.You
}

func (r *rig) post(from, kind, body string, to ...string) (p api.PostResp) {
	r.Helper()
	r.call("/v1/post", api.PostReq{Caller: api.Caller{Session: from}, Target: item, Type: kind, Body: body, To: to, ClientID: body}, &p)
	return p
}

func (r *rig) event(kind, id, agent string) (e EventResp) {
	r.Helper()
	r.call("/local/event", Event{Kind: kind, Session: id, AgentID: agent}, &e)
	return e
}

func (r *rig) wait(ctx context.Context, id string) chan EventResp {
	out := make(chan EventResp, 1)
	go func() {
		var e EventResp
		if r.cli.Call(ctx, "/local/wait", Event{Session: id}, &e) == nil {
			out <- e
		}
	}()
	r.until("a waiter", func() bool { r.h.mu.Lock(); defer r.h.mu.Unlock(); return r.h.waiters[id] != nil })
	return out
}

func (r *rig) until(what string, ok func() bool) {
	r.Helper()
	for range 250 {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.Fatalf("timed out waiting for %s", what)
}

func (r *rig) state(id string) string {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	if s := r.h.st.Sessions[id]; s != nil {
		return s.State
	}
	return "gone"
}

func (r *rig) arrived(id string, n int) {
	r.Helper()
	r.until("mail", func() bool { r.h.mu.Lock(); defer r.h.mu.Unlock(); return len(r.h.mail[id]) == n })
}

func get(t *testing.T, c chan EventResp) EventResp {
	t.Helper()
	select {
	case e := <-c:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter did not return")
		panic("")
	}
}

func TestQuestionWakesButNoteDoesNot(t *testing.T) {
	r := setup(t)
	r.join("a")
	b := r.join("b")
	w := r.wait(context.Background(), "b")
	r.post("a", "note", "fyi @"+b)
	r.arrived("b", 1)
	select {
	case e := <-w:
		t.Fatalf("a note woke the session: %+v", e)
	case <-time.After(100 * time.Millisecond):
	}
	r.post("a", "question", "port?", b)
	if e := get(t, w); len(e.Mail) != 2 {
		t.Fatalf("got %d messages, want the question and the earlier note", len(e.Mail))
	}
	if r.state("b") != api.Working {
		t.Fatal("a woken session does not count as working")
	}
}

func TestUnjoinedSessionsAreLeftAlone(t *testing.T) {
	r := setup(t)
	if e := r.event("tool", "x", ""); e.Joined {
		t.Fatal("joined without asking")
	}
	var e EventResp
	r.call("/local/wait", Event{Session: "x"}, &e) // must return at once
}

func TestPromptDismissesWaiter(t *testing.T) {
	r := setup(t)
	r.join("a")
	w := r.wait(context.Background(), "a")
	r.event("tool", "a", "some-subagent") // background subagents don't end idleness
	if r.state("a") != api.Idle {
		t.Fatal("a subagent's tool call marked the idle parent as working")
	}
	r.event("prompt", "a", "")
	if e := get(t, w); len(e.Mail) != 0 {
		t.Fatalf("got %+v", e)
	}
	if r.state("a") != api.Working {
		t.Fatal("not working after a prompt")
	}
}

func TestLostWaiterMakesSessionUnreachable(t *testing.T) {
	r := setup(t)
	r.join("a")
	ctx, cancel := context.WithCancel(context.Background())
	r.wait(ctx, "a")
	cancel()
	r.until("unreachable", func() bool { return r.state("a") == api.Unreachable })
}

func TestMailMidTurnIsDeliveredOnce(t *testing.T) {
	r := setup(t)
	r.join("a")
	b := r.join("b")
	r.post("a", "question", "port?", b)
	r.arrived("b", 1)
	if e := r.event("tool", "b", ""); len(e.Mail) != 1 {
		t.Fatalf("got %+v", e)
	}
	if e := r.event("tool", "b", ""); len(e.Mail) != 0 {
		t.Fatal("delivered twice")
	}
	r.until("the ack to reach the server", func() bool {
		var p api.PullResp
		return r.srv.Call(context.Background(), "/v1/pull", api.PullReq{Machine: "desk"}, &p) == nil && len(p.Deliveries) == 0
	})
}

func TestSubagentMail(t *testing.T) {
	r := setup(t)
	r.join("a")
	b := r.join("b")
	var me api.Me
	r.call("/local/sub", api.SubReq{Caller: api.Caller{Session: "b", AgentID: "s1"}, Type: "Explore"}, &me)
	if me.Name != b+"/explore-1" {
		t.Fatalf("got %q", me.Name)
	}
	r.post("a", "question", "one", me.Name)
	r.arrived("b", 1)
	if e := r.event("tool", "b", ""); len(e.Mail) != 0 {
		t.Fatal("the parent took a running subagent's mail")
	}
	if e := r.event("tool", "b", "s1"); len(e.Mail) != 1 {
		t.Fatal("the subagent did not get its mail")
	}
	w := r.wait(context.Background(), "b")
	r.post("a", "question", "two", me.Name)
	r.arrived("b", 1)
	r.call("/local/sub", api.SubReq{Caller: api.Caller{Session: "b", AgentID: "s1"}, Stop: true}, &api.Me{})
	if e := get(t, w); len(e.Mail) != 1 {
		t.Fatal("a finished subagent's question did not reach its session")
	}
}

func TestAskWaitsForItsAnswer(t *testing.T) {
	r := setup(t)
	r.join("a")
	b := r.join("b")
	q := r.post("a", "question", "port?", b)
	got := make(chan EventResp, 1)
	go func() {
		var e EventResp
		r.cli.Call(context.Background(), "/local/waitreply", WaitReplyReq{Caller: api.Caller{Session: "a"}, MessageID: q.ID, WaitMS: 5000}, &e)
		got <- e
	}()
	r.call("/v1/post", api.PostReq{Caller: api.Caller{Session: "b"}, Type: "reply", ReplyTo: q.ID, Body: "7420"}, &api.PostResp{})
	if e := get(t, got); len(e.Mail) != 1 || e.Mail[0].Message.Body != "7420" {
		t.Fatalf("got %+v", e)
	}
	if e := r.event("tool", "a", ""); len(e.Mail) != 0 {
		t.Fatal("the answer came a second time")
	}
}

func TestPostsAreQueuedWhileServerIsDown(t *testing.T) {
	r := setup(t)
	r.join("a")
	r.down.Store(true)
	for _, body := range []string{"one", "two"} {
		if p := r.post("a", "note", body); !p.Queued {
			t.Fatal("not queued")
		}
	}
	if err := r.cli.Call(context.Background(), "/v1/claim", api.TextReq{Caller: api.Caller{Session: "a"}}, &api.Thread{}); err == nil {
		t.Fatal("claimed without a server")
	}
	if n := len(New("desk", r.dir, r.srv).st.Outbox); n != 2 {
		t.Fatalf("%d posts would survive a helper restart, want 2", n)
	}
	r.down.Store(false)
	var v api.View
	r.until("queued posts", func() bool {
		v = api.View{}
		return r.srv.Call(context.Background(), "/v1/show", api.ShowReq{Target: item}, &v) == nil && v.Total == 2
	})
	if v.Messages[0].Body != "one" {
		t.Fatal("the order was lost")
	}
}

func TestResumedSessionGetsStoredMail(t *testing.T) {
	r := setup(t)
	r.join("a")
	b := r.join("b")
	r.event("end", "b", "")
	r.until("the closed session to be reported", func() bool { return r.state("b") == "gone" })
	r.post("a", "question", "still there?", b)
	r.arrived("b", 1)
	// Both hooks fire together, in either order, and the waiter must win.
	w := make(chan EventResp, 1)
	go func() {
		var e EventResp
		r.cli.Call(context.Background(), "/local/wait", Event{Session: "b"}, &e)
		w <- e
	}()
	if e := r.event("start", "b", ""); !e.Joined || len(e.Mail) != 0 {
		t.Fatalf("got %+v", e)
	}
	if e := get(t, w); len(e.Mail) != 1 {
		t.Fatalf("got %+v", e)
	}
}

func TestCompactionKeepsSessionWakeable(t *testing.T) {
	r := setup(t)
	r.join("a")
	b := r.join("b")
	w := r.wait(context.Background(), "b")
	if e := r.event("start", "b", ""); !e.Joined {
		t.Fatal("forgotten")
	}
	if r.state("b") != api.Idle {
		t.Fatalf("state is %s", r.state("b"))
	}
	r.post("a", "question", "port?", b)
	if e := get(t, w); len(e.Mail) != 1 {
		t.Fatalf("got %+v", e)
	}
}
