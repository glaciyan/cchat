package server

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

func (w *world) task(session, text string, after ...int64) int64 {
	w.Helper()
	return must[api.Task](w, "/v1/task/add", api.AddTaskReq{Caller: who(session), Text: text, After: after}).ID
}

func (w *world) take(session string, id int64, files ...string) api.TaskResp {
	w.Helper()
	return must[api.TaskResp](w, "/v1/task/claim", take(session, id, files...))
}

func take(session string, id int64, files ...string) api.TaskReq {
	return api.TaskReq{Caller: who(session), ID: id, Files: files}
}

func (w *world) result(session string, id int64, result, body string, finish bool) api.PostResp {
	w.Helper()
	return must[api.PostResp](w, "/v1/post", api.PostReq{Caller: who(session), Type: "result", Result: result, Body: body, Task: id, Finish: finish})
}

// team joins a coordinator "c" and workers "a" and "b", all heard from.
func team(t *testing.T) *world {
	w := setup(t)
	for _, s := range []string{"c", "a", "b"} {
		w.join(s)
		w.presence(s, api.Working)
	}
	must[api.ClaimResp](w, "/v1/claim", api.TextReq{Caller: who("c")})
	return w
}

func TestTaskHasOneOwner(t *testing.T) {
	w := team(t)
	x, y := w.task("c", "x"), w.task("a", "y") // anyone who joined may add
	w.take("a", x)
	w.take("a", x) // again is harmless
	w.refused("/v1/task/claim", take("b", x), fmt.Sprintf("Free: T%d", y))
	w.refused("/v1/task/claim", take("stranger", y), "not joined")
	w.refused("/v1/task/release", take("b", x), "do not hold")
	must[api.Task](w, "/v1/task/release", take("a", x))
	w.take("b", x)
}

