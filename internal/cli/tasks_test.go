package cli

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

func TestParseTask(t *testing.T) {
	for in, want := range map[string]int64{"T3": 3, "t12": 12, "3": 0, "T": 0, "T3x": 0, "Tidy up": 0} {
		if got, ok := parseTask(in); got != want || ok != (want != 0) {
			t.Errorf("%q: got %d %v", in, got, ok)
		}
	}
}

func TestFilesAreRelativeToTheCheckout(t *testing.T) {
	c := &call{flags: map[string]string{"files": "/repo/tree/pkg/a.go, b.go,/etc/hosts"}}
	if got := strings.Join(c.files(api.Place{Dir: "/repo/tree"}), "|"); got != "pkg/a.go|b.go|/etc/hosts" {
		t.Fatalf("got %q", got)
	}
}

func TestPlace(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	plain := t.TempDir()
	if got := (&call{dir: plain}).place(); got != (api.Place{Dir: plain}) {
		t.Errorf("outside git: %+v", got)
	}
}

func TestTeamGuideIsInTheBinary(t *testing.T) {
	var out strings.Builder
	if Main([]string{"help", "team"}, nil, &out, &out); !strings.Contains(out.String(), "Coordinator") {
		t.Fatalf("got %q", out.String())
	}
}

func TestRenderTask(t *testing.T) {
	for want, k := range map[string]api.Task{
		"T1 [free] title":                  {ID: 1, Text: "title\ndetails"},
		"T1 [@otter] x (files: a.go)":      {ID: 1, Text: "x", Owner: "otter", Files: []string{"a.go"}},
		"T3 [not yet] x, waits for T1, T2": {ID: 3, Text: "x", Waits: []int64{1, 2}},
		"T1 [failed] x (cchat read 9)":     {ID: 1, Text: "x", Done: 9, Result: "failed", Files: []string{"a.go"}},
	} {
		if got := renderTask(k); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestLogs(t *testing.T) {
	l := api.Log{Thread: api.Target{Project: "a/b", Ref: "2"}, Total: 3, Entries: []api.Message{
		{ID: 7, Author: "otter", Type: "result", Result: "failed", Task: 4, Body: "SoA: 2 % slower\nMore lines touched."}}}
	short := renderLog(l, time.Now())
	if !strings.Contains(short, "[7] failed T4: SoA: 2 % slower (@otter") || strings.Contains(short, "More lines") || !strings.Contains(short, "2 earlier") {
		t.Errorf("got\n%s", short)
	}
	if md := markdownLog(l); !strings.Contains(md, "## failed: SoA: 2 % slower\n") || !strings.Contains(md, "\nMore lines touched.\n") {
		t.Errorf("got\n%s", md)
	}
}
