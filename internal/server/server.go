// Package server is the central store: threads, messages, claims and delivery.
package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/glaciyan/cchat/internal/api"
	_ "modernc.org/sqlite"
)

const (
	lease        = 2 * time.Hour    // claim lifetime without a sign of life
	reservation  = 30 * time.Minute // how long a directed handoff blocks others
	machineQuiet = 90 * time.Second // then its agents count as offline
	quiet        = 30 * time.Minute // then a status counts as stale
	wakesPerHour = 10
	maxBody      = 16 << 10
)

const schema = `
CREATE TABLE IF NOT EXISTS agents(
  id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, session TEXT NOT NULL, agent_id TEXT NOT NULL DEFAULT '',
  machine TEXT NOT NULL, project TEXT NOT NULL, state TEXT NOT NULL, active INTEGER NOT NULL,
  UNIQUE(session, agent_id));
CREATE TABLE IF NOT EXISTS threads(
  id INTEGER PRIMARY KEY, project TEXT NOT NULL, ref TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
  issue_state TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '',
  claim INTEGER REFERENCES agents(id), claim_until INTEGER NOT NULL DEFAULT 0,
  handoff INTEGER REFERENCES messages(id), reserved INTEGER REFERENCES agents(id),
  reserved_until INTEGER NOT NULL DEFAULT 0, updated INTEGER NOT NULL, UNIQUE(project, ref));
CREATE TABLE IF NOT EXISTS members(
  seq INTEGER PRIMARY KEY AUTOINCREMENT, thread INTEGER NOT NULL REFERENCES threads(id),
  agent INTEGER NOT NULL REFERENCES agents(id), UNIQUE(thread, agent));
CREATE TABLE IF NOT EXISTS messages(
  id INTEGER PRIMARY KEY AUTOINCREMENT, thread INTEGER NOT NULL REFERENCES threads(id),
  author INTEGER NOT NULL REFERENCES agents(id), type TEXT NOT NULL, body TEXT NOT NULL,
  reply_to INTEGER REFERENCES messages(id), client_id TEXT UNIQUE, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread, id);
CREATE INDEX IF NOT EXISTS messages_reply ON messages(reply_to);
CREATE TABLE IF NOT EXISTS deliveries(
  id INTEGER PRIMARY KEY AUTOINCREMENT, message INTEGER NOT NULL REFERENCES messages(id),
  agent INTEGER NOT NULL REFERENCES agents(id), wake INTEGER NOT NULL, acked INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS deliveries_open ON deliveries(id) WHERE acked = 0;
CREATE INDEX IF NOT EXISTS deliveries_agent ON deliveries(agent, created);
CREATE TABLE IF NOT EXISTS statuses(
  thread INTEGER NOT NULL REFERENCES threads(id), agent INTEGER NOT NULL REFERENCES agents(id),
  state TEXT NOT NULL, text TEXT NOT NULL, files TEXT NOT NULL, updated INTEGER NOT NULL,
  PRIMARY KEY(thread, agent));
CREATE TABLE IF NOT EXISTS resolved(
  message INTEGER PRIMARY KEY REFERENCES messages(id), agent INTEGER NOT NULL REFERENCES agents(id));
CREATE TABLE IF NOT EXISTS places(
  agent INTEGER PRIMARY KEY REFERENCES agents(id), branch TEXT NOT NULL, dir TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS tasks(
  id INTEGER PRIMARY KEY AUTOINCREMENT, thread INTEGER NOT NULL REFERENCES threads(id),
  author INTEGER NOT NULL REFERENCES agents(id), text TEXT NOT NULL, files TEXT NOT NULL,
  owner INTEGER REFERENCES agents(id), owner_until INTEGER NOT NULL DEFAULT 0,
  done INTEGER REFERENCES messages(id), created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS tasks_thread ON tasks(thread, id);
CREATE INDEX IF NOT EXISTS tasks_owner ON tasks(owner) WHERE done IS NULL;
CREATE TABLE IF NOT EXISTS task_needs(
  task INTEGER NOT NULL REFERENCES tasks(id), needs INTEGER NOT NULL REFERENCES tasks(id), PRIMARY KEY(task, needs));
CREATE INDEX IF NOT EXISTS task_needs_back ON task_needs(needs);
CREATE TABLE IF NOT EXISTS results(
  message INTEGER PRIMARY KEY REFERENCES messages(id), result TEXT NOT NULL, task INTEGER REFERENCES tasks(id));
INSERT OR IGNORE INTO agents(name, session, machine, project, state, active) VALUES('` + api.User + `', '` + api.User + `', '', '', 'closed', 0);`

