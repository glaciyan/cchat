package tui

import (
	"fmt"
	"hash/fnv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/glaciyan/cchat/internal/api"
)

// Only the terminal's own 16 colours, so it fits any theme.
var (
	bold   = lipgloss.NewStyle().Bold(true)
	dim    = lipgloss.NewStyle().Faint(true)
	red    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	green  = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	yellow = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	marked = lipgloss.NewStyle().Reverse(true)
)

var tabNames = [tabs]string{"Chat", "Tasks", "Results", "People"}

// clean removes control characters. Agents write these texts, and a terminal
// would obey escape sequences in them.
func clean(s string) string {
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, s)
}

func line(s string) string { return strings.ReplaceAll(clean(s), "\n", " ") }

func name(n string) string {
	if n == api.User {
		return bold.Render("you")
	}
	h := fnv.New32a()
	h.Write([]byte(n))
	return bold.Foreground(lipgloss.Color(fmt.Sprint(1 + h.Sum32()%6))).Render("@" + line(n))
}

func state(s string) string {
	switch s {
	case "worked", "done", api.Idle:
		return green.Render(s)
	case "failed", "blocked", api.Offline:
		return red.Render(s)
	case "unclear", api.Working:
		return yellow.Render(s)
	}
	return dim.Render(line(s))
}

func (m Model) sidebar() int { return min(max(m.width/4, 18), 36) }

func (m *Model) layout() {
	w := max(m.width-m.sidebar()-3, 10)
	m.body.SetWidth(w)
	m.body.SetHeight(max(m.height-composeRows-6, 1)) // head, tabs, two rules, reply line, notice
	m.input.SetWidth(w)
}

// redraw rebuilds the scrolling part, staying at the bottom if follow is set.
func (m *Model) redraw(follow bool) {
	w := m.body.Width()
	if w <= 0 {
		return
	}
	var b strings.Builder
	p := func(indent int, format string, a ...any) {
		pad := strings.Repeat(" ", indent)
		text := ansi.Wrap(fmt.Sprintf(format, a...), max(w-indent, 1), "")
		b.WriteString(pad + strings.ReplaceAll(text, "\n", "\n"+pad) + "\n")
	}
	target := -1
	switch {
	case m.view.Thread.Ref == "":
		p(0, "%s", dim.Render("Loading…"))
	case m.tab == chat:
		target = m.drawChat(&b, p)
	case m.tab == tasks:
		m.drawTasks(p)
	case m.tab == results:
		m.drawResults(p)
	case m.tab == people:
		m.drawPeople(p)
	}
	m.body.SetContent(strings.TrimRight(b.String(), "\n"))
	switch {
	case target >= 0:
		m.body.SetYOffset(max(target-1, 0))
	case follow && m.tab == chat:
		m.body.GotoBottom()
	}
}

type printer func(indent int, format string, a ...any)

// drawChat returns the line of the message being answered, or -1.
func (m *Model) drawChat(b *strings.Builder, p printer) int {
	now, target := m.now(), -1
	if s := m.view.Thread.Summary; s != "" {
		p(0, "%s", bold.Render("Summary"))
		p(2, "%s\n", clean(s))
	}
	if n := m.view.Total - len(m.view.Messages); n > 0 {
		p(0, "%s\n", dim.Render(fmt.Sprintf("%d earlier messages, scroll up to load them", n)))
	}
	if len(m.view.Messages) == 0 {
		p(0, "%s", dim.Render("No messages yet."))
	}
	open := map[int64]bool{}
	for _, q := range m.view.Questions {
		open[q.ID] = true
	}
	for _, x := range m.view.Messages {
		kind := x.Type
		switch {
		case x.Type == "reply":
			kind = fmt.Sprintf("answers [%d]", x.ReplyTo)
		case x.Type == "result":
			kind = "result " + state(x.Result)
			if x.Task != 0 {
				kind += fmt.Sprintf(" for T%d", x.Task)
			}
		case open[x.ID]:
			kind = yellow.Render("open question")
		case x.Type == "note":
			kind = ""
		case x.Type == "blocker":
			kind = red.Render(kind)
		}
		id := dim.Render(fmt.Sprintf("[%d]", x.ID))
		if x.ID == m.reply {
			target = strings.Count(b.String(), "\n")
			id = marked.Render(fmt.Sprintf("[%d]", x.ID))
		}
		p(0, "%s", strings.Join(strings.Fields(fmt.Sprintf("%s %s %s %s", id, name(x.Author), kind, dim.Render(api.Ago(x.Created, now)))), " "))
		p(2, "%s\n", clean(x.Body))
	}
	return target
}

