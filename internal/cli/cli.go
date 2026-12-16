// Package cli is the command agents use, and the hooks that connect sessions.
package cli

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/glaciyan/cchat/internal/api"
	"github.com/glaciyan/cchat/internal/helper"
	"github.com/glaciyan/cchat/internal/server"
	"github.com/glaciyan/cchat/internal/tui"
)

const usage = `cchat: chat for the user's agent sessions, for larger work only

Work items are GitHub issues: 12, owner/repo#12, or "general" for a project without
issues. Without one, commands mean the work item you joined last.

  cchat join 12                   join a work item and see its state
  cchat new "title" [--body ..]   create a GitHub issue and join it
  cchat show [12] [--all]         summary, who does what, handoff, recent messages
  cchat list [--all-projects]     active work items
  cchat who  [--all-projects]     open sessions
  cchat whoami                    your name and work items
  cchat leave [12]

  cchat status [12] "text" [--state working|blocked|done] [--files a,b]
  cchat claim [12]                take ownership; also accepts a handoff
  cchat release [12]
  cchat post [12] "text" [--type note|decision|blocker] [--to @name]
  cchat ask [12] [@name] "text" [--wait 90s]     without @name it goes to whoever holds the claim
  cchat post --wake @name "text"                 wakes them, for news that needs no answer
  cchat reply <id> "text"
  cchat resolve <id>              take a question off the unanswered list
  cchat read <id>                 one message in full
  cchat summary [12] "text"       replace the pinned summary
  cchat handoff [12] [--to @name] <<'EOF'   (run it without input to see the format)

Several agents on one issue: whoever claims the issue coordinates, the others claim tasks.
Read cchat help team first. With claim, status, done and log, --dir PATH names the worktree
you work in if you are not inside it, so that the right branch and commit are recorded.
  cchat task [12] "title" [--after T1,T2] [--files a,b]     add a task; a heredoc can hold details
  cchat tasks [12]                all tasks; cchat task T3 shows one in full
  cchat claim T3 [--files a,b]    take a task; also shows what was tried so far
  cchat release T3                give it back unfinished
  cchat done T3 --result worked|failed|unclear|dropped "what came out"
  cchat log --result failed [--task T3] "what was tried, numbers, why"     log an experiment
  cchat log [12] [--all] [--markdown]     what worked and what didn't

  cchat publish [12] "text"       comment on the GitHub issue. This can be public!

  cchat tui [12]                  for the user: read all chats and write to the agents

Text can come from a heredoc instead: cchat post 12 <<'EOF'
`

// teamGuide is part of the binary because sessions need permission to read files
// in the plugin's directory.
//
//go:embed team.md
var teamGuide string

type command struct {
	values []string // flags that take a value
	bools  []string
	named  bool // needs to know the calling agent
	run    func(*call) error
}

// call is one parsed command line.
type call struct {
	ctx    context.Context
	args   []string
	flags  map[string]string
	caller api.Caller
	cfg    Config
	client *api.Client
	dir    string
	stdin  io.Reader
	out    io.Writer
}

var commands map[string]command

func init() { // a literal would be an initialisation cycle with addCaller
	all := []string{"all-projects"}
	commands = map[string]command{
		"join":    {named: true, run: join},
		"new":     {named: true, values: []string{"body", "label"}, run: newIssue},
		"show":    {bools: []string{"all"}, run: show},
		"list":    {bools: all, run: list},
		"who":     {bools: all, run: who},
		"whoami":  {named: true, run: whoami},
		"leave":   {named: true, run: leave},
		"status":  {named: true, values: []string{"state", "files", "dir"}, run: status},
		"task":    {named: true, values: []string{"after", "files"}, run: task},
		"tasks":   {run: tasks},
		"done":    {named: true, values: []string{"result", "dir"}, run: done},
		"log":     {named: true, values: []string{"result", "task", "dir"}, bools: []string{"all", "markdown"}, run: logCommand},
		"claim":   {named: true, values: []string{"files", "dir"}, run: claim},
		"release": {named: true, run: release},
		"post":    {named: true, values: []string{"type", "to", "wake"}, run: post},
		"ask":     {named: true, values: []string{"to", "wait"}, run: ask},
		"reply":   {named: true, run: reply},
		"resolve": {named: true, run: resolve},
		"read":    {run: read},
		"summary": {named: true, run: summary},
		"handoff": {named: true, values: []string{"to"}, run: handoff},
		"publish": {named: true, run: publish},
		"tui":     {run: terminal},
	}
}

