package tui

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/glaciyan/cchat/internal/api"
	"github.com/glaciyan/cchat/internal/server"
)

type screen struct {
	*testing.T
	c *api.Client
	m Model
}

var first, second = api.Target{Project: "me/app", Ref: "1"}, api.Target{Project: "me/app", Ref: "2"}

func by(s string) api.Caller { return api.Caller{Session: s, Machine: "desk"} }

func (s *screen) call(path string, req, resp any) {
	s.Helper()
	if err := s.c.Call(context.Background(), path, req, resp); err != nil {
		s.Fatalf("%s: %v", path, err)
	}
}

func (s *screen) join(session string, t api.Target, title string) string {
	s.Helper()
	var v api.View
	s.call("/v1/join", api.JoinReq{Caller: by(session), Target: t, Issue: &api.Issue{Title: title, State: "open"}}, &v)
	return v.You
}

func (s *screen) post(session, kind, body string, t api.Target) int64 {
	s.Helper()
	var r api.PostResp
	s.call("/v1/post", api.PostReq{Caller: by(session), Target: t, Type: kind, Body: body}, &r)
	return r.ID
}

func setup(t *testing.T) *screen {
	srv, err := server.Open(filepath.Join(t.TempDir(), "db"), "")
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { h.Close(); srv.Close() })
	return &screen{T: t, c: &api.Client{Base: h.URL, HTTP: h.Client()}}
}

func (s *screen) open(t api.Target) {
	s.m = New(s.c, t)
	s.send(tea.WindowSizeMsg{Width: 110, Height: 30})
	s.send(s.m.load()())
}

// send updates the model and runs loads and posts, but not timers.
func (s *screen) send(msg tea.Msg) {
	s.Helper()
	m, cmd := s.m.Update(msg)
	s.m = m.(Model)
	if _, key := msg.(tea.KeyPressMsg); !key || cmd == nil || s.m.writing && !s.m.sending {
		if _, ok := msg.(sent); !ok || cmd == nil {
			return
		}
	}
	switch out := cmd().(type) {
	case snapshot, sent:
		s.send(out)
	}
}

