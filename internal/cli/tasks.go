package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

var taskPattern = regexp.MustCompile(`^[tT](\d+)$`)

// taskID takes a leading task off the arguments, if there is one.
func (c *call) taskID() (int64, bool) {
	if len(c.args) == 0 {
		return 0, false
	}
	id, ok := parseTask(c.args[0])
	if ok {
		c.args = c.args[1:]
	}
	return id, ok
}

func parseTask(s string) (int64, bool) {
	m := taskPattern.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	return id, err == nil
}

// place says which checkout the caller works in.
func (c *call) place() api.Place {
	dir, branch, _ := strings.Cut(git(c.dir, "rev-parse", "--show-toplevel", "--abbrev-ref", "HEAD"), "\n")
	if !filepath.IsAbs(dir) {
		return api.Place{Dir: c.dir}
	}
	return api.Place{Branch: branch, Dir: dir}
}

// files reads --files. Paths become relative to the checkout, so that agents in
// different worktrees mean the same file by the same name.
func (c *call) files(p api.Place) (out []string) {
	for _, f := range names(c.flags["files"]) {
		if filepath.IsAbs(f) {
			if r, err := filepath.Rel(p.Dir, f); err == nil && r != ".." && !strings.HasPrefix(r, "../") {
				f = r
			}
		}
		out = append(out, f)
	}
	return out
}

func (c *call) warn(warnings []string) {
	for _, w := range warnings {
		c.say("WARNING: %s.", w)
	}
}

func task(c *call) error {
	if id, ok := c.taskID(); ok {
		if err := c.none(); err != nil {
			return err
		}
		var r api.TaskResp
		if err := c.server("/v1/task/show", api.TaskReq{ID: id}, &r); err != nil {
			return err
		}
		c.say("%s\n%s", renderTask(r.Task), quote(r.Task.Text))
		for _, m := range r.Log.Entries {
			c.say("\n%s", renderMessage(m, 1<<20, time.Now()))
		}
		return nil
	}
	r := api.AddTaskReq{Caller: c.caller, Target: c.target(), Files: c.files(c.place())}
	for _, s := range names(c.flags["after"]) {
		id, ok := parseTask(s)
		if !ok {
			return fmt.Errorf("--after takes tasks such as T3,T4, not %q", s)
		}
		r.After = append(r.After, id)
	}
	var err error
	if r.Text, err = c.text(); err != nil {
		return err
	}
	var t api.Task
	if err := c.server("/v1/task/add", r, &t); err != nil {
		return err
	}
	c.say("Added %s", renderTask(t))
	return nil
}

func tasks(c *call) error {
	t := c.target()
	if err := c.none(); err != nil {
		return err
	}
	if t.Ref == "" && c.caller.Session == "" {
		return errors.New("which work item? `cchat list` shows active ones")
	}
	var r api.Tasks
	if err := c.server("/v1/tasks", api.TasksReq{Caller: c.caller, Target: t}, &r); err != nil {
		return err
	}
	if len(r.Tasks) == 0 {
		c.say("%s has no tasks.", r.Thread)
	}
	for _, t := range r.Tasks {
		c.say("%s", renderTask(t))
	}
	return nil
}

func claimTask(c *call, id int64) error {
	if err := c.none(); err != nil {
		return err
	}
	p := c.place()
	var r api.TaskResp
	if err := c.server("/v1/task/claim", api.TaskReq{Caller: c.caller, Place: p, ID: id, Files: c.files(p)}, &r); err != nil {
		return err
	}
	c.say("T%d is yours until you finish it, release it or close this session.\n%s", id, quote(r.Task.Text))
	if len(r.Task.Waits) > 0 {
		c.say("It waits for %s. You are woken when that is finished, so end your turn if you have nothing else to do.", taskList(r.Task.Waits))
	}
	c.warn(r.Warnings)
	if len(r.Log.Entries) > 0 {
		c.say("\nTried so far, so don't repeat it:\n%s", renderLog(r.Log, time.Now()))
	}
	c.say("\nWhen it is finished, also if it failed: cchat done T%d --result %s \"what came out\"", id, strings.Join(api.Results, "|"))
	return nil
}

func releaseTask(c *call, id int64) error {
	if err := c.none(); err != nil {
		return err
	}
	var t api.Task
	if err := c.server("/v1/task/release", api.TaskReq{Caller: c.caller, ID: id}, &t); err != nil {
		return err
	}
	c.say("Released T%d. If you learned something, keep it for the next one: cchat log --task T%d --result unclear \"...\"", id, id)
	return nil
}

const resultHelp = `say how it went with --result:
  worked    it is done, or the idea paid off
  failed    it was tried and is no good. Say why and by how much, so nobody tries it again
  unclear   no verdict, say what is missing
  dropped   not tried, say why`

