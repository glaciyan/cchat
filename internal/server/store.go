package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

type agent struct {
	id                                     int64
	name, session, agentID, machine, state string
	project                                string
	active                                 int64
}

const agentCols = "a.id, a.name, a.session, a.agent_id, a.machine, a.project, a.state, a.active"

type scanner interface{ Scan(...any) error }

func scanAgent(r scanner) (a agent, err error) {
	err = r.Scan(&a.id, &a.name, &a.session, &a.agentID, &a.machine, &a.project, &a.state, &a.active)
	return a, err
}

func queryAgents(tx *sql.Tx, where string, args ...any) ([]agent, error) {
	return collect(tx, scanAgent, "SELECT "+agentCols+" FROM agents a "+where, args...)
}

func collect[T any](tx *sql.Tx, scan func(scanner) (T, error), q string, args ...any) ([]T, error) {
	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

var errNotJoined = api.Errorf(403, "you have not joined a work item. Run `cchat join <issue>` first (only for larger work)")

// caller resolves the calling agent and the session's main agent, which owns
// memberships and claims.
func caller(tx *sql.Tx, c api.Caller) (self, main agent, err error) {
	main, err = scanAgent(tx.QueryRow("SELECT "+agentCols+" FROM agents a WHERE session = ? AND agent_id = ''", c.Session))
	if errors.Is(err, sql.ErrNoRows) || c.Session == "" {
		return self, main, errNotJoined
	}
	if err != nil || c.AgentID == "" {
		return main, main, err
	}
	self, err = scanAgent(tx.QueryRow("SELECT "+agentCols+" FROM agents a WHERE session = ? AND agent_id = ?", c.Session, c.AgentID))
	if errors.Is(err, sql.ErrNoRows) {
		// Started before its session joined: give it a name now.
		self, err = addSub(tx, main, c.AgentID, "agent", main.active)
	}
	return self, main, err
}

type thread struct {
	id int64
	api.Thread
	claim, handoff, reserved sql.NullInt64
	claimUntil, reservedTill int64
}

const threadQuery = `SELECT t.id, t.project, t.ref, t.title, t.issue_state, t.url, t.summary, t.claim, t.claim_until,
  t.handoff, t.reserved, t.reserved_until, t.updated,
  (SELECT count(*) FROM members m JOIN agents a ON a.id = m.agent WHERE m.thread = t.id AND a.state <> 'closed') FROM threads t `

func scanThread(r scanner) (t thread, err error) {
	err = r.Scan(&t.id, &t.Project, &t.Ref, &t.Title, &t.IssueState, &t.URL, &t.Summary, &t.claim, &t.claimUntil,
		&t.handoff, &t.reserved, &t.reservedTill, &t.Updated, &t.Active)
	return t, err
}

// fill resolves claim and reservation to names, dropping expired ones.
func (s *Server) fill(tx *sql.Tx, t *thread) error {
	holder, err := s.holder(tx, t)
	if err != nil {
		return err
	}
	if holder != nil {
		t.Claim = holder.name
	}
	if t.reserved.Valid && t.reservedTill > s.now().Unix() {
		return tx.QueryRow("SELECT name FROM agents WHERE id = ?", t.reserved).Scan(&t.ReservedFor)
	}
	return nil
}

// holder returns who holds the claim, or nil if it is free, expired or its session is closed.
func (s *Server) holder(tx *sql.Tx, t *thread) (*agent, error) {
	return s.alive(tx, t.claim, t.claimUntil)
}

// alive returns the agent whose claim is still good, or nil.
func (s *Server) alive(tx *sql.Tx, id sql.NullInt64, until int64) (*agent, error) {
	if !id.Valid || until <= s.now().Unix() {
		return nil, nil
	}
	a, err := scanAgent(tx.QueryRow("SELECT "+agentCols+" FROM agents a WHERE id = ?", id))
	if err != nil || a.state == api.Closed {
		return nil, err
	}
	return &a, nil
}

func (s *Server) findThread(tx *sql.Tx, t api.Target) (thread, error) {
	th, err := scanThread(tx.QueryRow(threadQuery+"WHERE project = ? AND ref = ?", t.Project, t.Ref))
	if errors.Is(err, sql.ErrNoRows) {
		return th, api.Errorf(404, "nobody has joined %s yet. `cchat list` shows active work", t)
	}
	if err != nil {
		return th, err
	}
	return th, s.fill(tx, &th)
}

// joined resolves a target to a thread the session is a member of.
func (s *Server) joined(tx *sql.Tx, main agent, t api.Target) (thread, error) {
	if t.Ref == "" {
		th, err := scanThread(tx.QueryRow(threadQuery+"JOIN members m ON m.thread = t.id WHERE m.agent = ? ORDER BY m.seq DESC LIMIT 1", main.id))
		if errors.Is(err, sql.ErrNoRows) {
			return th, errNotJoined
		}
		if err != nil {
			return th, err
		}
		return th, s.fill(tx, &th)
	}
	th, err := s.findThread(tx, t)
	if err != nil || main.session == api.User {
		return th, err
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM members WHERE thread = ? AND agent = ?", th.id, main.id).Scan(&n); err != nil {
		return th, err
	}
	if n == 0 {
		return th, api.Errorf(403, "you have not joined %s. Run `cchat join %s` first", t, t.Ref)
	}
	return th, nil
}

var animals = strings.Fields(`otter heron lynx badger falcon marten ibex raven beaver osprey stoat bison gecko puffin
 marmot egret jackal wombat tapir magpie ocelot walrus condor ferret kestrel moose newt quokka rook seal toad
 urchin viper wren yak zebra alpaca bobcat cormorant dingo ermine finch gibbon hare iguana jay koala lemur mole
 narwhal oriole panda quail robin shrew tern vole weasel civet dove`)

func freeName(tx *sql.Tx, base string) (string, error) {
	for n := 1; ; n++ {
		name := base
		if n > 1 || strings.Contains(base, "/") {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		var used int
		if err := tx.QueryRow("SELECT count(*) FROM agents WHERE name = ?", name).Scan(&used); err != nil {
			return "", err
		}
		if used == 0 {
			return name, nil
		}
	}
}

func addAgent(tx *sql.Tx, a agent, base string) (agent, error) {
	name, err := freeName(tx, base)
	if err != nil {
		return a, err
	}
	a.name = name
	r, err := tx.Exec("INSERT INTO agents(name, session, agent_id, machine, project, state, active) VALUES(?,?,?,?,?,?,?)",
		a.name, a.session, a.agentID, a.machine, a.project, a.state, a.active)
	if err != nil {
		return a, err
	}
	a.id, err = r.LastInsertId()
	return a, err
}

var notName = regexp.MustCompile(`[^a-z0-9]+`)

func addSub(tx *sql.Tx, main agent, id, kind string, now int64) (agent, error) {
	kind = kind[strings.LastIndex(kind, ":")+1:] // plugin agents are "plugin:name"
	kind = strings.Trim(notName.ReplaceAllString(strings.ToLower(kind), "-"), "-")
	if kind == "" {
		kind = "agent"
	}
	a := main
	a.agentID, a.state, a.active = id, api.Working, now
	return addAgent(tx, a, main.name+"/"+kind)
}

func (s *Server) join(tx *sql.Tx, r api.JoinReq) (v api.View, err error) {
	if r.Session == "" || r.Project == "" || r.Ref == "" {
		return v, api.Errorf(400, "join needs a session, a project and a work item")
	}
	now := s.now().Unix()
	_, main, err := caller(tx, api.Caller{Session: r.Session})
	if errors.Is(err, errNotJoined) {
		// Prefer a name nobody ever had, so history stays readable.
		used, err := queryAgents(tx, "WHERE agent_id = ''")
		if err != nil {
			return v, err
		}
		free := slices.DeleteFunc(slices.Clone(animals), func(n string) bool {
			return slices.ContainsFunc(used, func(a agent) bool { return a.name == n })
		})
		if len(free) == 0 {
			free = animals
		}
		main, err = addAgent(tx, agent{session: r.Session, machine: r.Machine, project: r.Project, state: api.Working, active: now}, free[rand.IntN(len(free))])
		if err != nil {
			return v, err
		}
	} else if err != nil {
		return v, err
	} else if _, err := tx.Exec("UPDATE agents SET state = ?, active = ?, machine = ? WHERE id = ?", api.Working, now, r.Machine, main.id); err != nil {
		return v, err
	}
	issue := api.Issue{}
	if r.Issue != nil {
		issue = *r.Issue
	}
	if _, err := tx.Exec(`INSERT INTO threads(project, ref, title, issue_state, url, updated) VALUES(?,?,?,?,?,?)
		ON CONFLICT(project, ref) DO UPDATE SET updated = excluded.updated,
		title = CASE WHEN excluded.title = '' THEN title ELSE excluded.title END,
		issue_state = CASE WHEN excluded.issue_state = '' THEN issue_state ELSE excluded.issue_state END,
		url = CASE WHEN excluded.url = '' THEN url ELSE excluded.url END`,
		r.Project, r.Ref, issue.Title, strings.ToLower(issue.State), issue.URL, now); err != nil {
		return v, err
	}
	th, err := s.findThread(tx, r.Target)
	if err != nil {
		return v, err
	}
	// Re-joining moves the thread to the top, making it the default again.
	if _, err := tx.Exec("DELETE FROM members WHERE thread = ? AND agent = ?", th.id, main.id); err != nil {
		return v, err
	}
	if _, err := tx.Exec("INSERT INTO members(thread, agent) VALUES(?,?)", th.id, main.id); err != nil {
		return v, err
	}
	if err := setPlace(tx, main, r.Place); err != nil {
		return v, err
	}
	return s.show(tx, api.ShowReq{Caller: r.Caller, Target: r.Target})
}

func (s *Server) leave(tx *sql.Tx, r api.TextReq) (t api.Target, err error) {
	_, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, r.Target)
	if err != nil {
		return t, err
	}
	if _, err := tx.Exec("DELETE FROM members WHERE thread = ? AND agent = ?", th.id, main.id); err != nil {
		return t, err
	}
	if _, err := tx.Exec("UPDATE tasks SET owner = NULL WHERE thread = ? AND done IS NULL AND owner IN (SELECT id FROM agents WHERE session = ?)",
		th.id, main.session); err != nil {
		return t, err
	}
	_, err = tx.Exec("UPDATE threads SET claim = NULL WHERE id = ? AND claim = ?", th.id, main.id)
	return th.Target, err
}

func (s *Server) me(tx *sql.Tx, r api.Caller) (m api.Me, err error) {
	self, main, err := caller(tx, r)
	if errors.Is(err, errNotJoined) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	m.Name = self.name
	m.Threads, err = s.threads(tx, "JOIN members m ON m.thread = t.id WHERE m.agent = ? ORDER BY m.seq DESC", main.id)
	return m, err
}

func (s *Server) threads(tx *sql.Tx, where string, args ...any) ([]api.Thread, error) {
	found, err := collect(tx, scanThread, threadQuery+where, args...)
	if err != nil {
		return nil, err
	}
	var out []api.Thread
	for _, t := range found {
		if err := s.fill(tx, &t); err != nil {
			return nil, err
		}
		out = append(out, t.Thread)
	}
	return out, nil
}

func (s *Server) sub(tx *sql.Tx, r api.SubReq) (m api.Me, err error) {
	if r.AgentID == "" {
		return m, api.Errorf(400, "no subagent id")
	}
	_, main, err := caller(tx, api.Caller{Session: r.Session})
	if err != nil {
		return m, err
	}
	now := s.now().Unix()
	if r.Stop { // ids that never started are internal helpers: the update matches nothing
		_, err := tx.Exec("UPDATE agents SET state = ?, active = ? WHERE session = ? AND agent_id = ?", api.Closed, now, r.Session, r.AgentID)
		return m, err
	}
	res, err := tx.Exec("UPDATE agents SET state = ?, active = ? WHERE session = ? AND agent_id = ?", api.Working, now, r.Session, r.AgentID)
	if err != nil {
		return m, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := addSub(tx, main, r.AgentID, r.Type, now); err != nil {
			return m, err
		}
	}
	return s.me(tx, r.Caller)
}

var mention = regexp.MustCompile(`(?:^|[^\w@/])@([a-z][a-z0-9]*(?:[/-][a-z0-9]+)*)`)

func (s *Server) post(tx *sql.Tx, r api.PostReq) (out api.PostResp, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return out, err
	}
	if strings.TrimSpace(r.Body) == "" {
		return out, api.Errorf(400, "the message is empty")
	}
	if len(r.Body) > maxBody {
		return out, api.Errorf(400, "the message is %d bytes, the limit is %d. Put long material in a file or the issue and link it", len(r.Body), maxBody)
	}
	if r.ClientID != "" { // a retry of something that did arrive
		err := tx.QueryRow("SELECT m.id, t.project, t.ref FROM messages m JOIN threads t ON t.id = m.thread WHERE client_id = ?", r.ClientID).
			Scan(&out.ID, &out.Thread.Project, &out.Thread.Ref)
		if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}

	var th thread
	var original *api.Message
	var k task
	if r.Type == "result" {
		if !slices.Contains(api.Results, r.Result) {
			return out, api.Errorf(400, "a result must be one of %s", strings.Join(api.Results, ", "))
		}
		if r.Task != 0 {
			if k, err = s.task(tx, r.Task); err != nil {
				return out, err
			}
			r.Target = k.Thread
		}
		if th, err = s.joined(tx, main, r.Target); err != nil {
			return out, err
		}
	} else if r.Type == "reply" {
		m, err := s.message(tx, api.MessageReq{ID: r.ReplyTo})
		if err != nil {
			return out, err
		}
		original = &m
		if th, err = s.findThread(tx, m.Thread); err != nil { // answering is allowed without joining that thread
			return out, err
		}
	} else if slices.Contains([]string{"note", "question", "decision", "blocker", "handoff"}, r.Type) {
		if th, err = s.joined(tx, main, r.Target); err != nil {
			return out, err
		}
	} else {
		return out, api.Errorf(400, "unknown message type %q", r.Type)
	}
	out.Thread = th.Target

	// Who gets it, and who is woken for it.
	wake := map[int64]bool{}
	to := map[int64]agent{}
	add := func(a agent, w bool) {
		if a.id != self.id {
			to[a.id] = a
			wake[a.id] = wake[a.id] || w
		}
	}
	addNamed := func(names []string, w bool) (err error) {
		for _, n := range names {
			n = strings.TrimPrefix(n, "@")
			a, err := scanAgent(tx.QueryRow("SELECT "+agentCols+" FROM agents a WHERE name = ?", n))
			if errors.Is(err, sql.ErrNoRows) {
				out.Unknown = append(out.Unknown, n)
				continue
			}
			if err != nil {
				return err
			}
			add(a, w)
		}
		return nil
	}
	var inBody []string
	for _, m := range mention.FindAllStringSubmatch(r.Body, -1) {
		inBody = append(inBody, m[1])
	}
	fromUser := self.session == api.User
	urgent := r.Type == "question" || r.Type == "blocker" || fromUser
	if err := addNamed(r.To, urgent || r.Wake || r.Type == "handoff"); err != nil {
		return out, err
	}
	if len(out.Unknown) > 0 {
		return out, api.Errorf(404, "nothing was sent: there is no agent named @%s. `cchat who` lists them", out.Unknown[0])
	}
	if err := addNamed(inBody, urgent); err != nil {
		return out, err
	}
	if original != nil {
		if err := addNamed([]string{original.Author}, fromUser || original.Type == "question" || original.Type == "handoff"); err != nil {
			return out, err
		}
	}
	if r.Type == "question" && len(to) == 0 {
		if h, err := s.holder(tx, &th); err != nil {
			return out, err
		} else if h != nil && h.session != self.session {
			add(*h, true)
		}
	}
	if fromUser && r.Type != "reply" && len(to) == 0 {
		// To everyone here. The claim holder is woken to act on it, or all if there is none.
		h, err := s.holder(tx, &th)
		if err != nil {
			return out, err
		}
		members, err := queryAgents(tx, "JOIN members m ON m.agent = a.id WHERE m.thread = ? AND a.state <> 'closed'", th.id)
		if err != nil {
			return out, err
		}
		for _, a := range members {
			add(a, h == nil || h.id == a.id)
		}
	}
	if r.Type == "decision" || r.Type == "blocker" || r.Type == "handoff" {
		members, err := queryAgents(tx, "JOIN members m ON m.agent = a.id WHERE m.thread = ? AND a.session <> ?", th.id, self.session)
		if err != nil {
			return out, err
		}
		for _, a := range members {
			add(a, false)
		}
	}
	if r.Type == "result" && r.Finish && r.Task != 0 {
		if err := s.finish(tx, &th, k, self, &out, add); err != nil {
			return out, err
		}
	}

	now := s.now().Unix()
	replyTo := sql.NullInt64{Int64: r.ReplyTo, Valid: r.ReplyTo != 0}
	clientID := sql.NullString{String: r.ClientID, Valid: r.ClientID != ""}
	res, err := tx.Exec("INSERT INTO messages(thread, author, type, body, reply_to, client_id, created) VALUES(?,?,?,?,?,?,?)",
		th.id, self.id, r.Type, r.Body, replyTo, clientID, now)
	if err != nil {
		return out, err
	}
	if out.ID, err = res.LastInsertId(); err != nil {
		return out, err
	}
	for _, id := range slices.Sorted(mapKeys(to)) {
		how, err := s.deliver(tx, out.ID, to[id], wake[id])
		if err != nil {
			return out, err
		}
		out.Recipients = append(out.Recipients, api.Recipient{Name: to[id].name, How: how})
	}
	if r.Type == "result" {
		if _, err := tx.Exec("INSERT INTO results(message, result, task) VALUES(?,?,?)", out.ID, r.Result, sql.NullInt64{Int64: r.Task, Valid: r.Task != 0}); err != nil {
			return out, err
		}
		if out.Finished {
			if _, err := tx.Exec("UPDATE tasks SET done = ?, owner = ? WHERE id = ?", out.ID, self.id, k.ID); err != nil {
				return out, err
			}
		}
	}
	if _, err := tx.Exec("UPDATE threads SET updated = ? WHERE id = ?", now, th.id); err != nil {
		return out, err
	}
	if r.Type == "handoff" {
		out.Released = th.claim.Valid && th.claim.Int64 == main.id
		reserved := sql.NullInt64{}
		if len(r.To) > 0 {
			// Claims belong to sessions, so reserve for the recipient's main agent.
			err := tx.QueryRow("SELECT m.id FROM agents a JOIN agents m ON m.session = a.session AND m.agent_id = '' WHERE a.name = ?",
				strings.TrimPrefix(r.To[0], "@")).Scan(&reserved)
			if err != nil {
				return out, err
			}
		}
		_, err = tx.Exec(`UPDATE threads SET handoff = ?, reserved = ?, reserved_until = ?,
			claim = CASE WHEN claim = ? THEN NULL ELSE claim END WHERE id = ?`,
			out.ID, reserved, now+int64(reservation.Seconds()), main.id, th.id)
	}
	return out, err
}