func TestRacingForTasks(t *testing.T) {
	w := team(t)
	var ids []int64
	for i := range 20 {
		ids = append(ids, w.task("c", fmt.Sprint("idea ", i)))
	}
	const agents = 10
	for i := range agents {
		w.join(fmt.Sprint("w", i))
	}
	var mu sync.Mutex
	owners := map[int64]int{}
	var wg sync.WaitGroup
	for i := range agents {
		wg.Go(func() {
			for _, id := range ids {
				if _, err := call[api.TaskResp](w, "/v1/task/claim", take(fmt.Sprint("w", i), id)); err == nil {
					mu.Lock()
					owners[id]++
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	for _, id := range ids {
		if owners[id] != 1 {
			t.Errorf("T%d was given to %d agents", id, owners[id])
		}
	}
}

func TestClosingFreesTasksAndTellsTheCoordinator(t *testing.T) {
	w := team(t)
	x := w.task("c", "x")
	w.take("a", x)
	w.presence("a", api.Closed)
	w.presence("a", api.Closed) // reported again after a lost answer
	if d := w.mail()["c"]; len(d) != 1 || !d[0].Wake || !strings.Contains(d[0].Message.Body, "free again") {
		t.Fatalf("coordinator got %+v", d)
	}
	w.take("b", x)
}

func TestTaskClaimsLastAsLongAsTheSession(t *testing.T) {
	w := team(t)
	x := w.task("c", "x")
	w.take("a", x)
	for range 5 {
		w.clock = w.clock.Add(lease/2 + time.Minute)
		w.presence("a", api.Idle)
	}
	w.refused("/v1/task/claim", take("b", x), "holds")
	w.clock = w.clock.Add(lease + time.Minute)
	w.take("b", x)
}

func TestFinishingWakesWhoWaited(t *testing.T) {
	w := team(t)
	x, y := w.task("c", "x"), w.task("c", "y")
	z := w.task("c", "z", x, y)
	if r := w.take("b", z); !slices.Equal(r.Task.Waits, []int64{x, y}) {
		t.Fatalf("waits for %v", r.Task.Waits)
	}
	w.take("a", x)
	w.take("a", y)
	if r := w.result("a", x, "worked", "done", true); !r.Finished {
		t.Fatal("not finished")
	}
	if d := w.mail()["b"]; len(d) != 1 || d[0].Wake {
		t.Fatalf("one of two is finished, got %+v", d)
	}
	w.result("a", y, "failed", "no good", true)
	if d := w.mail()["b"]; len(d) != 2 || !d[1].Wake || d[1].Message.Result != "failed" || d[1].Message.Task != y {
		t.Fatalf("both are finished, got %+v", d)
	}
	w.result("b", z, "worked", "done", true)
	d := w.mail()["c"]
	if len(d) != 3 || d[0].Wake || d[1].Wake || !d[2].Wake {
		t.Fatalf("the coordinator is to be woken by the last one only, got %+v", d)
	}
	w.refused("/v1/task/claim", take("a", z), "finished already")
}

func TestUnownedTaskThatBecomesReadyWakesTheCoordinator(t *testing.T) {
	w := team(t)
	x := w.task("c", "x")
	y := w.task("c", "y", x)
	w.take("a", x)
	r := w.result("a", x, "worked", "done", true)
	if len(r.Ready) != 1 || r.Ready[0].ID != y {
		t.Fatalf("ready: %+v", r.Ready)
	}
	if d := w.mail()["c"]; len(d) != 1 || !d[0].Wake {
		t.Fatalf("got %+v", d)
	}
}

func TestDependenciesStayWithinTheWorkItem(t *testing.T) {
	w := team(t)
	x := w.task("c", "x")
	other := api.Target{Project: "me/app", Ref: "13"}
	must[api.View](w, "/v1/join", api.JoinReq{Caller: who("a"), Target: other})
	w.refused("/v1/task/add", api.AddTaskReq{Caller: who("a"), Target: other, Text: "y", After: []int64{x}}, "not another task")
	w.refused("/v1/task/add", api.AddTaskReq{Caller: who("a"), Target: item, Text: "y", After: []int64{x + 1}}, "")
	if ts := must[api.Tasks](w, "/v1/tasks", api.TasksReq{Target: item}); len(ts.Tasks) != 1 {
		t.Fatalf("a refused task was stored: %+v", ts)
	}
}

func TestLogKeepsWhatWasTried(t *testing.T) {
	w := team(t)
	x, y := w.task("c", "x"), w.task("c", "y")
	w.take("a", x)
	w.result("a", x, "failed", "SoA layout: 2 % slower", false)
	w.result("a", x, "worked", "SIMD: 30 % faster", true)
	if len(w.mail()["b"]) != 0 {
		t.Fatal("results disturb agents that don't wait for them")
	}
	r := w.take("b", y)
	if len(r.Log.Entries) != 2 || r.Log.Entries[0].Result != "failed" || r.Log.Entries[0].Task != x {
		t.Fatalf("claiming does not show what was tried: %+v", r.Log)
	}
	// Late or unowned results are kept, but finish nothing.
	if r := w.result("b", x, "unclear", "also tried", true); r.Finished {
		t.Fatal("finished twice")
	}
	if r := w.result("a", y, "failed", "tried it too", true); r.Finished || len(r.Notes) != 1 {
		t.Fatalf("finished someone else's task: %+v", r)
	}
	if l := must[api.Log](w, "/v1/log", api.LogReq{Target: item}); l.Total != 4 || len(l.Entries) != 4 {
		t.Fatalf("got %+v", l)
	}
	w.refused("/v1/post", api.PostReq{Caller: who("a"), Type: "result", Result: "great", Body: "x"}, "must be one of")
}

func TestOverlappingFilesWarnBoth(t *testing.T) {
	w := team(t)
	x, y := w.task("c", "x"), w.task("c", "y")
	status := func(s string, files ...string) []string {
		return must[api.StatusResp](w, "/v1/status", api.StatusReq{Caller: who(s), Target: item, State: "working", Text: "t", Files: files}).Warnings
	}
	if r := w.take("a", x, "pkg/a.go"); len(r.Warnings) != 0 {
		t.Fatalf("got %v", r.Warnings)
	}
	if r := w.take("b", y, "./pkg"); len(r.Warnings) != 1 {
		t.Fatalf("got %v", r.Warnings)
	}
	if d := w.mail()["a"]; len(d) != 1 || d[0].Wake {
		t.Fatalf("the first one got %+v", d)
	}
	if got := status("b", "pkg/"); len(got) != 0 || len(w.mail()["a"]) != 1 {
		t.Fatalf("warned twice about the same overlap: %v", got)
	}
	if got := status("c", "other.go"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	w.result("a", x, "worked", "done", true)
	if got := status("c", "pkg/a.go"); len(got) != 1 || !strings.Contains(got[0], "pkg/a.go") { // only b is left
		t.Fatalf("got %v", got)
	}
}

func TestClash(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"a.go", "./a.go", true}, {"pkg", "pkg/x/a.go", true}, {"pkg/", "pkg/a.go", true}, {"pkg/*.go", "pkg/a.go", true},
		{"pkg", "pkg2/a.go", false}, {"a.go", "b.go", false}, {".", "a.go", true},
	} {
		if clash(c.a, c.b) != c.want || clash(c.b, c.a) != c.want {
			t.Errorf("%s and %s: want %v", c.a, c.b, c.want)
		}
	}
}

func TestSharedCheckoutWarns(t *testing.T) {
	w := team(t)
	x, y := w.task("c", "x"), w.task("c", "y")
	at := func(s string, id int64, dir string) []string {
		r := take(s, id)
		r.Place = api.Place{Branch: "b-" + s, Dir: dir}
		return must[api.TaskResp](w, "/v1/task/claim", r).Warnings
	}
	if got := at("a", x, "/repo"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	if got := at("b", y, "/repo"); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if got := at("b", y, "/tree"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	found := false
	for _, a := range must[api.View](w, "/v1/show", api.ShowReq{Target: item}).Agents {
		found = found || a.Branch == "b-b" && a.Dir == "/tree"
	}
	if !found {
		t.Fatal("show does not list branches")
	}
}

func TestSubagentsHoldTasks(t *testing.T) {
	w := team(t)
	x, y := w.task("c", "x"), w.task("c", "y")
	sub := func(id string) api.Caller { return api.Caller{Session: "a", AgentID: id, Machine: "desk"} }
	for _, id := range []string{"s1", "s2"} {
		must[api.Me](w, "/v1/sub", api.SubReq{Caller: sub(id), Type: "worker"})
	}
	p := api.Place{Dir: "/repo"}
	must[api.TaskResp](w, "/v1/task/claim", api.TaskReq{Caller: sub("s1"), ID: x, Place: p})
	w.refused("/v1/task/claim", api.TaskReq{Caller: sub("s2"), ID: x}, "holds")
	if r := must[api.TaskResp](w, "/v1/task/claim", api.TaskReq{Caller: sub("s2"), ID: y, Place: p}); len(r.Warnings) != 1 {
		t.Fatalf("siblings with tasks in one checkout: %v", r.Warnings)
	}
	must[api.Me](w, "/v1/sub", api.SubReq{Caller: sub("s1"), Stop: true})
	w.take("b", x) // free once the subagent has ended
	if r := w.result("a", y, "worked", "done by s2", true); !r.Finished {
		t.Fatal("a session can't finish its subagent's task")
	}
}
