// Package tui is the terminal interface in which the user reads the agents'
// chats and writes to them.
package tui

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/glaciyan/cchat/internal/api"
)

const (
	every       = 2 * time.Second // between refreshes
	keep        = 200             // messages loaded at first, more on scrolling up
	composeRows = 3
)

type tab int

const (
	chat tab = iota
	tasks
	results
	people
	tabs
)

// snapshot is everything on screen that comes from the server.
type snapshot struct {
	target  api.Target
	tab     tab
	threads []api.Thread
	view    api.View
	tasks   []api.Task
	log     api.Log
	err     error
}

type (
	tick struct{}
	sent struct {
		target api.Target
		text   string
		resp   api.PostResp
		err    error
	}
)

// draft is what the user has typed for one work item, so that moving to another
// one can't send it to the wrong place.
type draft struct {
	text  string
	reply int64
}

type Model struct {
	client *api.Client
	now    func() time.Time

	threads []api.Thread
	at      api.Target // the open work item
	extra   api.Target // asked for on the command line; may be missing from the list
	tab     tab
	limit   int // messages to load
	view    api.View
	tasks   []api.Task
	log     api.Log
	seen    map[api.Target]int64
	drafts  map[api.Target]draft
	reply   int64

	writing, sending bool
	loading          bool
	again            bool // something changed while loading
	notice           string
	failed           bool // notice is an error
	offline          string

	input         textarea.Model
	body          viewport.Model
	width, height int
}

// New returns the interface. An empty target opens the most recently active work item.
func New(client *api.Client, open api.Target) Model {
	in := textarea.New()
	in.ShowLineNumbers = false
	in.Prompt = "> "
	in.Placeholder = "Write to everyone here. @name wakes that agent."
	in.SetHeight(composeRows)
	in.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "shift+enter", "ctrl+j"))
	st := in.Styles()
	st.Focused.CursorLine = lipgloss.NewStyle()
	in.SetStyles(st)
	return Model{client: client, now: time.Now, at: open, extra: open, limit: keep, input: in, body: viewport.New(),
		seen: map[api.Target]int64{}, drafts: map[api.Target]draft{}, loading: true}
}

// Run shows the interface until the user quits.
func Run(ctx context.Context, client *api.Client, open api.Target) error {
	_, err := tea.NewProgram(New(client, open), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrInterrupted) || ctx.Err() != nil {
		return nil
	}
	return err
}

func (m Model) Init() tea.Cmd { return tea.Batch(m.load(), wait()) }

func wait() tea.Cmd { return tea.Tick(every, func(time.Time) tea.Msg { return tick{} }) }

func (m Model) call(path string, req, resp any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	return m.client.Call(ctx, path, req, resp)
}

// load fetches what is on screen.
func (m Model) load() tea.Cmd {
	at, tab, limit := m.at, m.tab, m.limit
	return func() tea.Msg {
		s := snapshot{target: at, tab: tab}
		if s.err = m.call("/v1/list", api.ListReq{Past: true}, &s.threads); s.err != nil {
			return s
		}
		now := m.now()
		slices.SortStableFunc(s.threads, func(a, b api.Thread) int { // each part stays newest first
			switch {
			case a.Past(now) == b.Past(now):
				return 0
			case a.Past(now):
				return 1
			}
			return -1
		})
		if at.Ref == "" {
			if len(s.threads) == 0 {
				return s
			}
			at = s.threads[0].Target
		}
		if s.err = m.call("/v1/show", api.ShowReq{Target: at, Limit: limit}, &s.view); s.err != nil {
			return s
		}
		switch tab {
		case tasks:
			var r api.Tasks
			s.err = m.call("/v1/tasks", api.TasksReq{Target: at}, &r)
			s.tasks = r.Tasks
		case results:
			s.err = m.call("/v1/log", api.LogReq{Target: at}, &s.log)
		}
		return s
	}
}

// refresh loads now, or right after the load that is already running.
func (m *Model) refresh() tea.Cmd {
	if m.loading {
		m.again = true
		return nil
	}
	m.loading = true
	return m.load()
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.layout()
		m.redraw(m.body.AtBottom())
		return m, nil
	case tick:
		return m, tea.Batch(m.refresh(), wait())
	case snapshot:
		m.loading = false
		m.receive(msg)
		if m.again {
			m.again = false
			return m, m.refresh()
		}
		return m, nil
	case sent:
		m.sending = false
		if msg.err != nil {
			m.say(true, "Not sent: %s", explain(msg.err))
			return m, nil
		}
		m.delivered(msg)
		return m, m.refresh()
	case tea.MouseWheelMsg:
		var cmd tea.Cmd
		m.body, cmd = m.body.Update(msg)
		return m, tea.Batch(cmd, m.loadOlder())
	case tea.KeyPressMsg:
		return m.key(msg)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg) // paste and cursor blinking
	return m, cmd
}