func (m *Model) drawTasks(p printer) {
	if len(m.tasks) == 0 {
		p(0, "%s", dim.Render("No tasks."))
	}
	for _, t := range m.tasks {
		st := green.Render("free")
		switch {
		case t.Done != 0:
			st = state(t.Result)
		case t.Owner != "":
			st = name(t.Owner)
		case len(t.Waits) > 0:
			st = dim.Render("not yet")
		}
		first, rest, _ := strings.Cut(strings.TrimSpace(clean(t.Text)), "\n")
		p(0, "%s %s  %s", bold.Render(fmt.Sprintf("T%d", t.ID)), first, st)
		if len(t.Waits) > 0 {
			var ids []string
			for _, id := range t.Waits {
				ids = append(ids, fmt.Sprintf("T%d", id))
			}
			p(4, "%s", dim.Render("waits for "+strings.Join(ids, ", ")))
		}
		if t.Done == 0 { // finished ones only matter for their result
			if rest = strings.TrimSpace(rest); rest != "" {
				p(4, "%s", rest)
			}
			if len(t.Files) > 0 {
				p(4, "%s", dim.Render(line(strings.Join(t.Files, ", "))))
			}
		}
	}
}

func (m *Model) drawResults(p printer) {
	if len(m.log.Entries) == 0 {
		p(0, "%s", dim.Render("No results logged."))
	}
	for _, x := range m.log.Entries {
		about := ""
		if x.Task != 0 {
			about = fmt.Sprintf(" T%d", x.Task)
		}
		p(0, "%s %s%s %s %s", dim.Render(fmt.Sprintf("[%d]", x.ID)), state(x.Result), about, name(x.Author), dim.Render(api.Ago(x.Created, m.now())))
		p(2, "%s\n", clean(x.Body))
	}
}

func (m *Model) drawPeople(p printer) {
	if len(m.view.Agents) == 0 {
		p(0, "%s\n", dim.Render("No open sessions."))
	}
	for _, a := range m.view.Agents {
		p(0, "%s %s %s", name(a.Name), state(a.State), dim.Render("on "+line(a.Machine)+", active "+api.Ago(a.Active, m.now())))
		if a.Branch != "" {
			p(2, "%s", dim.Render("branch "+line(a.Branch)))
		}
	}
	if len(m.view.Statuses) > 0 {
		p(0, "\n%s", bold.Render("Status"))
	}
	for _, s := range m.view.Statuses {
		stale := ""
		if s.Stale {
			stale = ", gone quiet"
		}
		p(0, "%s %s %s", name(s.Agent), state(s.State), dim.Render(api.Ago(s.Updated, m.now())+stale))
		p(2, "%s", clean(s.Text))
		if len(s.Files) > 0 {
			p(2, "%s", dim.Render(line(strings.Join(s.Files, ", "))))
		}
	}
}

func fit(s string, w int) string {
	s = ansi.Truncate(s, w, "…")
	return s + strings.Repeat(" ", max(w-ansi.StringWidth(s), 0))
}