func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintln(stderr, "cchat:", err)
		return 1
	}
	if len(args) == 0 || slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		if len(args) > 1 && args[1] == "team" {
			io.WriteString(stdout, teamGuide)
			return 0
		}
		io.WriteString(stdout, usage)
		return 0
	}
	var err error
	switch args[0] {
	case "hook":
		if len(args) != 2 {
			return 0
		}
		return hook(args[1], stdin, stdout, stderr)
	case "serve":
		err = serve(args[1:], stderr)
	case "helper":
		err = helperCommand(args[1:], stdout)
	default:
		err = runCommand(args, stdin, stdout)
	}
	if err != nil {
		return fail(err)
	}
	return 0
}

func runCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	cmd, ok := commands[args[0]]
	if !ok {
		return fmt.Errorf("unknown command %q, see `cchat help`", args[0])
	}
	pos, flags, err := parse(args[1:], append([]string{"caller"}, cmd.values...), append([]string{"help"}, cmd.bools...))
	if err != nil {
		return err
	}
	if _, help := flags["help"]; help {
		io.WriteString(stdout, usage)
		return nil
	}
	c := &call{args: pos, flags: flags, stdin: stdin, out: stdout}
	c.caller.Session, c.caller.AgentID, _ = strings.Cut(flags["caller"], ":")
	if cmd.named && c.caller.Session == "" {
		return errors.New("can't tell which agent is calling. Run cchat as its own command that starts with `cchat " +
			args[0] + "`: no path, no wrapper, nothing like `cd` or `&&` before it. (It only works inside Claude sessions that have the cchat hooks.)")
	}
	if c.caller.Session == api.User {
		return errors.New("the user writes with `cchat tui`")
	}
	if c.cfg, err = loadConfig(); err != nil {
		return err
	}
	if c.client, err = connect(); err != nil {
		return err
	}
	if c.dir, err = filepath.Abs(flags["dir"]); err != nil {
		return err
	}
	if st, err := os.Stat(c.dir); err != nil || !st.IsDir() {
		return fmt.Errorf("--dir: there is no directory %s", c.dir)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	c.ctx = ctx
	return cmd.run(c)
}

// parse accepts flags anywhere, since agents put them anywhere.
func parse(args, values, bools []string) (pos []string, flags map[string]string, err error) {
	flags = map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(pos, args[i+1:]...), flags, nil
		}
		if !strings.HasPrefix(a, "--") || strings.ContainsAny(a, " \n") {
			pos = append(pos, a)
			continue
		}
		name, value, has := strings.Cut(a[2:], "=")
		switch {
		case slices.Contains(bools, name):
			flags[name] = "true"
		case !slices.Contains(values, name):
			return nil, nil, fmt.Errorf("unknown flag --%s, see `cchat help`", name)
		case has:
			flags[name] = value
		case i+1 == len(args):
			return nil, nil, fmt.Errorf("--%s needs a value", name)
		default:
			i++
			flags[name] = args[i]
		}
	}
	return pos, flags, nil
}

var refPattern = regexp.MustCompile(`^(?:([\w.-]+/[\w.-]+)?#)?(\d+)$|^general$`)

// target takes a leading work item off the arguments, if there is one.
func (c *call) target() api.Target {
	if len(c.args) == 0 {
		return api.Target{}
	}
	m := refPattern.FindStringSubmatch(c.args[0])
	if m == nil {
		return api.Target{}
	}
	t := api.Target{Project: strings.ToLower(m[1]), Ref: m[2]}
	if t.Ref == "" {
		t.Ref = "general"
	}
	if t.Project == "" {
		t.Project = c.project()
	}
	c.args = c.args[1:]
	return t
}

func (c *call) project() string { return projectOf(c.dir, c.cfg.Machine) }

// text takes the one remaining argument, or stdin.
func (c *call) text() (string, error) {
	switch {
	case len(c.args) > 1:
		return "", fmt.Errorf("expected one text argument but got %d. Put the text in quotes, or use a heredoc", len(c.args))
	case len(c.args) == 1 && c.args[0] != "-":
		return c.args[0], nil
	}
	if f, ok := c.stdin.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			return "", errors.New("the text is missing")
		}
	}
	b, err := io.ReadAll(io.LimitReader(c.stdin, 1<<20))
	if err == nil && strings.TrimSpace(string(b)) == "" {
		err = errors.New("the text is missing")
	}
	return strings.TrimSpace(string(b)), err
}

