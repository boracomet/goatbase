package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"goatbase/internal/release"
)

var (
	brand  = lipgloss.AdaptiveColor{Light: "#0f766e", Dark: "#2dd4bf"}
	dim    = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#6b7280", Dark: "#8b949e"})
	bold   = lipgloss.NewStyle().Bold(true)
	accent = lipgloss.NewStyle().Foreground(brand).Bold(true)
	bad    = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#b91c1c", Dark: "#f87171"})
	marked = lipgloss.NewStyle().Reverse(true)
)

const (
	tabOverview = iota
	tabUsers
	tabKeys
	tabSQL
	tabLogs
	tabCount
)

var tabNames = [tabCount]string{"Overview", "Users", "API keys", "SQL", "Logs"}

type (
	tick      time.Time
	statusMsg struct {
		s   Status
		err error
	}
	usersMsg struct {
		l    []User
		err  error
		page int
	}
	logsMsg struct {
		l   []Entry
		err error
	}
	sqlMsg struct {
		r   Result
		err error
	}
	// doneMsg ends an action; users asks for a new list of users.
	doneMsg struct {
		text  string
		err   error
		users bool
	}
)

// dialog asks for a line of text, or for y when it has no input.
type dialog struct {
	title string
	input *textinput.Model
	then  func(string) tea.Cmd
}

type model struct {
	c         *Client
	ctx       context.Context
	w, h, tab int
	status    Status
	statusErr error
	users     []User
	usersErr  error
	page, row int
	search    string
	keyRow    int
	reveal    bool
	sql       textarea.Model
	result    *Result
	sqlErr    error
	running   bool
	sqlTop    int
	entries   []Entry
	logsErr   error
	paused    bool
	dialog    *dialog
	note      string
	noteBad   bool
}

// TUI shows the project on the whole terminal until the user leaves.
func (c *Client) TUI(ctx context.Context) error {
	_, err := tea.NewProgram(newModel(ctx, c), tea.WithAltScreen(), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func newModel(ctx context.Context, c *Client) *model {
	t := textarea.New()
	t.Placeholder = "select * from auth.users limit 10"
	t.ShowLineNumbers = false
	t.CharLimit = 0
	t.SetHeight(6)
	return &model{c: c, ctx: ctx, page: 1, sql: t, w: 80, h: 24}
}

func (m *model) Init() tea.Cmd { return tea.Batch(m.loadStatus(), every()) }

func every() tea.Cmd { return tea.Tick(2*time.Second, func(t time.Time) tea.Msg { return tick(t) }) }

func (m *model) timeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(m.ctx, 30*time.Second)
}

func (m *model) loadStatus() tea.Cmd {
	return func() tea.Msg {
		ctx, stop := m.timeout()
		defer stop()
		s, err := m.c.Status(ctx)
		return statusMsg{s, err}
	}
}

func (m *model) loadUsers() tea.Cmd {
	q, page := m.search, m.page
	return func() tea.Msg {
		ctx, stop := m.timeout()
		defer stop()
		l, err := m.c.Users(ctx, q, page)
		return usersMsg{l, err, page}
	}
}

func (m *model) loadLogs() tea.Cmd {
	return func() tea.Msg {
		ctx, stop := m.timeout()
		defer stop()
		l, err := m.c.Logs(ctx, 0, "", 200)
		return logsMsg{l, err}
	}
}

func (m *model) act(users bool, f func(context.Context) (string, error)) tea.Cmd {
	return func() tea.Msg {
		ctx, stop := m.timeout()
		defer stop()
		t, err := f(ctx)
		return doneMsg{t, err, users}
	}
}

func (m *model) ask(title, value string, then func(string) tea.Cmd) tea.Cmd {
	i := textinput.New()
	i.SetValue(value)
	i.Width = max(20, min(60, m.w-10))
	m.dialog = &dialog{title, &i, then}
	return i.Focus()
}

func (m *model) confirm(title string, then func(string) tea.Cmd) {
	m.dialog = &dialog{title, nil, then}
}

func (m *model) show(tab int) tea.Cmd {
	m.tab, m.note = (tab+tabCount)%tabCount, ""
	m.sql.Blur()
	switch m.tab {
	case tabUsers:
		return m.loadUsers()
	case tabSQL:
		return m.sql.Focus()
	case tabLogs:
		return m.loadLogs()
	}
	return m.loadStatus()
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch v := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = v.Width, v.Height
		m.sql.SetWidth(max(20, m.w-4))
		return m, nil
	case tick:
		switch {
		case m.tab == tabOverview:
			return m, tea.Batch(m.loadStatus(), every())
		case m.tab == tabLogs && !m.paused:
			return m, tea.Batch(m.loadLogs(), every())
		}
		return m, every()
	case statusMsg:
		m.status, m.statusErr = v.s, v.err
		return m, nil
	case usersMsg:
		if v.page == m.page {
			m.users, m.usersErr = v.l, v.err
			m.row = max(0, min(m.row, len(v.l)-1))
		}
		return m, nil
	case logsMsg:
		m.entries, m.logsErr = v.l, v.err
		return m, nil
	case sqlMsg:
		m.running, m.sqlErr, m.sqlTop = false, v.err, 0
		if m.result = nil; v.err == nil {
			m.result = &v.r
		}
		return m, nil
	case doneMsg:
		if m.note, m.noteBad = v.text, false; v.err != nil {
			m.note, m.noteBad = v.err.Error(), true
		}
		if v.users {
			return m, m.loadUsers()
		}
		return m, nil
	case tea.KeyMsg:
		return m.key(v)
	}
	var cmd tea.Cmd // the cursor blinks
	if m.dialog != nil && m.dialog.input != nil {
		*m.dialog.input, cmd = m.dialog.input.Update(msg)
	} else if m.tab == tabSQL {
		m.sql, cmd = m.sql.Update(msg)
	}
	return m, cmd
}