// deliver puts a message in an agent's mail and says how it will arrive.
func (s *Server) deliver(tx *sql.Tx, message int64, a agent, wake bool) (string, error) {
	if a.session == api.User { // nothing fetches mail for them, they read the work item itself
		return "the user, sees it in `cchat tui`", nil
	}
	now, limited := s.now().Unix(), false
	if wake {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM deliveries d JOIN agents a ON a.id = d.agent WHERE a.session = ? AND d.wake = 1 AND d.created > ?",
			a.session, now-3600).Scan(&n); err != nil {
			return "", err
		}
		limited = n >= wakesPerHour
	}
	wake = wake && !limited
	if _, err := tx.Exec("INSERT INTO deliveries(message, agent, wake, created) VALUES(?,?,?,?)", message, a.id, wake, now); err != nil {
		return "", err
	}
	s.mailed.Add(1)
	return s.how(tx, a, wake, limited), nil
}

func mapKeys[V any](m map[int64]V) func(func(int64) bool) {
	return func(yield func(int64) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (s *Server) how(tx *sql.Tx, a agent, wake, limited bool) string {
	state := s.state(a)
	if a.agentID != "" && state == api.Closed {
		// A finished subagent's mail goes to its session.
		if m, err := scanAgent(tx.QueryRow("SELECT "+agentCols+" FROM agents a WHERE session = ? AND agent_id = ''", a.session)); err == nil {
			return "finished; goes to @" + m.name + ": " + s.how(tx, m, wake, limited)
		}
	}
	switch {
	case state == api.Closed:
		return "session closed, sees it only if resumed"
	case state == api.Offline:
		return "machine offline, sees it when it is back"
	case state == api.Working:
		return "working, sees it after the current step"
	case state == api.Unreachable:
		return "idle and can't be woken, sees it at the next turn"
	case limited:
		return "idle, wake limit reached, sees it at the next turn"
	case wake:
		return "idle, being woken"
	}
	return "idle, sees it at the next turn"
}

func (s *Server) state(a agent) string {
	if a.state != api.Closed && !s.online(a.machine) {
		return api.Offline
	}
	return a.state
}

func (s *Server) status(tx *sql.Tx, r api.StatusReq) (t api.StatusResp, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, r.Target)
	if err != nil {
		return t, err
	}
	if !slices.Contains([]string{"working", "blocked", "done"}, r.State) {
		return t, api.Errorf(400, "status state must be working, blocked or done")
	}
	if strings.TrimSpace(r.Text) == "" || len(r.Text) > 500 {
		return t, api.Errorf(400, "a status needs 1 to 500 characters. Use `cchat post` for more")
	}
	if err := setPlace(tx, self, r.Place); err != nil {
		return t, err
	}
	before, err := s.overlaps(tx, &th, self)
	if err != nil {
		return t, err
	}
	files, _ := json.Marshal(r.Files)
	now := s.now().Unix()
	if _, err = tx.Exec(`INSERT INTO statuses(thread, agent, state, text, files, updated) VALUES(?,?,?,?,?,?)
		ON CONFLICT(thread, agent) DO UPDATE SET state = excluded.state, text = excluded.text, files = excluded.files, updated = excluded.updated`,
		th.id, self.id, r.State, r.Text, string(files), now); err != nil {
		return t, err
	}
	if _, err = tx.Exec("UPDATE threads SET updated = ? WHERE id = ?", now, th.id); err != nil {
		return t, err
	}
	t.Target = th.Target
	t.Warnings, err = s.warnOverlaps(tx, &th, self, before)
	return t, err
}

func (s *Server) summary(tx *sql.Tx, r api.TextReq) (t api.Target, err error) {
	_, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, r.Target)
	if err != nil {
		return t, err
	}
	if len(r.Text) > 4000 {
		return t, api.Errorf(400, "a summary can have at most 4000 characters")
	}
	_, err = tx.Exec("UPDATE threads SET summary = ?, updated = ? WHERE id = ?", r.Text, s.now().Unix(), th.id)
	return th.Target, err
}