func (s *screen) keys(ks ...string) {
	s.Helper()
	special := map[string]rune{"enter": tea.KeyEnter, "tab": tea.KeyTab, "esc": tea.KeyEscape, "down": tea.KeyDown, "up": tea.KeyUp}
	for _, k := range ks {
		if c, ok := special[k]; ok {
			s.send(tea.KeyPressMsg{Code: c})
			continue
		}
		for _, r := range k {
			s.send(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
}

func (s *screen) shows(want ...string) {
	s.Helper()
	got := ansi.Strip(s.m.render())
	for _, w := range want {
		if !strings.Contains(got, w) {
			s.Fatalf("%q is missing from:\n%s", w, got)
		}
	}
	for i, l := range strings.Split(got, "\n") {
		if n := ansi.StringWidth(l); n > 110 {
			s.Fatalf("line %d is %d wide:\n%s", i, n, got)
		}
	}
	if n := strings.Count(got, "\n") + 1; n != 30 {
		s.Fatalf("%d lines instead of 30:\n%s", n, got)
	}
}

func TestReadAndWrite(t *testing.T) {
	s := setup(t)
	name := s.join("a", first, "Login")
	s.post("a", "note", "tests are green", first)
	s.open(first)
	s.shows("me/app#1", "Login", "@"+name, "tests are green")

	s.keys("enter", "well done", "enter")
	s.shows("Sent [2]", "you", "well done")
	if s.m.input.Value() != "" {
		t.Fatal("the sent text is still in the input")
	}
	var v api.View
	s.call("/v1/show", api.ShowReq{Target: first}, &v)
	if m := v.Messages[1]; m.Author != api.User || m.Body != "well done" {
		t.Fatalf("got %+v", m)
	}
}

func TestReplyGoesToOpenQuestionFirst(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	q := s.post("a", "question", "tabs or spaces?", first)
	s.post("a", "note", "meanwhile", first)
	s.open(first)
	s.shows("open question")
	s.keys("r")
	s.shows("Replying to [1]")
	s.keys("enter", "tabs", "enter")
	s.shows("answers [1]")
	var v api.View
	s.call("/v1/show", api.ShowReq{Target: first}, &v)
	if m := v.Messages[2]; m.ReplyTo != q || len(v.Questions) != 0 || s.m.reply != 0 {
		t.Fatalf("got %+v, questions %+v", m, v.Questions)
	}
}

func TestDraftStaysWithItsWorkItem(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	s.join("b", second, "Export")
	s.open(first)
	s.keys("enter", "for login only", "esc")
	for i, th := range s.m.threads {
		if th.Target == first {
			s.keys([]string{"down", "up"}[i])
		}
	}
	if s.m.at != second || s.m.input.Value() != "" {
		t.Fatalf("the draft followed to %s: %q", s.m.at, s.m.input.Value())
	}
	s.shows("me/app#2", "Export")
	for i, th := range s.m.threads {
		if th.Target == second {
			s.keys([]string{"down", "up"}[i])
		}
	}
	if s.m.at != first || s.m.input.Value() != "for login only" {
		t.Fatalf("the draft is gone: %q", s.m.input.Value())
	}
}

func TestTasksResultsAndPeople(t *testing.T) {
	s := setup(t)
	name := s.join("a", first, "Login")
	for _, text := range []string{"Write the parser\nwith details", "Use it"} {
		s.call("/v1/task/add", api.AddTaskReq{Caller: by("a"), Target: first, Text: text}, &api.Task{})
	}
	s.call("/v1/task/add", api.AddTaskReq{Caller: by("a"), Target: first, Text: "Document it", After: []int64{2}}, &api.Task{})
	s.call("/v1/task/claim", api.TaskReq{Caller: by("a"), Place: api.Place{Branch: "parser-branch", Dir: "/x"}, ID: 1}, &api.TaskResp{})
	s.call("/v1/post", api.PostReq{Caller: by("a"), Type: "result", Result: "failed", Task: 1, Finish: true, Body: "regex was too slow"}, &api.PostResp{})
	s.open(first)
	s.keys("2")
	s.shows("Tasks 1/3", "T1 Write the parser  failed", "T2 Use it  free", "not yet", "waits for T2")
	s.keys("3")
	s.shows("Results 1", "failed T1 @"+name, "regex was too slow")
	s.keys("4")
	s.shows("People 1", "branch parser-branch")
}

func TestNewActivityIsMarked(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	s.join("b", second, "Export")
	s.open(first)
	if strings.Contains(s.m.render(), "●") {
		t.Fatal("everything is new at the start")
	}
	s.m.seen[second]-- // as if something happened a second later
	s.shows("● #2")
}

func TestCompleteName(t *testing.T) {
	s := setup(t)
	name := s.join("a", first, "Login")
	s.open(first)
	s.keys("enter", "hi @"+name[:1], "tab")
	if got := s.m.input.Value(); got != "hi @"+name+" " {
		t.Fatalf("got %q", got)
	}
}

func TestFailedSendKeepsTheText(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	s.open(first)
	s.m.client = &api.Client{Base: "http://127.0.0.1:1", HTTP: s.c.HTTP}
	s.keys("enter", "important", "enter")
	s.shows("Not sent", "important")
	if s.m.input.Value() != "important" || s.m.sending {
		t.Fatal("the text is lost or sending is stuck")
	}
}

func TestMessagesCantControlTheTerminal(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	s.post("a", "note", "a\x1b]0;evil\x07b\x1b[2Jc\rd", first)
	s.open(first)
	if out := s.m.render(); strings.Contains(out, "\x1b]0") || strings.Contains(out, "\x1b[2J") || strings.ContainsAny(out, "\r\x07") {
		t.Fatalf("an escape sequence got through: %q", out)
	}
}

func TestEmptyServer(t *testing.T) {
	s := setup(t)
	s.open(api.Target{})
	s.shows("No work items yet", "No work item is open")
	s.keys("enter", "r", "down", "2")
}

func TestPastWorkItemsAreListed(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	s.post("a", "note", "all shipped", first)
	s.join("b", second, "Export")
	s.call("/v1/sync", api.SyncReq{Project: "me/app", Open: []api.Issue{{Number: 2, Title: "Export"}}}, &api.Empty{})
	s.post("a", "note", "a late remark makes the closed one the newest", first)
	s.open(api.Target{})
	if s.m.at != second {
		t.Fatalf("a closed work item was opened first: %s", s.m.at)
	}
	s.shows("── Past", "#1 Login", "closed")
	s.keys("down")
	s.shows("me/app#1", "all shipped")
	s.keys("enter", "nice", "enter")
	s.shows("Sent [", "nice")
}

func TestScrollingUpLoadsTheWholeChat(t *testing.T) {
	s := setup(t)
	s.join("a", first, "Login")
	for i := range keep + 50 {
		s.post("a", "note", fmt.Sprintf("message number %d.", i+1), first)
	}
	s.open(first)
	s.shows("message number 250.")
	s.keys("g")
	if n := len(s.m.view.Messages); n != keep+50 {
		t.Fatalf("%d messages are loaded", n)
	}
	s.shows("message number 51.") // still where the user was reading
	s.keys("g")
	s.shows("message number 1.")
	s.send(s.m.load()())
	s.shows("message number 1.")
}
