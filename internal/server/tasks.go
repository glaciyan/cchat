package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/glaciyan/cchat/internal/api"
)

type task struct {
	api.Task
	thread int64
	owner  sql.NullInt64
	until  int64
	holder *agent // nil when nobody holds it
}

const taskQuery = `SELECT k.id, k.thread, t.project, t.ref, k.text, k.files, a.name, k.owner, k.owner_until,
  coalesce(k.done, 0), coalesce(r.result, ''), k.created
  FROM tasks k JOIN threads t ON t.id = k.thread JOIN agents a ON a.id = k.author LEFT JOIN results r ON r.message = k.done `

func scanTask(r scanner) (k task, err error) {
	var files string
	err = r.Scan(&k.ID, &k.thread, &k.Thread.Project, &k.Thread.Ref, &k.Text, &files, &k.Author, &k.owner, &k.until,
		&k.Done, &k.Result, &k.Created)
	if err == nil {
		err = json.Unmarshal([]byte(files), &k.Files)
	}
	return k, err
}

func (s *Server) queryTasks(tx *sql.Tx, where string, args ...any) ([]task, error) {
	ks, err := collect(tx, scanTask, taskQuery+where, args...)
	if err != nil {
		return nil, err
	}
	type need struct {
		id   int64
		open bool
	}
	for i := range ks {
		k := &ks[i]
		if k.Done == 0 {
			if k.holder, err = s.alive(tx, k.owner, k.until); err != nil {
				return nil, err
			}
			if k.holder != nil {
				k.Owner = k.holder.name
			}
		}
		needs, err := collect(tx, func(r scanner) (n need, err error) { return n, r.Scan(&n.id, &n.open) },
			"SELECT n.needs, x.done IS NULL FROM task_needs n JOIN tasks x ON x.id = n.needs WHERE n.task = ? ORDER BY n.needs", k.ID)
		if err != nil {
			return nil, err
		}
		for _, n := range needs {
			k.After = append(k.After, n.id)
			if n.open {
				k.Waits = append(k.Waits, n.id)
			}
		}
	}
	return ks, nil
}

func (s *Server) task(tx *sql.Tx, id int64) (task, error) {
	ks, err := s.queryTasks(tx, "WHERE k.id = ?", id)
	if err != nil {
		return task{}, err
	}
	if len(ks) == 0 {
		return task{}, api.Errorf(404, "there is no task T%d. `cchat tasks` lists them", id)
	}
	return ks[0], nil
}

func (s *Server) addTask(tx *sql.Tx, r api.AddTaskReq) (t api.Task, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, r.Target)
	if err != nil {
		return t, err
	}
	if strings.TrimSpace(r.Text) == "" || len(r.Text) > maxBody {
		return t, api.Errorf(400, "a task needs 1 to %d characters", maxBody)
	}
	files, _ := json.Marshal(r.Files)
	now := s.now().Unix()
	res, err := tx.Exec("INSERT INTO tasks(thread, author, text, files, created) VALUES(?,?,?,?,?)", th.id, self.id, r.Text, string(files), now)
	if err != nil {
		return t, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return t, err
	}
	for _, n := range r.After { // only tasks that exist already, so there are no cycles
		k, err := s.task(tx, n)
		if err != nil {
			return t, err
		}
		if k.thread != th.id || n == id {
			return t, api.Errorf(400, "T%d is not another task of %s", n, th.Target)
		}
		if _, err := tx.Exec("INSERT INTO task_needs(task, needs) VALUES(?,?) ON CONFLICT DO NOTHING", id, n); err != nil {
			return t, err
		}
	}
	if _, err := tx.Exec("UPDATE threads SET updated = ? WHERE id = ?", now, th.id); err != nil {
		return t, err
	}
	k, err := s.task(tx, id)
	return k.Task, err
}

func (s *Server) tasks(tx *sql.Tx, r api.TasksReq) (out api.Tasks, err error) {
	th, err := s.reading(tx, r.Caller, r.Target)
	if err != nil {
		return out, err
	}
	out.Thread = th.Target
	ks, err := s.queryTasks(tx, "WHERE k.thread = ? ORDER BY k.id", th.id)
	for _, k := range ks {
		out.Tasks = append(out.Tasks, k.Task)
	}
	return out, err
}

// reading resolves a target for commands that work without having joined it.
func (s *Server) reading(tx *sql.Tx, c api.Caller, t api.Target) (th thread, err error) {
	if t.Ref != "" {
		return s.findThread(tx, t)
	}
	_, main, err := caller(tx, c)
	if err != nil {
		return th, err
	}
	return s.joined(tx, main, t)
}