func (m *model) key(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := k.String()
	if s == "ctrl+c" {
		return m, tea.Quit
	}
	if d := m.dialog; d != nil {
		switch {
		case s == "esc", d.input == nil && s != "y":
			m.dialog = nil
			return m, nil
		case d.input == nil:
			m.dialog = nil
			return m, d.then("")
		case s == "enter":
			m.dialog = nil
			return m, d.then(strings.TrimSpace(d.input.Value()))
		}
		var cmd tea.Cmd
		*d.input, cmd = d.input.Update(k)
		return m, cmd
	}
	switch s {
	case "tab":
		return m, m.show(m.tab + 1)
	case "shift+tab":
		return m, m.show(m.tab - 1)
	}
	if m.tab == tabSQL {
		switch s {
		case "ctrl+r", "f5":
			q := strings.TrimSpace(m.sql.Value())
			if q == "" || m.running {
				return m, nil
			}
			m.running = true
			return m, func() tea.Msg {
				ctx, stop := context.WithTimeout(m.ctx, 5*time.Minute)
				defer stop()
				r, err := m.c.SQL(ctx, q)
				return sqlMsg{r, err}
			}
		case "pgdown":
			if m.result != nil {
				m.sqlTop = min(m.sqlTop+5, max(0, len(m.result.Rows)-1))
			}
			return m, nil
		case "pgup":
			m.sqlTop = max(0, m.sqlTop-5)
			return m, nil
		}
		var cmd tea.Cmd
		m.sql, cmd = m.sql.Update(k)
		return m, cmd
	}
	switch s {
	case "q":
		return m, tea.Quit
	case "1", "2", "3", "4", "5":
		return m, m.show(int(s[0] - '1'))
	case "r":
		return m, m.show(m.tab)
	}
	switch m.tab {
	case tabOverview:
		switch s {
		case "p":
			return m, m.ask("New dashboard password (empty: make one up)", "", func(p string) tea.Cmd {
				return m.act(false, func(context.Context) (string, error) {
					p, err := m.c.ResetDashboard(p)
					return "User " + m.c.cfg.DashboardUser + ", password " + p + ". " + restart, err
				})
			})
		case "u":
			m.note, m.noteBad = "Looking for a new version …", false
			return m, m.act(false, func(ctx context.Context) (string, error) {
				r, err := release.Latest(ctx)
				if err != nil {
					return "", err
				}
				if !release.Newer(r.Tag, release.Version) {
					return "GoatBase " + release.Version + " is up to date.", nil
				}
				return "GoatBase " + r.Tag + " is available. Leave this screen and run: goatbase update", nil
			})
		}
	case tabKeys:
		n := len(m.c.keys())
		switch s {
		case "up", "k":
			m.keyRow = max(0, m.keyRow-1)
		case "down", "j":
			m.keyRow = min(n-1, m.keyRow+1)
		case "s":
			m.reveal = !m.reveal
		case "x":
			m.confirm("Replace the publishable and the secret key? Apps with the old keys stop working.", func(string) tea.Cmd {
				return m.act(false, func(context.Context) (string, error) {
					p, k, err := m.c.RotateKeys()
					if err == nil {
						m.c.cfg.PublishableKey, m.c.cfg.SecretKey = p, k
					}
					return "New keys were written to " + m.c.env + ". " + restart, err
				})
			})
		}
	case tabLogs:
		if s == " " || s == "p" {
			m.paused = !m.paused
		}
	case tabUsers:
		return m, m.usersKey(s)
	}
	return m, nil
}

