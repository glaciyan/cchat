package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

type world struct {
	*testing.T
	s     *Server
	c     *api.Client
	clock time.Time
}

func setup(t *testing.T) *world {
	s, err := Open(filepath.Join(t.TempDir(), "db"), "secret")
	if err != nil {
		t.Fatal(err)
	}
	w := &world{T: t, s: s, clock: time.Unix(1_800_000_000, 0)}
	s.now = func() time.Time { return w.clock }
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { srv.Close(); s.Close() })
	w.c = &api.Client{Base: srv.URL, Token: "secret", HTTP: srv.Client()}
	return w
}

func call[T any](w *world, path string, req any) (T, error) {
	var out T
	err := w.c.Call(context.Background(), path, req, &out)
	return out, err
}

func must[T any](w *world, path string, req any) T {
	w.Helper()
	out, err := call[T](w, path, req)
	if err != nil {
		w.Fatalf("%s: %v", path, err)
	}
	return out
}

func (w *world) refused(path string, req any, want string) {
	w.Helper()
	_, err := call[map[string]any](w, path, req)
	if err == nil || !strings.Contains(err.Error(), want) {
		w.Fatalf("%s: got %v, want error containing %q", path, err, want)
	}
}

var item = api.Target{Project: "me/app", Ref: "12"}

func who(session string) api.Caller { return api.Caller{Session: session, Machine: "desk"} }

func (w *world) join(session string) string {
	w.Helper()
	return must[api.View](w, "/v1/join", api.JoinReq{Caller: who(session), Target: item, Issue: &api.Issue{Title: "Auth", State: "OPEN"}}).You
}

func (w *world) presence(session, state string) {
	w.Helper()
	must[api.Empty](w, "/v1/presence", api.PresenceReq{Machine: "desk", Sessions: []api.SessionPresence{{Session: session, State: state, Active: w.clock.Unix()}}})
}

func (w *world) post(session, kind, body string, to ...string) api.PostResp {
	w.Helper()
	return must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who(session), Target: item, Type: kind, Body: body, To: to})
}

func (w *world) mail() map[string][]api.Delivery { // by session
	w.Helper()
	out := map[string][]api.Delivery{}
	for _, d := range must[api.PullResp](w, "/v1/pull", api.PullReq{Machine: "desk"}).Deliveries {
		out[d.Session] = append(out[d.Session], d)
	}
	return out
}

func TestTokenIsRequired(t *testing.T) {
	w := setup(t)
	w.c.Token = "wrong"
	w.refused("/v1/who", api.ListReq{}, "token")
}

func TestPostingNeedsJoining(t *testing.T) {
	w := setup(t)
	w.refused("/v1/post", api.PostReq{Caller: who("a"), Target: item, Type: "note", Body: "hi"}, "not joined")
	w.join("a")
	other := item
	other.Ref = "99"
	w.refused("/v1/post", api.PostReq{Caller: who("a"), Target: other, Type: "note", Body: "hi"}, "nobody has joined")
}

func TestNameSurvivesRejoinAndCloses(t *testing.T) {
	w := setup(t)
	name := w.join("a")
	w.presence("a", api.Closed)
	if again := w.join("a"); again != name {
		t.Fatalf("name changed from %s to %s", name, again)
	}
	if b := w.join("b"); b == name {
		t.Fatal("two sessions share a name")
	}
}