func (s *Server) log(tx *sql.Tx, r api.LogReq) (l api.Log, err error) {
	th, err := s.reading(tx, r.Caller, r.Target)
	if err != nil {
		return l, err
	}
	return tried(tx, &th, r.Limit)
}

// tried returns the last results of a thread, oldest first.
func tried(tx *sql.Tx, th *thread, limit int) (l api.Log, err error) {
	l.Thread = th.Target
	if err := tx.QueryRow("SELECT count(*) FROM results r JOIN messages m ON m.id = r.message WHERE m.thread = ?", th.id).Scan(&l.Total); err != nil {
		return l, err
	}
	if limit <= 0 {
		limit = -1
	}
	l.Entries, err = collect(tx, scanMessage, messageQuery+"WHERE m.thread = ? AND r.message IS NOT NULL ORDER BY m.id DESC LIMIT ?", th.id, limit)
	slices.Reverse(l.Entries)
	return l, err
}

// showTask returns a task with everything logged for it.
func (s *Server) showTask(tx *sql.Tx, r api.TaskReq) (out api.TaskResp, err error) {
	k, err := s.task(tx, r.ID)
	if err != nil {
		return out, err
	}
	out.Task = k.Task
	out.Log.Thread = k.Thread
	out.Log.Entries, err = collect(tx, scanMessage, messageQuery+"WHERE r.task = ? ORDER BY m.id", k.ID)
	out.Log.Total = len(out.Log.Entries)
	return out, err
}

const logOnClaim = 40

// claimTask makes the caller the only owner. The answer carries the log, so that
// nobody starts on something that was already tried.
func (s *Server) claimTask(tx *sql.Tx, r api.TaskReq) (out api.TaskResp, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return out, err
	}
	k, err := s.task(tx, r.ID)
	if err != nil {
		return out, err
	}
	th, err := s.joined(tx, main, k.Thread)
	if err != nil {
		return out, err
	}
	if k.Done != 0 {
		return out, api.Errorf(409, "T%d is finished already: `cchat task T%d`", k.ID, k.ID)
	}
	if k.holder != nil && k.holder.id != self.id {
		free, err := s.free(tx, &th)
		if err != nil {
			return out, err
		}
		return out, api.Errorf(409, "@%s holds T%d. %s", k.Owner, k.ID, freeText(free))
	}
	if err := setPlace(tx, self, r.Place); err != nil {
		return out, err
	}
	before, err := s.overlaps(tx, &th, self)
	if err != nil {
		return out, err
	}
	if r.Files != nil {
		k.Files = r.Files
	}
	files, _ := json.Marshal(k.Files)
	now := s.now()
	if _, err := tx.Exec("UPDATE tasks SET owner = ?, owner_until = ?, files = ? WHERE id = ?", self.id, now.Add(lease).Unix(), string(files), k.ID); err != nil {
		return out, err
	}
	if _, err := tx.Exec("UPDATE threads SET updated = ? WHERE id = ?", now.Unix(), th.id); err != nil {
		return out, err
	}
	if out.Warnings, err = s.sameCheckout(tx, &th, self); err != nil {
		return out, err
	}
	more, err := s.warnOverlaps(tx, &th, self, before)
	if err != nil {
		return out, err
	}
	out.Warnings = append(out.Warnings, more...)
	if k, err = s.task(tx, k.ID); err != nil {
		return out, err
	}
	out.Task = k.Task
	out.Log, err = tried(tx, &th, logOnClaim)
	return out, err
}

func (s *Server) releaseTask(tx *sql.Tx, r api.TaskReq) (t api.Task, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	k, err := s.task(tx, r.ID)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, k.Thread)
	if err != nil {
		return t, err
	}
	if k.holder == nil || k.holder.session != self.session {
		return t, api.Errorf(409, "you do not hold T%d", k.ID)
	}
	if _, err := tx.Exec("UPDATE tasks SET owner = NULL WHERE id = ?", k.ID); err != nil {
		return t, err
	}
	if err := s.tellCoordinator(tx, &th, self, fmt.Sprintf("T%d is free again, I released it: %s", k.ID, title(k.Text))); err != nil {
		return t, err
	}
	k, err = s.task(tx, k.ID)
	return k.Task, err
}