func (m *model) usersKey(s string) tea.Cmd {
	switch s {
	case "up", "k":
		m.row = max(0, m.row-1)
	case "down", "j":
		m.row = max(0, min(len(m.users)-1, m.row+1))
	case "left", "right":
		if s == "right" && len(m.users) < usersPage && m.search == "" || s == "left" && m.page == 1 {
			return nil
		}
		m.page, m.row = m.page+map[string]int{"left": -1, "right": 1}[s], 0
		return m.loadUsers()
	case "/":
		return m.ask("Search in this page (empty: all)", m.search, func(q string) tea.Cmd {
			m.search, m.row = q, 0
			return m.loadUsers()
		})
	case "n":
		return m.ask("Email address of the new user", "", func(mail string) tea.Cmd {
			if mail == "" {
				return nil
			}
			return m.act(true, func(ctx context.Context) (string, error) {
				p := secret(8)
				return "Created " + clean(mail) + ", password " + p, m.c.AddUser(ctx, mail, p)
			})
		})
	}
	if len(m.users) == 0 {
		return nil
	}
	u := m.users[m.row]
	name := clean(u.Name())
	switch s {
	case "p":
		return m.ask("New password for "+name+" (empty: make one up)", "", func(p string) tea.Cmd {
			if p == "" {
				p = secret(8)
			}
			return m.act(true, func(ctx context.Context) (string, error) {
				return "New password for " + name + ": " + p, m.c.SetPassword(ctx, u.ID, p)
			})
		})
	case "b":
		on := u.State() != "banned"
		return m.act(true, func(ctx context.Context) (string, error) {
			return map[bool]string{true: "Banned ", false: "Unbanned "}[on] + name, m.c.Ban(ctx, u.ID, on)
		})
	case "d":
		m.confirm("Delete "+name+"? This cannot be undone.", func(string) tea.Cmd {
			return m.act(true, func(ctx context.Context) (string, error) { return "Deleted " + name, m.c.DeleteUser(ctx, u.ID) })
		})
	}
	return nil
}

func (m *model) View() string {
	var tabs []string
	for i, n := range tabNames {
		if n = fmt.Sprintf(" %d %s ", i+1, n); i == m.tab {
			tabs = append(tabs, accent.Underline(true).Render(n))
		} else {
			tabs = append(tabs, dim.Render(n))
		}
	}
	head := " " + accent.Render("GoatBase") + "  " + strings.Join(tabs, "")
	space := max(3, m.h-6)
	body, help := "", ""
	switch m.tab {
	case tabOverview:
		body, help = m.overview(), "p dashboard password · u check for updates · r reload"
	case tabUsers:
		body, help = m.usersView(space), "↑↓ choose · / search · n new · p password · b ban · d delete · ←→ page"
	case tabKeys:
		body, help = m.keysView(), "↑↓ choose · s show or hide · x replace keys"
	case tabSQL:
		body, help = m.sqlView(space), "ctrl+r run · pgup pgdn scroll"
	case tabLogs:
		body, help = m.logsView(space), "space pause · r reload"
	}
	if d := m.dialog; d != nil {
		if body = bold.Render(d.title); d.input != nil {
			body, help = body+"\n\n"+d.input.View(), "enter confirm · esc cancel"
		} else {
			help = "y yes · any other key no"
		}
	} else {
		help += " · tab next"
		if m.tab != tabSQL {
			help += " · q quit"
		} else {
			help += " · ctrl+c quit"
		}
	}
	lines := strings.Split(body, "\n")
	if len(lines) > space {
		lines = lines[:space]
	}
	for i := range lines {
		lines[i] = "  " + lines[i]
	}
	for len(lines) < space {
		lines = append(lines, "")
	}
	note := ""
	if m.note != "" {
		if note = "  " + cut(clean(m.note), max(10, m.w-4)); m.noteBad {
			note = bad.Render(note)
		} else {
			note = accent.Render(note)
		}
	}
	return head + "\n\n" + strings.Join(lines, "\n") + "\n" + note + "\n" + dim.Render(cut("  "+help, max(10, m.w-1)))
}

