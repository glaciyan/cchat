package server

import (
	"testing"

	"github.com/glaciyan/cchat/internal/api"
)

func (w *world) woken() map[string]bool { // by session, whoever has mail
	w.Helper()
	out := map[string]bool{}
	for s, ds := range w.mail() {
		out[s] = ds[len(ds)-1].Wake
	}
	return out
}

func TestUserWritesWithoutJoining(t *testing.T) {
	w := setup(t)
	a := w.join("a")
	w.join("b")
	w.join("gone")
	w.presence("gone", api.Closed)

	w.post(api.User, "note", "how is it going?")
	if got := w.woken(); len(got) != 2 || !got["a"] || !got["b"] {
		t.Fatalf("with no claim holder everyone should be woken, got %v", got)
	}
	must[api.ClaimResp](w, "/v1/claim", api.TextReq{Caller: who("a"), Target: item})
	w.post(api.User, "note", "and now?")
	if got := w.woken(); !got["a"] || got["b"] {
		t.Fatalf("only the claim holder should be woken, got %v", got)
	}
	before := len(w.mail()["b"])
	w.post(api.User, "note", "only you, @"+a)
	if ds := w.mail()["a"]; !ds[len(ds)-1].Wake || ds[len(ds)-1].Message.Author != api.User || len(w.mail()["b"]) != before {
		t.Fatal("a named agent should be the only one to get it, and be woken")
	}
}

func TestUserReplyWakesTheAuthor(t *testing.T) {
	w := setup(t)
	w.join("a")
	note := w.post("a", "note", "found something")
	must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who(api.User), Type: "reply", ReplyTo: note.ID, Body: "go on"})
	if !w.woken()["a"] {
		t.Fatal("the user's reply to a note did not wake its author")
	}
}

func TestAgentsCanAskTheUser(t *testing.T) {
	w := setup(t)
	w.join("a")
	r := w.post("a", "question", "which colour?", api.User)
	if len(r.Recipients) != 1 || r.Recipients[0].Name != api.User {
		t.Fatalf("got %+v", r)
	}
	if n := len(w.mail()); n != 0 {
		t.Fatal("mail was queued for the user, which nothing would ever fetch")
	}
	v := must[api.View](w, "/v1/show", api.ShowReq{Target: item})
	if len(v.Questions) != 1 || len(v.Agents) != 1 {
		t.Fatalf("the question is not open, or the user is listed as a session: %+v", v)
	}
	if as := must[[]api.Agent](w, "/v1/who", api.ListReq{}); len(as) != 1 {
		t.Fatalf("the user is listed as a session: %+v", as)
	}
}