// Who gets mail, and who is woken by it, per message type.
func TestDeliveryRules(t *testing.T) {
	for _, c := range []struct {
		kind, body string
		to         bool
		want, wake bool
	}{
		{kind: "note", body: "plain"},
		{kind: "note", body: "thanks @NAME!", want: true},
		{kind: "question", body: "@NAME, which port?", want: true, wake: true},
		{kind: "question", body: "which port?", to: true, want: true, wake: true},
		{kind: "question", body: "anyone?"},
		{kind: "decision", body: "SQLite", want: true},
		{kind: "blocker", body: "CI is down", want: true},
		{kind: "blocker", body: "@NAME broke CI", want: true, wake: true},
		{kind: "handoff", body: "all yours", want: true},
		{kind: "handoff", body: "all yours", to: true, want: true, wake: true},
		{kind: "note", body: "mail me@NAME.com or see pkg/@NAME"},
	} {
		w := setup(t)
		w.join("a")
		name := w.join("b")
		var to []string
		if c.to {
			to = []string{name}
		}
		w.post("a", c.kind, strings.ReplaceAll(c.body, "NAME", name), to...)
		m := w.mail()
		if len(m["a"]) != 0 {
			t.Errorf("%s %q: the author got their own mail", c.kind, c.body)
		}
		if got := len(m["b"]) == 1; got != c.want {
			t.Errorf("%s %q: delivered=%v, want %v", c.kind, c.body, got, c.want)
		} else if got && m["b"][0].Wake != c.wake {
			t.Errorf("%s %q: wake=%v, want %v", c.kind, c.body, m["b"][0].Wake, c.wake)
		}
	}
}

func TestReplyWakesOnlyTheAsker(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	q := w.post("a", "question", "port?", b)
	r := must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who("b"), Type: "reply", ReplyTo: q.ID, Body: "7420"})
	if d := w.mail()["a"]; len(d) != 1 || !d[0].Wake || d[0].Message.ReplyTo != q.ID {
		t.Fatalf("asker got %+v", d)
	}
	// Answering an answer must not wake, or two agents could go on forever.
	must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who("a"), Type: "reply", ReplyTo: r.ID, Body: "thanks"})
	if d := w.mail()["b"]; len(d) != 2 || d[1].Wake {
		t.Fatalf("answerer got %+v", d)
	}
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item}); len(v.Questions) != 0 {
		t.Fatal("an answered question is still listed as open")
	}
}

func TestUnnamedQuestionGoesToClaimHolder(t *testing.T) {
	w := setup(t)
	w.join("a")
	w.join("b")
	must[api.Thread](w, "/v1/claim", api.TextReq{Caller: who("b")})
	w.post("a", "question", "who knows?")
	if d := w.mail()["b"]; len(d) != 1 || !d[0].Wake {
		t.Fatalf("holder got %+v", d)
	}
}

func TestUnknownRecipientSendsNothing(t *testing.T) {
	w := setup(t)
	w.join("a")
	w.refused("/v1/post", api.PostReq{Caller: who("a"), Target: item, Type: "question", Body: "?", To: []string{"nobody"}}, "nothing was sent")
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item}); v.Total != 0 {
		t.Fatal("the message was stored anyway")
	}
}

func TestNoteCanWake(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who("a"), Target: item, Type: "note", Body: "done", To: []string{b}, Wake: true})
	if d := w.mail()["b"]; len(d) != 1 || !d[0].Wake {
		t.Fatalf("got %+v", d)
	}
}

func TestResolve(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	q := w.post("a", "question", "?", b)
	n := w.post("a", "note", "x")
	w.refused("/v1/resolve", api.ResolveReq{Caller: who("b"), ID: n.ID}, "only questions")
	w.refused("/v1/resolve", api.ResolveReq{Caller: who("stranger"), ID: q.ID}, "not joined")
	for range 2 { // twice is harmless
		must[api.Message](w, "/v1/resolve", api.ResolveReq{Caller: who("b"), ID: q.ID})
	}
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item}); len(v.Questions) != 0 {
		t.Fatal("still listed as unanswered")
	}
}

func TestWakeLimit(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	for range wakesPerHour + 1 {
		w.post("a", "question", "?", b)
	}
	d := w.mail()["b"]
	if !d[wakesPerHour-1].Wake || d[wakesPerHour].Wake {
		t.Fatal("the limit does not apply after exactly wakesPerHour wakes")
	}
	w.clock = w.clock.Add(61 * time.Minute)
	w.post("a", "question", "?", b)
	if d := w.mail()["b"]; !d[len(d)-1].Wake {
		t.Fatal("the limit never resets")
	}
}