func (m *Model) receive(s snapshot) {
	var refused *api.Error
	if s.err != nil && !errors.As(s.err, &refused) {
		m.offline = s.err.Error() // keep showing what we have
		return
	}
	m.offline = ""
	if s.threads != nil || s.err == nil {
		first := m.threads == nil
		m.threads = s.threads
		for _, t := range m.threads {
			if _, ok := m.seen[t.Target]; !ok && first {
				m.seen[t.Target] = t.Updated
			}
		}
	}
	if s.target != m.at || s.tab != m.tab {
		return // the user moved on while this was loading
	}
	if s.err != nil {
		m.offline = explain(s.err)
		if s.view.Thread.Ref == "" {
			return
		}
	}
	if m.at.Ref == "" {
		m.at = s.view.Thread.Target
	}
	if m.at.Ref == "" {
		return // nothing to show yet
	}
	m.at = s.view.Thread.Target
	follow := m.view.Thread.Target != m.at || m.body.AtBottom()
	older := m.view.Thread.Target == m.at && len(m.view.Messages) > 0 && len(s.view.Messages) > 0 &&
		s.view.Messages[0].ID < m.view.Messages[0].ID
	fromEnd := m.body.TotalLineCount() - m.body.YOffset()
	m.view, m.tasks, m.log = s.view, s.tasks, s.log
	if m.at == m.extra && !slices.ContainsFunc(m.threads, func(t api.Thread) bool { return t.Target == m.at }) {
		m.threads = append(m.threads, s.view.Thread)
	}
	m.seen[m.at] = max(m.seen[m.at], m.view.Thread.Updated)
	m.redraw(follow && !older)
	if older && m.tab == chat { // keep showing what was on screen
		m.body.SetYOffset(m.body.TotalLineCount() - fromEnd)
	}
}

// loadOlder fetches more of the chat once its beginning is on screen.
func (m *Model) loadOlder() tea.Cmd {
	if m.tab != chat || !m.body.AtTop() || len(m.view.Messages) < m.limit || len(m.view.Messages) >= m.view.Total {
		return nil
	}
	m.limit *= 3
	return m.refresh()
}

func (m *Model) say(failed bool, format string, a ...any) {
	m.failed, m.notice = failed, fmt.Sprintf(format, a...)
}

// explain turns refusals that mean "this server is too old" into that.
func explain(err error) string {
	var e *api.Error
	if errors.As(err, &e) {
		if e.Status == http.StatusNotFound && strings.HasPrefix(e.Msg, "server answered") {
			return "the cchat server is older than this program and can't do this yet"
		}
		if e.Status == http.StatusForbidden {
			return "the cchat server does not accept messages from the user yet, update it"
		}
	}
	return err.Error()
}

func (m Model) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if !m.sending {
		m.notice = "" // it was seen; show the keys again
	}
	switch k.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "pgup":
		m.body.PageUp()
		return m, m.loadOlder()
	case "pgdown":
		m.body.PageDown()
		return m, nil
	}
	if m.writing {
		return m.writingKey(k)
	}
	switch s := k.String(); s {
	case "q":
		return m, tea.Quit
	case "up", "k":
		return m.move(-1)
	case "down", "j":
		return m.move(1)
	case "left", "h":
		return m.show((m.tab + tabs - 1) % tabs)
	case "right", "l":
		return m.show((m.tab + 1) % tabs)
	case "1", "2", "3", "4":
		return m.show(tab(s[0] - '1'))
	case "home", "g":
		m.body.GotoTop()
		return m, m.loadOlder()
	case "end", "G":
		m.body.GotoBottom()
	case "enter", "tab", "i":
		return m, m.write()
	case "r":
		return m, m.nextReply()
	case "esc":
		m.reply = 0
		m.redraw(false)
	}
	return m, nil
}

func (m Model) writingKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "esc":
		if m.reply != 0 {
			m.reply = 0
			m.redraw(false)
			return m, nil
		}
		m.writing = false
		m.input.Blur()
		return m, nil
	case "tab":
		if !m.complete() {
			m.writing = false
			m.input.Blur()
		}
		return m, nil
	case "enter":
		return m.send()
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(k)
	return m, cmd
}