func (c *call) none() error {
	if len(c.args) > 0 {
		return fmt.Errorf("unexpected argument %q, see `cchat help`", c.args[0])
	}
	return nil
}

func (c *call) server(path string, req, resp any) error {
	ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
	defer cancel()
	return c.client.Call(ctx, path, req, resp)
}

func (c *call) say(format string, a ...any) { fmt.Fprintf(c.out, format+"\n", a...) }

func names(list string) (out []string) {
	for _, s := range strings.Split(list, ",") {
		if s = strings.TrimPrefix(strings.TrimSpace(s), "@"); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func join(c *call) error {
	t := c.target()
	if t.Ref == "" {
		return errors.New("which work item? `cchat join 12`, or `cchat join general` for a project without issues. `cchat list` shows active ones")
	}
	if err := c.none(); err != nil {
		return err
	}
	return c.join(t, nil)
}

func (c *call) join(t api.Target, issue *api.Issue) error {
	if t.Ref != "general" && issue == nil {
		if !onGitHub(t.Project) {
			return fmt.Errorf("%s has no GitHub issues. Use `cchat join general`", t.Project)
		}
		i, err := fetchIssue(t.Project, t.Ref)
		if err != nil {
			return fmt.Errorf("can't read issue %s: %w", t, err)
		}
		issue = &i
	}
	var v api.View
	if err := c.server("/v1/join", api.JoinReq{Caller: c.caller, Target: t, Place: c.place(), Issue: issue}, &v); err != nil {
		return err
	}
	c.say("%s\n\n---\n\n%s", introduction(api.Me{Name: v.You, Threads: []api.Thread{v.Thread}}), renderView(v, time.Now()))
	if issue != nil && strings.EqualFold(issue.State, "closed") {
		c.say("Note: this issue is closed on GitHub.")
	}
	return nil
}

func newIssue(c *call) error {
	if len(c.args) != 1 {
		return errors.New("usage: cchat new \"title\" [--body \"...\"] [--label a,b]")
	}
	p := c.project()
	if !onGitHub(p) {
		return fmt.Errorf("%s is not on GitHub. Use `cchat join general`", p)
	}
	own, err := ownRepo(p)
	if err != nil {
		return err
	}
	if !own {
		return fmt.Errorf("%s belongs to someone else, so the user has to agree first. Ask them, then use `gh issue create` and `cchat join`", p)
	}
	args := []string{"issue", "create", "-R", p, "--title", c.args[0], "--body", c.flags["body"]}
	if l := c.flags["label"]; l != "" {
		args = append(args, "--label", l)
	}
	url, err := run("", 20*time.Second, "gh", args...)
	if err != nil {
		return err
	}
	number := url[strings.LastIndex(url, "/")+1:]
	n, err := strconv.Atoi(number)
	if err != nil {
		return fmt.Errorf("gh answered %q", url)
	}
	c.say("Created %s\n", url)
	return c.join(api.Target{Project: p, Ref: number}, &api.Issue{Number: n, Title: c.args[0], State: "open", URL: url})
}

func show(c *call) error {
	t := c.target()
	if err := c.none(); err != nil {
		return err
	}
	if t.Ref == "" && c.caller.Session == "" {
		return errors.New("which work item? `cchat list` shows active ones")
	}
	r := api.ShowReq{Caller: c.caller, Target: t}
	if _, all := c.flags["all"]; all {
		r.Limit = -1
	}
	var v api.View
	if err := c.server("/v1/show", r, &v); err != nil {
		return err
	}
	io.WriteString(c.out, renderView(v, time.Now()))
	return nil
}

func (c *call) scope() api.ListReq {
	if _, all := c.flags["all-projects"]; all {
		return api.ListReq{}
	}
	return api.ListReq{Project: c.project()}
}

func list(c *call) error {
	r := c.scope()
	var ts []api.Thread
	if err := c.server("/v1/list", r, &ts); err != nil {
		return err
	}
	if len(ts) > 0 && onGitHub(r.Project) {
		if open, err := openIssues(r.Project); err == nil && c.server("/v1/sync", api.SyncReq{Project: r.Project, Open: open}, &api.Empty{}) == nil {
			ts = nil
			if err := c.server("/v1/list", r, &ts); err != nil {
				return err
			}
		}
	}
	if len(ts) == 0 {
		c.say("No active work items. `--all-projects` looks beyond this project.")
	}
	for _, t := range ts {
		c.say("%s", renderThread(t, time.Now()))
	}
	return nil
}

func who(c *call) error {
	var as []api.Agent
	if err := c.server("/v1/who", c.scope(), &as); err != nil {
		return err
	}
	if len(as) == 0 {
		c.say("No open sessions. `--all-projects` looks beyond this project.")
	}
	for _, a := range as {
		c.say("%s (%s)", renderAgent(a, time.Now()), a.Project)
	}
	return nil
}

func whoami(c *call) error {
	var me api.Me
	if err := c.server("/v1/me", c.caller, &me); err != nil {
		return err
	}
	if me.Name == "" {
		c.say("You have not joined a work item, so you have no name yet.")
		return nil
	}
	c.say("@%s", me.Name)
	for _, t := range me.Threads {
		c.say("%s", renderThread(t, time.Now()))
	}
	return nil
}

func (c *call) simple(path string, out any) error {
	t := c.target()
	if err := c.none(); err != nil {
		return err
	}
	return c.server(path, api.TextReq{Caller: c.caller, Target: t, Place: c.place()}, out)
}

func leave(c *call) error {
	var t api.Target
	if err := c.simple("/v1/leave", &t); err != nil {
		return err
	}
	c.say("Left %s.", t)
	return nil
}

func claim(c *call) error {
	if id, ok := c.taskID(); ok {
		return claimTask(c, id)
	}
	if c.flags["files"] != "" {
		return errors.New("--files is for tasks: cchat claim T3 --files a,b. For the whole work item, use cchat status --files")
	}
	var t api.ClaimResp
	if err := c.simple("/v1/claim", &t); err != nil {
		return err
	}
	c.warn(t.Warnings)
	c.say("%s is yours until you release it, hand it off or close this session.", t.Target)
	return nil
}

func release(c *call) error {
	if id, ok := c.taskID(); ok {
		return releaseTask(c, id)
	}
	var t api.Target
	if err := c.simple("/v1/release", &t); err != nil {
		return err
	}
	c.say("Released %s.", t)
	return nil
}

func status(c *call) error {
	p := c.place()
	r := api.StatusReq{Caller: c.caller, Target: c.target(), Place: p, State: c.flags["state"], Files: c.files(p)}
	if r.State == "" {
		r.State = "working"
	}
	var err error
	if r.Text, err = c.text(); err != nil {
		return err
	}
	var resp api.StatusResp
	if err := c.server("/v1/status", r, &resp); err != nil {
		return err
	}
	if resp.Queued {
		c.say("The server can't be reached. Queued, it will be sent later.")
		return nil
	}
	c.say("Status on %s updated.", resp.Target)
	c.warn(resp.Warnings)
	return nil
}

func summary(c *call) error {
	r := api.TextReq{Caller: c.caller, Target: c.target()}
	var err error
	if r.Text, err = c.text(); err != nil {
		return err
	}
	var t api.Target
	if err := c.server("/v1/summary", r, &t); err != nil {
		return err
	}
	c.say("Summary of %s replaced.", t)
	return nil
}

func (c *call) send(r api.PostReq) (resp api.PostResp, err error) {
	r.Caller, r.ClientID = c.caller, rand.Text()
	if err := c.server("/v1/post", r, &resp); err != nil {
		return resp, err
	}
	if resp.Queued {
		c.say("The server can't be reached. Queued, it will be sent later.")
		return resp, nil
	}
	c.say("Posted [%d] %s to %s.", resp.ID, r.Type, resp.Thread)
	for _, x := range resp.Recipients {
		c.say("  @%s: %s", x.Name, x.How)
	}
	for _, n := range resp.Unknown {
		c.say("  Note: no agent is named @%s.", n)
	}
	for _, n := range resp.Notes {
		c.say("  Note: %s", n)
	}
	if r.Type == "question" && len(resp.Recipients) == 0 {
		c.say("  Nobody is notified, because no one was named and nobody holds the claim. It is listed as an open question.")
	}
	return resp, nil
}

func post(c *call) error {
	r := api.PostReq{Target: c.target(), Type: c.flags["type"], To: names(c.flags["to"])}
	if w := names(c.flags["wake"]); len(w) > 0 {
		if len(r.To) > 0 {
			return errors.New("use either --to or --wake")
		}
		r.To, r.Wake = w, true
	}
	switch r.Type {
	case "":
		r.Type = "note"
	case "note", "decision", "blocker":
	case "question":
		return errors.New("use `cchat ask`")
	case "handoff":
		return errors.New("use `cchat handoff`")
	default:
		return fmt.Errorf("--type must be note, decision or blocker, not %q", r.Type)
	}
	var err error
	if r.Body, err = c.text(); err != nil {
		return err
	}
	_, err = c.send(r)
	return err
}

var namePattern = regexp.MustCompile(`^@[a-z0-9/-]+$`)

func ask(c *call) error {
	r := api.PostReq{Target: c.target(), Type: "question", To: names(c.flags["to"])}
	for len(c.args) > 0 && namePattern.MatchString(c.args[0]) {
		r.To = append(r.To, c.args[0][1:])
		c.args = c.args[1:]
	}
	var patience time.Duration
	var err error
	if w := c.flags["wait"]; w != "" {
		if patience, err = time.ParseDuration(w); err != nil || patience <= 0 || patience > 9*time.Minute {
			return errors.New("--wait takes a duration up to 9m, such as 90s. Beyond 2m, raise the Bash tool's timeout too")
		}
	}
	if r.Body, err = c.text(); err != nil {
		return err
	}
	resp, err := c.send(r)
	if err != nil || patience == 0 || resp.Queued {
		return err
	}
	var got helper.EventResp
	ctx, cancel := context.WithTimeout(c.ctx, patience+5*time.Second)
	defer cancel()
	if err := c.client.Call(ctx, "/local/waitreply", helper.WaitReplyReq{Caller: c.caller, MessageID: resp.ID, WaitMS: patience.Milliseconds()}, &got); err != nil {
		return err
	}
	if len(got.Mail) == 0 {
		c.say("No answer within %s. It will reach you when it comes, so carry on.", patience)
		return nil
	}
	c.say("\n%s", renderMail(got.Mail))
	return nil
}

func (c *call) messageID() (int64, error) {
	if len(c.args) > 0 {
		if id, err := strconv.ParseInt(strings.Trim(c.args[0], "[]#"), 10, 64); err == nil {
			c.args = c.args[1:]
			return id, nil
		}
	}
	return 0, errors.New("which message? Give the number shown in [brackets]")
}

func reply(c *call) error {
	id, err := c.messageID()
	if err != nil {
		return err
	}
	r := api.PostReq{Type: "reply", ReplyTo: id}
	if r.Body, err = c.text(); err != nil {
		return err
	}
	_, err = c.send(r)
	return err
}

func resolve(c *call) error {
	id, err := c.messageID()
	if err != nil {
		return err
	}
	if err := c.none(); err != nil {
		return err
	}
	var m api.Message
	if err := c.server("/v1/resolve", api.ResolveReq{Caller: c.caller, ID: id}, &m); err != nil {
		return err
	}
	c.say("[%d] no longer counts as unanswered.", m.ID)
	return nil
}

func read(c *call) error {
	id, err := c.messageID()
	if err != nil {
		return err
	}
	var m api.Message
	if err := c.server("/v1/message", api.MessageReq{ID: id}, &m); err != nil {
		return err
	}
	c.say("%s", renderMessage(m, 1<<20, time.Now()))
	return nil
}

const handoffForm = `a handoff needs these four sections, with "none" where there is nothing to say:

cchat handoff [12] [--to @name] <<'EOF'
## Done
what is finished, and how it was checked
## Remaining
the next concrete step first
## Decisions
what was chosen and why, and what was tried and failed
## Open questions
none
EOF

Machine, branch, commit and uncommitted changes are added for you.`

var sectionPattern = regexp.MustCompile(`(?mi)^#+\s*(done|remaining|decisions|open questions)\s*:?\s*$`)

// missingSections lists required handoff sections that are absent or empty.
func missingSections(body string) (missing []string) {
	found := sectionPattern.FindAllStringSubmatchIndex(body, -1)
	for _, want := range []string{"done", "remaining", "decisions", "open questions"} {
		ok := false
		for i, m := range found {
			end := len(body)
			if i+1 < len(found) {
				end = found[i+1][0]
			}
			ok = ok || strings.EqualFold(body[m[2]:m[3]], want) && strings.TrimSpace(body[m[1]:end]) != ""
		}
		if !ok {
			missing = append(missing, want)
		}
	}
	return missing
}

func handoff(c *call) error {
	r := api.PostReq{Target: c.target(), Type: "handoff", To: names(c.flags["to"])}
	if len(r.To) > 1 {
		return errors.New("a handoff goes to one agent")
	}
	body, err := c.text()
	if err != nil {
		return errors.New(handoffForm)
	}
	if missing := missingSections(body); len(missing) > 0 {
		return fmt.Errorf("missing or empty: %s\n%s", strings.Join(missing, ", "), handoffForm)
	}
	state := codeState(c.dir, c.cfg.Machine)
	r.Body = body + "\n\n## Code state\n" + state
	resp, err := c.send(r)
	if err != nil {
		return err
	}
	if resp.Released {
		c.say("Your claim is released.")
	}
	if strings.Contains(state, "WARNING") {
		c.say("\nCode state as recorded. Agents on other machines can't see what isn't pushed:\n%s", state)
	}
	return nil
}

func publish(c *call) error {
	t := c.target()
	body, err := c.text()
	if err != nil {
		return err
	}
	if t.Ref == "" {
		var me api.Me
		if err := c.server("/v1/me", c.caller, &me); err != nil {
			return err
		}
		if len(me.Threads) == 0 {
			return errors.New("which issue? `cchat publish 12 \"text\"`")
		}
		t = me.Threads[0].Target
	}
	if t.Ref == "general" || !onGitHub(t.Project) {
		return fmt.Errorf("%s is not a GitHub issue", t)
	}
	own, err := ownRepo(t.Project)
	if err != nil {
		return err
	}
	if !own {
		return fmt.Errorf("%s belongs to someone else, so the user has to agree first. Ask them, then use `gh issue comment`", t.Project)
	}
	url, err := run("", 20*time.Second, "gh", "issue", "comment", t.Ref, "-R", t.Project, "--body", body)
	if err != nil {
		return err
	}
	c.say("Commented: %s", url)
	return nil
}

// terminal runs the user's own interface. What it sends comes from @user, so it
// refuses to start for an agent. That stops mistakes, not a determined agent: it
// runs with the user's rights. Hence agents are told that @user approves nothing.
func terminal(c *call) error {
	t := c.target()
	if err := c.none(); err != nil {
		return err
	}
	if os.Getenv("CLAUDECODE") != "" {
		return errors.New("`cchat tui` is for the user, in a terminal of their own. Agents use `cchat show` and `cchat post`")
	}
	return tui.Run(c.ctx, c.client, t)
}

func serve(args []string, stderr io.Writer) error {
	_, flags, err := parse(args, []string{"addr", "db", "token-file"}, nil)
	if err != nil {
		return err
	}
	addr, db := flags["addr"], flags["db"]
	if addr == "" || db == "" {
		return errors.New("usage: cchat serve --addr HOST:PORT --db FILE --token-file FILE")
	}
	var token string
	if f := flags["token-file"]; f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		token = strings.TrimSpace(string(b))
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if !l.Addr().(*net.TCPAddr).IP.IsLoopback() && len(token) < 20 {
		l.Close()
		return errors.New("refusing to listen beyond localhost without a --token-file of at least 20 characters")
	}
	s, err := server.Open(db, token)
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	fmt.Fprintf(stderr, "cchat server on %s\n", l.Addr())
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// helperCommand runs the helper, or inspects or stops the running one.
func helperCommand(args []string, out io.Writer) error {
	if len(args) == 0 {
		return runHelper()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var info map[string]any
	if err := helperClient().Call(ctx, "/local/info", api.Empty{}, &info); err != nil {
		return errors.New("the helper is not running")
	}
	switch args[0] {
	case "info":
		b, _ := json.MarshalIndent(info, "", "  ")
		fmt.Fprintln(out, string(b))
		return nil
	case "stop": // it starts again on the next use; do this after an upgrade
		return syscall.Kill(int(info["pid"].(float64)), syscall.SIGTERM)
	}
	return errors.New("usage: cchat helper [info|stop]")
}