func TestRetriedPostIsStoredOnce(t *testing.T) {
	w := setup(t)
	w.join("a")
	r := api.PostReq{Caller: who("a"), Target: item, Type: "note", Body: "x", ClientID: "id1"}
	first, second := must[api.PostResp](w, "/v1/post", r), must[api.PostResp](w, "/v1/post", r)
	if first.ID != second.ID {
		t.Fatal("a retry created a second message")
	}
}

func TestClaims(t *testing.T) {
	claim := func(s string) api.TextReq { return api.TextReq{Caller: who(s), Target: item} }
	t.Run("exclusive, then freed by closing", func(t *testing.T) {
		w := setup(t)
		w.join("a")
		w.join("b")
		must[api.Thread](w, "/v1/claim", claim("a"))
		w.refused("/v1/claim", claim("b"), "holds")
		w.presence("a", api.Closed)
		must[api.Thread](w, "/v1/claim", claim("b"))
	})
	t.Run("kept by live sessions, lost by silent ones", func(t *testing.T) {
		w := setup(t)
		w.join("a")
		w.join("b")
		must[api.Thread](w, "/v1/claim", claim("a"))
		for range 5 {
			w.clock = w.clock.Add(lease/2 + time.Minute)
			w.presence("a", api.Idle)
		}
		w.refused("/v1/claim", claim("b"), "holds")
		w.clock = w.clock.Add(lease + time.Minute)
		must[api.Thread](w, "/v1/claim", claim("b"))
	})
	t.Run("only the holder releases", func(t *testing.T) {
		w := setup(t)
		w.join("a")
		w.join("b")
		must[api.Thread](w, "/v1/claim", claim("a"))
		w.refused("/v1/release", claim("b"), "do not hold")
		must[api.Target](w, "/v1/release", claim("a"))
	})
}

func TestHandoff(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	w.join("c")
	must[api.Thread](w, "/v1/claim", api.TextReq{Caller: who("a")})
	if r := w.post("a", "handoff", "state", b); !r.Released {
		t.Fatal("handing off kept the claim")
	}
	w.refused("/v1/claim", api.TextReq{Caller: who("c")}, "handed to")
	id := must[api.View](w, "/v1/show", api.ShowReq{Target: item}).Handoff.ID
	must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who("b"), Type: "reply", ReplyTo: id, Body: "can't take it"})
	if d := w.mail()["a"]; len(d) != 1 || !d[0].Wake {
		t.Fatal("declining a handoff does not wake its sender")
	}
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item}); v.Handoff == nil || v.Thread.ReservedFor != b {
		t.Fatalf("handoff is not shown: %+v", v)
	}
	must[api.Thread](w, "/v1/claim", api.TextReq{Caller: who("b")})
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item}); v.Handoff != nil || v.Thread.Claim != b {
		t.Fatal("an accepted handoff is still waiting")
	}
	// A recipient who never reacts must not block the work for good.
	w.post("b", "handoff", "again", b)
	w.clock = w.clock.Add(reservation + time.Minute)
	must[api.Thread](w, "/v1/claim", api.TextReq{Caller: who("c")})
}

func TestStatusIsOverwrittenAndGoesStale(t *testing.T) {
	w := setup(t)
	w.join("a")
	w.presence("a", api.Working)
	for _, text := range []string{"one", "two"} {
		must[api.Target](w, "/v1/status", api.StatusReq{Caller: who("a"), State: "working", Text: text, Files: []string{"x.go"}})
	}
	v := must[api.View](w, "/v1/show", api.ShowReq{Target: item})
	if len(v.Statuses) != 1 || v.Statuses[0].Text != "two" || v.Statuses[0].Stale {
		t.Fatalf("got %+v", v.Statuses)
	}
	w.presence("a", api.Closed)
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item}); !v.Statuses[0].Stale {
		t.Fatal("the status of a closed session is not stale")
	}
}