func (m *Model) write() tea.Cmd {
	if m.at.Ref == "" {
		return nil
	}
	m.writing = true
	return m.input.Focus()
}

func (m Model) move(by int) (tea.Model, tea.Cmd) {
	if len(m.threads) == 0 {
		return m, nil
	}
	i := slices.IndexFunc(m.threads, func(t api.Thread) bool { return t.Target == m.at })
	next := m.threads[min(max(i+by, 0), len(m.threads)-1)].Target
	if next == m.at {
		return m, nil
	}
	m.drafts[m.at] = draft{m.input.Value(), m.reply}
	d := m.drafts[next]
	m.at, m.reply, m.notice, m.limit = next, d.reply, "", keep
	m.input.SetValue(d.text)
	m.view, m.tasks, m.log = api.View{}, nil, api.Log{}
	m.redraw(true)
	return m, m.refresh()
}

func (m Model) show(t tab) (tea.Model, tea.Cmd) {
	if t == m.tab {
		return m, nil
	}
	m.tab = t
	m.redraw(t == chat)
	if t != chat {
		m.body.GotoTop()
	}
	return m, m.refresh()
}

// nextReply picks what to answer: open questions first, newest first, then the
// other messages. Pressing the key again goes on to the next one.
func (m *Model) nextReply() tea.Cmd {
	var ids []int64
	for _, q := range m.view.Questions {
		if q.Author != api.User {
			ids = append(ids, q.ID)
		}
	}
	for _, x := range slices.Backward(m.view.Messages) {
		if x.Author != api.User && !slices.Contains(ids, x.ID) {
			ids = append(ids, x.ID)
		}
	}
	if len(ids) == 0 {
		m.say(false, "There is nothing to reply to.")
		return nil
	}
	m.reply = ids[(slices.Index(ids, m.reply)+1)%len(ids)]
	m.tab = chat
	m.redraw(false)
	return nil
}

var mentioning = regexp.MustCompile(`(^|\s)@([a-z0-9/-]*)$`)

// complete finishes an @name at the end of the text.
func (m *Model) complete() bool {
	text := m.input.Value()
	at := mentioning.FindStringSubmatch(text)
	if at == nil {
		return false
	}
	var found []string
	for _, a := range m.view.Agents {
		if strings.HasPrefix(a.Name, at[2]) {
			found = append(found, a.Name)
		}
	}
	switch len(found) {
	case 0:
		m.say(false, "No open session here is called @%s…", at[2])
	case 1:
		m.input.MoveToEnd()
		m.input.InsertString(found[0][len(at[2]):] + " ")
	default:
		m.say(false, "@%s", strings.Join(found, "  @"))
	}
	return true
}

func (m Model) send() (tea.Model, tea.Cmd) {
	text := strings.TrimSpace(m.input.Value())
	if text == "" || m.sending || m.at.Ref == "" {
		return m, nil
	}
	r := api.PostReq{Caller: api.Caller{Session: api.User}, Target: m.at, Type: "note", Body: text, ClientID: rand.Text()}
	if m.reply != 0 {
		r.Type, r.ReplyTo = "reply", m.reply
	}
	m.sending = true
	m.say(false, "Sending…")
	at := m.at
	return m, func() tea.Msg {
		out := sent{target: at, text: text}
		out.err = m.call("/v1/post", r, &out.resp)
		return out
	}
}

// delivered clears what was sent, unless the user has changed it since.
func (m *Model) delivered(s sent) {
	if m.at == s.target {
		if strings.TrimSpace(m.input.Value()) == s.text {
			m.input.Reset()
			m.reply = 0
		}
	} else if strings.TrimSpace(m.drafts[s.target].text) == s.text {
		delete(m.drafts, s.target)
	}
	if s.resp.Queued {
		m.say(false, "The server can't be reached. The message is queued and sent later.")
		return
	}
	var to []string
	for _, r := range s.resp.Recipients {
		to = append(to, fmt.Sprintf("@%s (%s)", r.Name, r.How))
	}
	line := fmt.Sprintf("Sent [%d] to %s.", s.resp.ID, strings.Join(to, ", "))
	if len(to) == 0 {
		line = fmt.Sprintf("Sent [%d]. No agent is here to be told.", s.resp.ID)
	}
	for _, n := range s.resp.Unknown {
		line += fmt.Sprintf(" Nobody is called @%s.", n)
	}
	m.say(false, "%s", line)
	if m.tab == chat && m.at == s.target {
		m.body.GotoBottom()
	}
}