// finish decides whether a result finishes its task and who hears of it. A result
// that can't finish the task is still logged: what was learned must not get lost.
func (s *Server) finish(tx *sql.Tx, th *thread, k task, self agent, out *api.PostResp, add func(agent, bool)) error {
	switch {
	case k.Done != 0:
		out.Notes = append(out.Notes, fmt.Sprintf("T%d was finished before. Your result is in the log.", k.ID))
		return nil
	case k.holder != nil && k.holder.session != self.session:
		out.Notes = append(out.Notes, fmt.Sprintf("@%s holds T%d, so it stays open. Your result is in the log.", k.Owner, k.ID))
		return nil
	}
	out.Finished = true
	open, err := s.queryTasks(tx, "WHERE k.thread = ? AND k.done IS NULL AND k.id <> ? ORDER BY k.id", th.id, k.ID)
	if err != nil {
		return err
	}
	freed := false
	for _, o := range open {
		waited := slices.Contains(o.Waits, k.ID)
		o.Waits = slices.DeleteFunc(o.Waits, func(id int64) bool { return id == k.ID })
		if waited && o.holder != nil {
			add(*o.holder, len(o.Waits) == 0)
		}
		if o.Ready() {
			freed = freed || waited
			out.Ready = append(out.Ready, o.Task)
		}
	}
	h, err := s.holder(tx, th)
	if err != nil {
		return err
	}
	if h != nil { // woken when there is something to hand out or to bring together
		add(*h, freed || len(open) == 0)
	}
	if len(open) == 0 {
		out.Notes = append(out.Notes, "That was the last open task.")
	}
	return nil
}

func (s *Server) free(tx *sql.Tx, th *thread) (out []api.Task, err error) {
	ks, err := s.queryTasks(tx, "WHERE k.thread = ? AND k.done IS NULL ORDER BY k.id", th.id)
	for _, k := range ks {
		if k.Ready() {
			out = append(out, k.Task)
		}
	}
	return out, err
}

func freeText(free []api.Task) string {
	if len(free) == 0 {
		return "No other task is free"
	}
	var ids []string
	for _, k := range free[:min(len(free), 10)] {
		ids = append(ids, fmt.Sprintf("T%d", k.ID))
	}
	return "Free: " + strings.Join(ids, ", ")
}

func title(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	return first
}