func TestSubagents(t *testing.T) {
	w := setup(t)
	main := w.join("a")
	w.join("b")
	sub := api.Caller{Session: "a", AgentID: "x1", Machine: "desk"}
	if me := must[api.Me](w, "/v1/sub", api.SubReq{Caller: sub, Type: "my-plugin:Code Reviewer"}); me.Name != main+"/code-reviewer-1" {
		t.Fatalf("got name %q", me.Name)
	}
	must[api.PostResp](w, "/v1/post", api.PostReq{Caller: sub, Target: item, Type: "decision", Body: "x"})
	m := w.mail()
	if len(m["a"]) != 0 || len(m["b"]) != 1 || m["b"][0].Message.Author != main+"/code-reviewer-1" {
		t.Fatalf("got %+v", m)
	}
	must[api.Me](w, "/v1/sub", api.SubReq{Caller: sub, Stop: true})
	r := w.post("b", "question", "why?", main+"/code-reviewer-1")
	if !strings.Contains(r.Recipients[0].How, "goes to @"+main) {
		t.Fatalf("got %+v", r.Recipients)
	}
	must[api.Me](w, "/v1/sub", api.SubReq{Caller: api.Caller{Session: "a", AgentID: "never-started"}, Stop: true})
}

func TestSyncHidesClosedIssues(t *testing.T) {
	w := setup(t)
	w.join("a")
	count := func() int { return len(must[[]api.Thread](w, "/v1/list", api.ListReq{Project: "me/app"})) }
	if count() != 1 {
		t.Fatal("not listed")
	}
	must[api.Empty](w, "/v1/sync", api.SyncReq{Project: "me/app"})
	if count() != 0 {
		t.Fatal("a closed issue is listed")
	}
	must[api.Empty](w, "/v1/sync", api.SyncReq{Project: "me/app", Open: []api.Issue{{Number: 12, Title: "New title"}}})
	if count() != 1 {
		t.Fatal("a reopened issue is not listed")
	}
}

func TestPullWaitsForMailAndAckRemovesIt(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	got := make(chan api.PullResp)
	go func() {
		var r api.PullResp
		w.c.Call(context.Background(), "/v1/pull", api.PullReq{Machine: "desk", WaitMS: 5000}, &r)
		got <- r
	}()
	time.Sleep(50 * time.Millisecond)
	w.post("a", "question", "?", b)
	select {
	case r := <-got:
		if len(r.Deliveries) != 1 {
			t.Fatalf("got %+v", r)
		}
		must[api.Empty](w, "/v1/ack", api.AckReq{IDs: []int64{r.Deliveries[0].ID}})
	case <-time.After(2 * time.Second):
		t.Fatal("pull did not return when mail came")
	}
	if len(w.mail()) != 0 {
		t.Fatal("acknowledged mail came again")
	}
}

func TestSilentMachineIsOffline(t *testing.T) {
	w := setup(t)
	w.join("a")
	b := w.join("b")
	w.presence("b", api.Idle)
	w.clock = w.clock.Add(machineQuiet + time.Second)
	if r := w.post("a", "question", "?", b); !strings.Contains(r.Recipients[0].How, "offline") {
		t.Fatalf("got %+v", r.Recipients)
	}
}

func TestConcurrentPosts(t *testing.T) {
	w := setup(t)
	w.c.HTTP = &http.Client{}
	w.join("a")
	errs := make(chan error)
	for i := range 40 {
		go func() {
			_, err := call[api.PostResp](w, "/v1/post", api.PostReq{Caller: who("a"), Target: item, Type: "note", Body: fmt.Sprint(i)})
			errs <- err
		}()
	}
	for range 40 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if v := must[api.View](w, "/v1/show", api.ShowReq{Target: item, Limit: -1}); len(v.Messages) != 40 {
		t.Fatalf("stored %d of 40", len(v.Messages))
	}
}