func (s *Server) claim(tx *sql.Tx, r api.TextReq) (t api.ClaimResp, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, r.Target)
	if err != nil {
		return t, err
	}
	if th.Claim != "" && th.Claim != main.name {
		return t, api.Errorf(409, "@%s holds %s. Ask for it: `cchat ask @%s \"...\"`", th.Claim, th.Target, th.Claim)
	}
	if th.ReservedFor != "" && th.ReservedFor != main.name {
		return t, api.Errorf(409, "%s was handed to @%s, who has until %s to claim it", th.Target, th.ReservedFor, time.Unix(th.reservedTill, 0).Format("15:04"))
	}
	now := s.now()
	if _, err := tx.Exec("UPDATE threads SET claim = ?, claim_until = ?, handoff = NULL, reserved = NULL, updated = ? WHERE id = ?",
		main.id, now.Add(lease).Unix(), now.Unix(), th.id); err != nil {
		return t, err
	}
	if err := setPlace(tx, self, r.Place); err != nil {
		return t, err
	}
	if t.Warnings, err = s.sameCheckout(tx, &th, self); err != nil {
		return t, err
	}
	th, err = s.findThread(tx, th.Target)
	t.Thread = th.Thread
	return t, err
}

func (s *Server) release(tx *sql.Tx, r api.TextReq) (t api.Target, err error) {
	_, main, err := caller(tx, r.Caller)
	if err != nil {
		return t, err
	}
	th, err := s.joined(tx, main, r.Target)
	if err != nil {
		return t, err
	}
	if th.Claim != main.name {
		return t, api.Errorf(409, "you do not hold %s", th.Target)
	}
	_, err = tx.Exec("UPDATE threads SET claim = NULL WHERE id = ?", th.id)
	return th.Target, err
}