// tell stores a note from self and puts it in the agents' mail.
func (s *Server) tell(tx *sql.Tx, th *thread, self agent, body string, wake bool, to ...agent) error {
	res, err := tx.Exec("INSERT INTO messages(thread, author, type, body, created) VALUES(?,?,'note',?,?)", th.id, self.id, "(automatic) "+body, s.now().Unix())
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for _, a := range to {
		if _, err := s.deliver(tx, id, a, wake); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) tellCoordinator(tx *sql.Tx, th *thread, self agent, body string) error {
	h, err := s.holder(tx, th)
	if err != nil || h == nil || h.session == self.session {
		return err
	}
	return s.tell(tx, th, self, body, true, *h)
}

// tellOfClosing tells coordinators which tasks a closing session leaves behind.
func (s *Server) tellOfClosing(tx *sql.Tx, session string) error {
	_, main, err := caller(tx, api.Caller{Session: session})
	if errors.Is(err, errNotJoined) || err == nil && main.state == api.Closed {
		return nil // reported before
	}
	if err != nil {
		return err
	}
	ks, err := s.queryTasks(tx, "WHERE k.done IS NULL AND k.owner IN (SELECT id FROM agents WHERE session = ?) ORDER BY k.id", session)
	if err != nil {
		return err
	}
	left := map[api.Target][]string{}
	for _, k := range ks {
		if k.holder != nil {
			left[k.Thread] = append(left[k.Thread], fmt.Sprintf("T%d (%s)", k.ID, title(k.Text)))
		}
	}
	for t, names := range left {
		th, err := s.findThread(tx, t)
		if err != nil {
			return err
		}
		if err := s.tellCoordinator(tx, &th, main, "My session closed with unfinished tasks, which are free again: "+strings.Join(names, ", ")); err != nil {
			return err
		}
	}
	return nil
}

func setPlace(tx *sql.Tx, a agent, p api.Place) error {
	if p.Dir == "" {
		return nil
	}
	_, err := tx.Exec("INSERT INTO places(agent, branch, dir) VALUES(?,?,?) ON CONFLICT(agent) DO UPDATE SET branch = excluded.branch, dir = excluded.dir",
		a.id, p.Branch, p.Dir)
	return err
}

func placeOf(tx *sql.Tx, id int64) (p api.Place, err error) {
	err = tx.QueryRow("SELECT branch, dir FROM places WHERE agent = ?", id).Scan(&p.Branch, &p.Dir)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return p, err
}

// sameCheckout warns when another agent on the thread works in the same
// directory. Subagents normally share their session's, so one counts only when
// it holds a task of its own.
func (s *Server) sameCheckout(tx *sql.Tx, th *thread, self agent) (out []string, err error) {
	p, err := placeOf(tx, self.id)
	if err != nil || p.Dir == "" {
		return nil, err
	}
	others, err := queryAgents(tx, `JOIN places p ON p.agent = a.id WHERE a.id <> ?1 AND a.state <> 'closed' AND a.machine = ?2 AND p.dir = ?3
		AND (a.session <> ?4 AND a.session IN (SELECT x.session FROM members m JOIN agents x ON x.id = m.agent WHERE m.thread = ?5)
			OR EXISTS (SELECT 1 FROM tasks k WHERE k.thread = ?5 AND k.owner = a.id AND k.done IS NULL AND k.owner_until > ?6)) ORDER BY a.name`,
		self.id, self.machine, p.Dir, self.session, th.id, s.now().Unix())
	for _, a := range others {
		out = append(out, fmt.Sprintf("@%s is in this same checkout (%s). Before changing files, make a git worktree and branch of your own, then claim again with --dir WORKTREE", a.name, p.Dir))
	}
	return out, err
}

type overlap struct {
	who   agent
	files []string // as self lists them
}

// overlaps finds files that both self and another active agent have listed, in a
// task they hold or in their status.
func (s *Server) overlaps(tx *sql.Tx, th *thread, self agent) (map[int64]overlap, error) {
	type listing struct {
		agent
		files []string
	}
	ls, err := collect(tx, func(r scanner) (l listing, err error) {
		var files string
		a := &l.agent
		if err = r.Scan(&a.id, &a.name, &a.session, &a.agentID, &a.machine, &a.project, &a.state, &a.active, &files); err == nil {
			err = json.Unmarshal([]byte(files), &l.files)
		}
		return l, err
	}, "SELECT "+agentCols+`, f.files FROM agents a JOIN (
		SELECT owner AS agent, files FROM tasks WHERE thread = ?1 AND done IS NULL AND owner_until > ?2
		UNION ALL SELECT agent, files FROM statuses WHERE thread = ?1 AND state <> 'done' AND updated > ?3) f ON f.agent = a.id
		WHERE a.state <> 'closed' ORDER BY a.id`, th.id, s.now().Unix(), s.now().Add(-lease).Unix())
	if err != nil {
		return nil, err
	}
	var mine []string
	for _, l := range ls {
		if l.id == self.id {
			for _, f := range l.files {
				mine = append(mine, path.Clean(f)) // one spelling, so nobody is warned twice
			}
		}
	}
	out := map[int64]overlap{}
	for _, l := range ls {
		// A session and its own subagents are expected to list the same files.
		if l.id == self.id || l.session == self.session && (l.agentID == "" || self.agentID == "") {
			continue
		}
		o := overlap{who: l.agent, files: out[l.id].files}
		for _, f := range mine {
			if !slices.Contains(o.files, f) && slices.ContainsFunc(l.files, func(g string) bool { return clash(f, g) }) {
				o.files = append(o.files, f)
			}
		}
		if len(o.files) > 0 {
			out[l.id] = o
		}
	}
	return out, nil
}

// clash reports whether two listed paths can mean the same file: equal, one
// inside the other, or matched by a pattern.
func clash(a, b string) bool {
	a, b = path.Clean(a), path.Clean(b)
	in := func(dir, f string) bool { return dir == "." || strings.HasPrefix(f, dir+"/") }
	match := func(p, f string) bool { ok, _ := path.Match(p, f); return ok }
	return a == b || in(a, b) || in(b, a) || match(a, b) || match(b, a)
}

// warnOverlaps tells both sides about overlaps that were not there before.
func (s *Server) warnOverlaps(tx *sql.Tx, th *thread, self agent, before map[int64]overlap) (out []string, err error) {
	after, err := s.overlaps(tx, th, self)
	if err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(mapKeys(after)) {
		o := after[id]
		fresh := slices.DeleteFunc(o.files, func(f string) bool { return slices.Contains(before[id].files, f) })
		if len(fresh) == 0 {
			continue
		}
		files := strings.Join(fresh, ", ")
		out = append(out, fmt.Sprintf("@%s also works on %s. They are told too", o.who.name, files))
		if err := s.tell(tx, th, self, "I work on files that you also listed: "+files, false, o.who); err != nil {
			return nil, err
		}
	}
	return out, nil
}