func (m *model) overview() string {
	if m.statusErr != nil {
		return bad.Render(m.statusErr.Error())
	}
	if m.status.Engine == "" {
		return dim.Render("Loading …")
	}
	var b strings.Builder
	for _, r := range m.status.rows() {
		b.WriteString(dim.Render(fmt.Sprintf("%-14s", r[0])) + clean(r[1]) + "\n")
	}
	return b.String()
}

// window picks the part of n lines that has the chosen one in it.
func window(n, row, space int) (from, to int) {
	from = max(0, min(row-space/2, n-space))
	return from, min(n, from+space)
}

func (m *model) usersView(space int) string {
	if m.usersErr != nil {
		return bad.Render(m.usersErr.Error())
	}
	if len(m.users) == 0 {
		return dim.Render("No users")
	}
	wide := max(16, min(44, m.w-54))
	line := func(a, b, c, d string) string {
		return fmt.Sprintf("%-*s  %-11s  %-16s  %-16s", wide, cut(a, wide), b, c, d)
	}
	out := []string{dim.Render(line("User", "State", "Created", "Last sign in"))}
	from, to := window(len(m.users), m.row, space-2)
	for i := from; i < to; i++ {
		u := m.users[i]
		l := line(clean(u.Name()), u.State(), day(&u.CreatedAt), day(u.LastLogin))
		if i == m.row {
			l = marked.Render(l)
		}
		out = append(out, l)
	}
	return strings.Join(append(out, dim.Render(fmt.Sprintf("page %d, %d users", m.page, len(m.users)))), "\n")
}

func (m *model) keysView() string {
	out := []string{dim.Render("Address"), m.c.cfg.PublicURL, ""}
	for i, k := range m.c.keys() {
		v := k.value
		if !k.public && !m.reveal {
			v = mask(v)
		}
		title := k.name
		if i == m.keyRow {
			title = accent.Render("› " + title)
			v = lipgloss.NewStyle().Width(max(20, m.w-4)).Render(v)
		} else {
			title = dim.Render(title)
			v = cut(v, max(20, m.w-4))
		}
		out = append(out, title, v, "")
	}
	return strings.Join(out, "\n")
}

func (m *model) sqlView(space int) string {
	out := m.sql.View() + "\n\n"
	switch {
	case m.running:
		return out + dim.Render("Running …")
	case m.sqlErr != nil:
		return out + bad.Render(lipgloss.NewStyle().Width(max(20, m.w-4)).Render(clean(m.sqlErr.Error())))
	case m.result == nil:
		return out
	}
	r := *m.result
	info := dim.Render(r.info())
	if len(r.Columns) == 0 {
		return out + info
	}
	to := min(len(r.Rows), m.sqlTop+max(1, space-11))
	r.Rows = r.Rows[min(m.sqlTop, to):to]
	lines := strings.Split(grid(r, 32), "\n")
	for i := range lines {
		lines[i] = cut(lines[i], max(20, m.w-4))
	}
	return out + strings.Join(lines, "\n") + "\n" + info
}

func (m *model) logsView(space int) string {
	if m.logsErr != nil {
		return bad.Render(m.logsErr.Error())
	}
	if len(m.entries) == 0 {
		return dim.Render("No requests yet")
	}
	var out []string
	if m.paused {
		out = append(out, bold.Render("Paused"))
	}
	for _, e := range m.entries[:min(len(m.entries), space-len(out))] {
		l := e.line()
		t := cut(fmt.Sprintf("%s  %s  %-6s  %-9s  %9s  %s", l[0], l[1], l[2], l[3], l[4], l[5]), max(20, m.w-4))
		if e.Status >= 400 {
			t = bad.Render(t)
		}
		out = append(out, t)
	}
	return strings.Join(out, "\n")
}