const messageQuery = `SELECT m.id, t.project, t.ref, a.name, m.type, m.body, coalesce(m.reply_to, 0), m.created,
  coalesce(r.result, ''), coalesce(r.task, 0)
  FROM messages m JOIN threads t ON t.id = m.thread JOIN agents a ON a.id = m.author LEFT JOIN results r ON r.message = m.id `

func scanMessage(r scanner) (m api.Message, err error) {
	err = r.Scan(&m.ID, &m.Thread.Project, &m.Thread.Ref, &m.Author, &m.Type, &m.Body, &m.ReplyTo, &m.Created, &m.Result, &m.Task)
	return m, err
}

func (s *Server) message(tx *sql.Tx, r api.MessageReq) (api.Message, error) {
	m, err := scanMessage(tx.QueryRow(messageQuery+"WHERE m.id = ?", r.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return m, api.Errorf(404, "there is no message %d", r.ID)
	}
	return m, err
}

// resolve takes a question off the unanswered list without an answer.
func (s *Server) resolve(tx *sql.Tx, r api.ResolveReq) (m api.Message, err error) {
	self, main, err := caller(tx, r.Caller)
	if err != nil {
		return m, err
	}
	if m, err = s.message(tx, api.MessageReq{ID: r.ID}); err != nil {
		return m, err
	}
	if m.Type != "question" {
		return m, api.Errorf(400, "[%d] is a %s, only questions can be resolved", m.ID, m.Type)
	}
	if _, err := s.joined(tx, main, m.Thread); err != nil {
		return m, err
	}
	_, err = tx.Exec("INSERT INTO resolved(message, agent) VALUES(?,?) ON CONFLICT DO NOTHING", m.ID, self.id)
	return m, err
}

func (s *Server) show(tx *sql.Tx, r api.ShowReq) (v api.View, err error) {
	var th thread
	self, main, err := caller(tx, r.Caller)
	if err == nil {
		v.You = self.name
	} else if !errors.Is(err, errNotJoined) {
		return v, err
	}
	if r.Ref == "" {
		if v.You == "" {
			return v, errNotJoined
		}
		th, err = s.joined(tx, main, r.Target)
	} else {
		th, err = s.findThread(tx, r.Target)
	}
	if err != nil {
		return v, err
	}
	v.Thread = th.Thread
	agents, err := queryAgents(tx, `WHERE a.state <> 'closed' AND a.session IN
		(SELECT x.session FROM members m JOIN agents x ON x.id = m.agent WHERE m.thread = ?) ORDER BY a.name`, th.id)
	if err != nil {
		return v, err
	}
	for _, a := range agents {
		p := s.public(a)
		if p.Place, err = placeOf(tx, a.id); err != nil {
			return v, err
		}
		v.Agents = append(v.Agents, p)
	}
	open, err := s.queryTasks(tx, "WHERE k.thread = ? AND k.done IS NULL ORDER BY k.id", th.id)
	if err != nil {
		return v, err
	}
	for _, k := range open {
		v.Tasks = append(v.Tasks, k.Task)
	}
	if err := tx.QueryRow(`SELECT (SELECT count(*) FROM tasks WHERE thread = ?1 AND done IS NOT NULL),
		(SELECT count(*) FROM results r JOIN messages m ON m.id = r.message WHERE m.thread = ?1)`, th.id).Scan(&v.Finished, &v.Tried); err != nil {
		return v, err
	}
	type row struct {
		agent
		api.Status
	}
	rows, err := collect(tx, func(sc scanner) (x row, err error) {
		var files string
		if err = sc.Scan(&x.agent.name, &x.agent.machine, &x.agent.state, &x.agent.active, &x.Status.State, &x.Text, &files, &x.Updated); err == nil {
			err = json.Unmarshal([]byte(files), &x.Files)
		}
		return x, err
	}, `SELECT a.name, a.machine, a.state, a.active, s.state, s.text, s.files, s.updated
		FROM statuses s JOIN agents a ON a.id = s.agent WHERE s.thread = ? ORDER BY s.updated DESC LIMIT 30`, th.id)
	if err != nil {
		return v, err
	}
	for _, x := range rows {
		st := x.Status
		st.Agent = x.agent.name
		live := s.state(x.agent)
		last := max(x.active, st.Updated)
		st.Stale = st.State != "done" && (live == api.Closed || live == api.Offline || s.now().Sub(time.Unix(last, 0)) > quiet)
		v.Statuses = append(v.Statuses, st)
	}
	if th.handoff.Valid {
		m, err := s.message(tx, api.MessageReq{ID: th.handoff.Int64})
		if err != nil {
			return v, err
		}
		v.Handoff = &m
	}
	if v.Questions, err = collect(tx, scanMessage, messageQuery+`WHERE m.thread = ? AND m.type = 'question'
		AND NOT EXISTS (SELECT 1 FROM messages y WHERE y.reply_to = m.id)
		AND NOT EXISTS (SELECT 1 FROM resolved x WHERE x.message = m.id) ORDER BY m.id DESC LIMIT 5`, th.id); err != nil {
		return v, err
	}
	if err := tx.QueryRow("SELECT count(*) FROM messages WHERE thread = ?", th.id).Scan(&v.Total); err != nil {
		return v, err
	}
	limit := r.Limit
	if limit == 0 {
		limit = 10
	}
	v.Messages, err = collect(tx, scanMessage, messageQuery+"WHERE m.thread = ? ORDER BY m.id DESC LIMIT ?", th.id, limit)
	slices.Reverse(v.Messages)
	return v, err
}

func (s *Server) public(a agent) api.Agent {
	return api.Agent{Name: a.name, Machine: a.machine, Project: a.project, State: s.state(a), Active: a.active}
}

// list returns threads worth joining, not closed on GitHub and touched in the
// last two weeks, or all of them if asked for past ones too.
func (s *Server) list(tx *sql.Tx, r api.ListReq) (out []api.Thread, err error) {
	return s.threads(tx, "WHERE (? = '' OR t.project = ?) AND (? OR t.issue_state <> 'closed' AND t.updated > ?) ORDER BY t.updated DESC",
		r.Project, r.Project, r.Past, s.now().Add(-api.Forgotten).Unix())
}

func (s *Server) who(tx *sql.Tx, r api.ListReq) (out []api.Agent, err error) {
	agents, err := queryAgents(tx, "WHERE a.state <> 'closed' AND (? = '' OR a.project = ?) ORDER BY a.project, a.name", r.Project, r.Project)
	for _, a := range agents {
		out = append(out, s.public(a))
	}
	return out, err
}

func (s *Server) sync(tx *sql.Tx, r api.SyncReq) (e api.Empty, err error) {
	if _, err := tx.Exec("UPDATE threads SET issue_state = 'closed' WHERE project = ? AND ref <> 'general'", r.Project); err != nil {
		return e, err
	}
	for _, i := range r.Open {
		if _, err := tx.Exec("UPDATE threads SET issue_state = 'open', title = ? WHERE project = ? AND ref = ?",
			i.Title, r.Project, fmt.Sprint(i.Number)); err != nil {
			return e, err
		}
	}
	return e, nil
}

func pending(tx *sql.Tx, machine string, after int64) ([]api.Delivery, error) {
	return collect(tx, func(r scanner) (d api.Delivery, err error) {
		m := &d.Message
		err = r.Scan(&d.ID, &d.Session, &d.AgentID, &d.Wake, &m.ID, &m.Thread.Project, &m.Thread.Ref, &m.Author, &m.Type, &m.Body, &m.ReplyTo, &m.Created, &m.Result, &m.Task)
		return d, err
	}, `SELECT d.id, r.session, r.agent_id, d.wake, m.id, t.project, t.ref, a.name, m.type, m.body, coalesce(m.reply_to, 0), m.created,
			coalesce(x.result, ''), coalesce(x.task, 0)
		FROM deliveries d JOIN agents r ON r.id = d.agent JOIN messages m ON m.id = d.message
		JOIN threads t ON t.id = m.thread JOIN agents a ON a.id = m.author LEFT JOIN results x ON x.message = m.id
		WHERE d.acked = 0 AND d.id > ? AND r.machine = ? ORDER BY d.id LIMIT 200`, after, machine)
}

func (s *Server) ack(tx *sql.Tx, r api.AckReq) (e api.Empty, err error) {
	for _, id := range r.IDs {
		if _, err := tx.Exec("UPDATE deliveries SET acked = 1 WHERE id = ?", id); err != nil {
			return e, err
		}
	}
	return e, nil
}

// presence records session states and keeps the claims of live sessions alive.
func (s *Server) presence(tx *sql.Tx, r api.PresenceReq) (e api.Empty, err error) {
	s.heard(r.Machine)
	now := s.now()
	for _, p := range r.Sessions {
		if p.State == api.Closed { // while its claims still count
			if err := s.tellOfClosing(tx, p.Session); err != nil {
				return e, err
			}
		}
		if _, err := tx.Exec("UPDATE agents SET state = ?, active = max(active, ?) WHERE session = ? AND agent_id = '' AND (state <> ? OR active < ?)",
			p.State, p.Active, p.Session, p.State, p.Active); err != nil {
			return e, err
		}
		if p.State == api.Closed {
			if _, err := tx.Exec("UPDATE agents SET state = 'closed' WHERE session = ?", p.Session); err != nil {
				return e, err
			}
			continue
		}
		if _, err := tx.Exec(`UPDATE threads SET claim_until = ? WHERE claim_until BETWEEN ? AND ?
			AND claim = (SELECT id FROM agents WHERE session = ? AND agent_id = '')`,
			now.Add(lease).Unix(), now.Unix(), now.Add(lease/2).Unix(), p.Session); err != nil {
			return e, err
		}
		if _, err := tx.Exec(`UPDATE tasks SET owner_until = ? WHERE done IS NULL AND owner_until BETWEEN ? AND ?
			AND owner IN (SELECT id FROM agents WHERE session = ?)`,
			now.Add(lease).Unix(), now.Unix(), now.Add(lease/2).Unix(), p.Session); err != nil {
			return e, err
		}
	}
	return e, nil
}