// drawList returns exactly rows lines with the work items, two lines each.
func (m Model) drawList(w, rows int) []string {
	out := []string{fit(bold.Render("cchat"), w)}
	at, past := 0, false
	for _, t := range m.threads {
		if !past && t.Past(m.now()) {
			past = true
			out = append(out, fit(dim.Render("── Past "+strings.Repeat("─", w)), w))
		}
		if t.Target == m.at {
			at = len(out)
		}
		ref := "#" + t.Ref
		if t.Ref == "general" {
			ref = t.Ref
		}
		dot := "  "
		if seen, ok := m.seen[t.Target]; t.Target != m.at && (!ok || t.Updated > seen) {
			dot = yellow.Render("● ")
		}
		title := t.Title
		if title == "" {
			title = t.Project
		}
		head := fit(dot+bold.Render(ref)+" "+line(title), w)
		if t.Target == m.at {
			style := marked
			if m.writing {
				style = bold
			}
			head = style.Render(ansi.Strip(head))
		}
		who := "unclaimed"
		if t.IssueState == "closed" {
			who = "closed"
		}
		if t.Claim != "" {
			who = "@" + line(t.Claim)
		}
		short := t.Project[strings.LastIndex(t.Project, "/")+1:]
		out = append(out, head, fit(dim.Render("  "+line(short)+" · "+who+" · "+api.Ago(t.Updated, m.now())), w))
	}
	if len(m.threads) == 0 {
		out = append(out, fit(dim.Render("No work items yet"), w))
	}
	if skip := at + 2 - rows; skip > 0 { // keep the open one in sight
		out = out[skip:]
	}
	for len(out) < rows {
		out = append(out, strings.Repeat(" ", w))
	}
	return out[:rows]
}

func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "cchat"
	return v
}

func (m Model) render() string {
	if m.width < 50 || m.height < composeRows+8 {
		return "cchat needs a larger window."
	}
	side, w := m.sidebar(), m.body.Width()
	var right []string
	add := func(s string) { right = append(right, fit(s, w)) }

	head := dim.Render("No work item is open")
	if t := m.view.Thread; t.Ref != "" {
		claim := "unclaimed"
		if t.Claim != "" {
			claim = "claimed by " + name(t.Claim)
		}
		head = bold.Render(line(t.Target.String())) + "  " + line(t.Title) + "  " + claim
	}
	add(head)
	var ts []string
	for i, n := range tabNames {
		switch tab(i) {
		case tasks:
			if c := len(m.view.Tasks) + m.view.Finished; c > 0 {
				n += fmt.Sprintf(" %d/%d", m.view.Finished, c)
			}
		case results:
			if m.view.Tried > 0 {
				n += fmt.Sprintf(" %d", m.view.Tried)
			}
		case people:
			n += fmt.Sprintf(" %d", len(m.view.Agents))
		}
		n = fmt.Sprintf(" %d %s ", i+1, n)
		if tab(i) == m.tab {
			n = marked.Render(n)
		}
		ts = append(ts, n)
	}
	add(strings.Join(ts, " "))
	rule := dim.Render(strings.Repeat("─", w))
	add(rule)
	body := strings.Split(m.body.View(), "\n")
	for i := range m.body.Height() {
		if i < len(body) {
			add(body[i])
		} else {
			add("")
		}
	}
	add(rule)
	to := ""
	if m.reply != 0 {
		hint := "  r: another message, enter: write, esc: cancel"
		if m.writing {
			hint = "  esc: cancel"
		}
		to = yellow.Render(fmt.Sprintf("Replying to [%d]", m.reply)) + dim.Render(hint)
	}
	add(to)
	in := strings.Split(m.input.View(), "\n")
	for i := range composeRows {
		if i < len(in) {
			add(in[i])
		} else {
			add("")
		}
	}

	left := m.drawList(side, len(right))
	var b strings.Builder
	for i := range right {
		b.WriteString(left[i] + dim.Render(" │ ") + right[i] + "\n")
	}
	foot := dim.Render("↑↓ work item  ←→ view  pgup/pgdn scroll  enter write  r reply  q quit")
	if m.writing {
		foot = dim.Render("enter send  alt+enter new line  tab complete @name  esc back")
	}
	if m.notice != "" {
		foot = line(m.notice)
		if m.failed {
			foot = red.Render(foot)
		}
	}
	if m.offline != "" {
		foot = red.Render(line(m.offline))
	}
	b.WriteString(fit(foot, m.width))
	return b.String()
}