// result sends what came out of a task or an experiment.
func (c *call) result(r api.PostReq) (resp api.PostResp, err error) {
	r.Type, r.Result = "result", c.flags["result"]
	if r.Result == "" {
		return resp, errors.New(resultHelp)
	}
	if r.Body, err = c.text(); err != nil {
		return resp, err
	}
	code := codeLine(c.dir, c.cfg.Machine)
	if code != "" {
		r.Body += "\n" + code
	}
	if resp, err = c.send(r); err == nil && code != "" {
		c.say("%s. (If your work is elsewhere, name it with --dir next time.)", code)
	}
	return resp, err
}

func done(c *call) error {
	id, ok := c.taskID()
	if !ok {
		return errors.New("which task? cchat done T3 --result worked \"what came out\"")
	}
	resp, err := c.result(api.PostReq{Task: id, Finish: true})
	if err != nil || resp.Queued {
		return err
	}
	if resp.Finished {
		c.say("T%d is finished.", id)
	}
	if len(resp.Ready) > 0 {
		c.say("Free to claim now:")
		for i, t := range resp.Ready {
			if i == 10 {
				c.say("  and %d more: cchat tasks", len(resp.Ready)-i)
				break
			}
			c.say("  %s", renderTask(t))
		}
	}
	return nil
}

func logCommand(c *call) error {
	t := c.target()
	if c.flags["result"] != "" || len(c.args) > 0 {
		r := api.PostReq{Target: t}
		if s := c.flags["task"]; s != "" {
			var ok bool
			if r.Task, ok = parseTask(s); !ok {
				return fmt.Errorf("--task takes a task such as T3, not %q", s)
			}
		}
		_, err := c.result(r)
		return err
	}
	if t.Ref == "" && c.caller.Session == "" {
		return errors.New("which work item? `cchat list` shows active ones")
	}
	_, all := c.flags["all"]
	_, markdown := c.flags["markdown"]
	r := api.LogReq{Caller: c.caller, Target: t, Limit: 40}
	if all || markdown {
		r.Limit = -1
	}
	var l api.Log
	if err := c.server("/v1/log", r, &l); err != nil {
		return err
	}
	switch {
	case markdown:
		io.WriteString(c.out, markdownLog(l))
	case len(l.Entries) == 0:
		c.say("Nothing has been logged for %s.", l.Thread)
	default:
		c.say("%s", renderLog(l, time.Now()))
	}
	return nil
}

func taskList(ids []int64) string {
	var out []string
	for _, id := range ids {
		out = append(out, fmt.Sprintf("T%d", id))
	}
	return strings.Join(out, ", ")
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return clip(s, n)
}

func renderTask(t api.Task) string {
	state := "free"
	switch {
	case t.Done != 0:
		state = t.Result
	case t.Owner != "":
		state = "@" + t.Owner
	case len(t.Waits) > 0:
		state = "not yet"
	}
	s := fmt.Sprintf("T%d [%s] %s", t.ID, state, firstLine(t.Text, 160))
	if len(t.Waits) > 0 {
		s += ", waits for " + taskList(t.Waits)
	}
	if len(t.Files) > 0 && t.Done == 0 {
		s += " (files: " + strings.Join(t.Files, ", ") + ")"
	}
	if t.Done != 0 {
		s += fmt.Sprintf(" (cchat read %d)", t.Done)
	}
	return s
}

func renderLog(l api.Log, now time.Time) string {
	var b strings.Builder
	if n := l.Total - len(l.Entries); n > 0 {
		fmt.Fprintf(&b, "  %d earlier ones: cchat log --all\n", n)
	}
	for _, m := range l.Entries {
		about := ""
		if m.Task != 0 {
			about = fmt.Sprintf(" T%d", m.Task)
		}
		fmt.Fprintf(&b, "  [%d] %s%s: %s (@%s, %s)\n", m.ID, m.Result, about, firstLine(m.Body, 200), m.Author, api.Ago(m.Created, now))
	}
	b.WriteString("  One in full: cchat read <number>")
	return b.String()
}

// markdownLog is the whole log as a document that can be committed.
func markdownLog(l api.Log) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# What was tried for %s\n", l.Thread)
	for _, m := range l.Entries {
		_, rest, _ := strings.Cut(strings.TrimSpace(m.Body), "\n")
		about := ""
		if m.Task != 0 {
			about = fmt.Sprintf(", T%d", m.Task)
		}
		fmt.Fprintf(&b, "\n## %s: %s\n\n%s, @%s%s\n", m.Result, firstLine(m.Body, 1000), time.Unix(m.Created, 0).Format("2006-01-02 15:04"), m.Author, about)
		if rest = strings.TrimSpace(rest); rest != "" {
			fmt.Fprintf(&b, "\n%s\n", rest)
		}
	}
	return b.String()
}