type Server struct {
	db    *sql.DB
	token string
	now   func() time.Time

	mailed atomic.Int64 // counts deliveries, so that only new mail ends long polls

	mu       sync.Mutex
	machines map[string]time.Time // last heard from; memory only, to spare the flash
	changed  chan struct{}        // closed and replaced whenever new mail is committed
}

func Open(path, token string) (*Server, error) {
	// One connection: SQLite serialises writers anyway, and transactions never nest.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Server{db: db, token: token, now: time.Now, machines: map[string]time.Time{}, changed: make(chan struct{})}, nil
}

func (s *Server) Close() error { return s.db.Close() }

func (s *Server) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) notify() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

func (s *Server) heard(machine string) {
	s.mu.Lock()
	s.machines[machine] = s.now()
	s.mu.Unlock()
}

func (s *Server) online(machine string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Sub(s.machines[machine]) < machineQuiet
}

func handle[Req, Resp any](s *Server, f func(*sql.Tx, Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			api.WriteJSON(w, nil, api.Errorf(400, "bad request: %v", err))
			return
		}
		var resp Resp
		err := s.tx(r.Context(), func(tx *sql.Tx) (err error) {
			resp, err = f(tx, req)
			return err
		})
		api.WriteJSON(w, resp, err)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/join", handle(s, s.join))
	mux.HandleFunc("POST /v1/leave", handle(s, s.leave))
	mux.HandleFunc("POST /v1/me", handle(s, s.me))
	mux.HandleFunc("POST /v1/sub", handle(s, s.sub))
	mux.HandleFunc("POST /v1/summary", handle(s, s.summary))
	mux.HandleFunc("POST /v1/claim", handle(s, s.claim))
	mux.HandleFunc("POST /v1/release", handle(s, s.release))
	mux.HandleFunc("POST /v1/show", handle(s, s.show))
	mux.HandleFunc("POST /v1/list", handle(s, s.list))
	mux.HandleFunc("POST /v1/who", handle(s, s.who))
	mux.HandleFunc("POST /v1/message", handle(s, s.message))
	mux.HandleFunc("POST /v1/resolve", handle(s, s.resolve))
	mux.HandleFunc("POST /v1/sync", handle(s, s.sync))
	mux.HandleFunc("POST /v1/ack", handle(s, s.ack))
	mux.HandleFunc("POST /v1/task/add", handle(s, s.addTask))
	mux.HandleFunc("POST /v1/task/show", handle(s, s.showTask))
	mux.HandleFunc("POST /v1/tasks", handle(s, s.tasks))
	mux.HandleFunc("POST /v1/log", handle(s, s.log))
	for path, h := range map[string]http.HandlerFunc{ // these can leave mail
		"post": handle(s, s.post), "status": handle(s, s.status), "presence": handle(s, s.presence),
		"task/claim": handle(s, s.claimTask), "task/release": handle(s, s.releaseTask),
	} {
		mux.HandleFunc("POST /v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			before := s.mailed.Load()
			h(w, r)
			if s.mailed.Load() != before {
				s.notify()
			}
		})
	}
	mux.HandleFunc("POST /v1/pull", s.pull)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) != 1 {
			api.WriteJSON(w, nil, api.Errorf(401, "wrong or missing cchat token"))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// pull long-polls for unacknowledged mail addressed to a machine's sessions.
func (s *Server) pull(w http.ResponseWriter, r *http.Request) {
	var req api.PullReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		api.WriteJSON(w, nil, api.Errorf(400, "bad request: %v", err))
		return
	}
	deadline := time.After(min(time.Duration(req.WaitMS)*time.Millisecond, time.Minute))
	for {
		s.heard(req.Machine)
		s.mu.Lock()
		changed := s.changed // taken before the query, so nothing slips in between
		s.mu.Unlock()
		var out api.PullResp
		err := s.tx(r.Context(), func(tx *sql.Tx) (err error) {
			out.Deliveries, err = pending(tx, req.Machine, req.After)
			return err
		})
		if err != nil || len(out.Deliveries) > 0 {
			api.WriteJSON(w, out, err)
			return
		}
		select {
		case <-changed:
		case <-deadline:
			api.WriteJSON(w, out, nil)
			return
		case <-r.Context().Done():
			return
		}
	}
}
