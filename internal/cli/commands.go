package cli

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"

	"goatbase/internal/release"
)

// Usage lists the commands of this package.
const Usage = `  goatbase init                      write an .env file with new secrets (SQLite)  -port 8000
  goatbase tui                       manage the project on a full screen
  goatbase status                    version, database, users and size
  goatbase users [search]            list users
  goatbase users add <email>         create a user        -password <password>
  goatbase users password <user>     set a new password   -password <password>
  goatbase users ban <user>          also: unban, delete
  goatbase password                  reset the dashboard password
  goatbase keys                      show the API keys    -reveal
  goatbase keys rotate               replace the publishable and secret key
  goatbase sql "select 1"            run SQL, or a script from stdin   -csv
  goatbase logs                      newest API requests  -f -service auth -n 50
  goatbase update                    install the newest release from GitHub  -check -version v1.2.3`

const restart = "Restart the server to use it."

// Run executes one command; ok is false when it is none of ours.
func Run(ctx context.Context, envFile string, args []string) (ok bool, err error) {
	run := map[string]func(context.Context, string, []string) error{
		"init": initCmd, "tui": tuiCmd, "status": statusCmd, "users": usersCmd, "password": passwordCmd, "keys": keysCmd, "sql": sqlCmd, "logs": logsCmd, "update": updateCmd,
	}[args[0]]
	if run == nil {
		return false, nil
	}
	return true, run(ctx, envFile, args[1:])
}

// parse takes flags before and after the words, as people type them.
func parse(f *flag.FlagSet, args []string) (words []string, err error) {
	f.SetOutput(io.Discard)
	for {
		if err = f.Parse(args); err != nil {
			return nil, fmt.Errorf("%w; see goatbase -help", err)
		}
		if args = f.Args(); len(args) == 0 {
			return words, nil
		}
		words, args = append(words, args[0]), args[1:]
	}
}

func table(rows ...[]string) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	for _, r := range rows {
		for i := range r {
			r[i] = clean(r[i])
		}
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	w.Flush()
}

// clean keeps data from the server from steering the terminal.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 32 || r >= 127 && r < 160 {
			return -1
		}
		return r
	}, s)
}

func confirm(q string, yes bool) error {
	if yes {
		return nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("add -yes to do this without a question")
	}
	fmt.Print(q + " [y/N] ")
	a, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a = strings.ToLower(strings.TrimSpace(a)); a != "y" && a != "yes" {
		return errors.New("nothing was changed")
	}
	return nil
}

func initCmd(_ context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("init", flag.ContinueOnError)
	port := f.Int("port", 8000, "")
	if _, err := parse(f, args); err != nil {
		return err
	}
	pass, err := Init(envFile, *port)
	if err != nil {
		return err
	}
	fmt.Printf("Wrote %s\n\n  Dashboard  http://localhost:%d\n  User       goatbase\n  Password   %s\n\nStart the server with: goatbase\n", envFile, *port, pass)
	return nil
}

func tuiCmd(ctx context.Context, envFile string, _ []string) error {
	c, err := New(envFile)
	if err != nil {
		return err
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("the full screen needs a terminal")
	}
	return c.TUI(ctx)
}

func bytesText(n int64) string {
	f, u := float64(n), 0
	for f >= 1024 && u < 4 {
		f, u = f/1024, u+1
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", f), ".0") + " " + []string{"B", "KB", "MB", "GB", "TB"}[u]
}

func (s Status) rows() [][]string {
	db := map[string]string{"sqlite": "SQLite ", "postgres": "PostgreSQL "}[s.Engine] + s.Database.Version
	return [][]string{{"Address", s.URL}, {"Version", s.Version}, {"Running for", (time.Duration(s.Uptime) * time.Second).String()}, {"Memory", bytesText(s.Memory)},
		{"Database", db}, {"Size", bytesText(s.Database.Size)}, {"Tables", fmt.Sprint(s.Database.Tables)}, {"Users", fmt.Sprint(s.Database.Users)},
		{"Buckets", fmt.Sprint(s.Database.Buckets)}, {"Files", fmt.Sprint(s.Database.Files)}}
}

func statusCmd(ctx context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "")
	if _, err := parse(f, args); err != nil {
		return err
	}
	c, err := New(envFile)
	if err != nil {
		return err
	}
	s, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(s)
	}
	table(s.rows()...)
	return nil
}

func day(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func usersCmd(ctx context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("users", flag.ContinueOnError)
	password, yes, page := f.String("password", "", ""), f.Bool("yes", false, ""), f.Int("page", 1, "")
	w, err := parse(f, args)
	if err != nil {
		return err
	}
	c, err := New(envFile)
	if err != nil {
		return err
	}
	verb, who := "", ""
	if len(w) > 0 {
		verb = w[0]
	}
	if len(w) > 1 {
		who = w[1]
	}
	made := *password == ""
	if made {
		*password = secret(8)
	}
	show := func(msg string) {
		if fmt.Println(msg); made {
			fmt.Println("Password:", *password)
		}
	}
	switch verb {
	case "add":
		if !strings.Contains(who, "@") {
			return errors.New("usage: goatbase users add <email> [-password <password>]")
		}
		if err := c.AddUser(ctx, who, *password); err != nil {
			return err
		}
		show("Created " + clean(who))
		return nil
	case "password", "ban", "unban", "delete":
		if who == "" {
			return fmt.Errorf("usage: goatbase users %s <email or id>", verb)
		}
		u, err := c.Find(ctx, who)
		if err != nil {
			return err
		}
		switch verb {
		case "password":
			if err := c.SetPassword(ctx, u.ID, *password); err != nil {
				return err
			}
			show("New password for " + clean(u.Name()))
			return nil
		case "delete":
			if err := confirm("Delete "+clean(u.Name())+"? This cannot be undone.", *yes); err != nil {
				return err
			}
			err = c.DeleteUser(ctx, u.ID)
		default:
			err = c.Ban(ctx, u.ID, verb == "ban")
		}
		if err == nil {
			fmt.Println(map[string]string{"delete": "Deleted ", "ban": "Banned ", "unban": "Unbanned "}[verb] + clean(u.Name()))
		}
		return err
	}
	l, err := c.Users(ctx, verb, *page)
	if err != nil {
		return err
	}
	rows := [][]string{{"USER", "STATE", "CREATED", "LAST SIGN IN", "ID"}}
	for _, u := range l {
		rows = append(rows, []string{u.Name(), u.State(), day(&u.CreatedAt), day(u.LastLogin), u.ID})
	}
	table(rows...)
	if len(l) == usersPage {
		fmt.Printf("More users: goatbase users -page %d\n", *page+1)
	}
	return nil
}

func passwordCmd(_ context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("password", flag.ContinueOnError)
	password := f.String("password", "", "")
	if _, err := parse(f, args); err != nil {
		return err
	}
	c, err := New(envFile)
	if err != nil {
		return err
	}
	p, err := c.ResetDashboard(*password)
	if err != nil {
		return err
	}
	fmt.Printf("User:     %s\nPassword: %s\n%s\n", c.cfg.DashboardUser, p, restart)
	return nil
}

func mask(k string) string {
	if len(k) < 24 {
		return strings.Repeat("•", len(k))
	}
	return k[:14] + strings.Repeat("•", 12) + k[len(k)-4:]
}

type key struct {
	name, value string
	public      bool
}

func (c *Client) keys() (l []key) {
	for _, k := range []key{{"Publishable key", c.cfg.PublishableKey, true}, {"Secret key", c.cfg.SecretKey, false}, {"anon (older)", c.cfg.AnonKey, true}, {"service_role (older)", c.cfg.ServiceKey, false}} {
		if k.value != "" {
			l = append(l, k)
		}
	}
	return
}

func keysCmd(_ context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("keys", flag.ContinueOnError)
	reveal, yes := f.Bool("reveal", false, ""), f.Bool("yes", false, "")
	w, err := parse(f, args)
	if err != nil {
		return err
	}
	c, err := New(envFile)
	if err != nil {
		return err
	}
	if len(w) > 0 {
		if w[0] != "rotate" {
			return errors.New("usage: goatbase keys [rotate]")
		}
		if err := confirm("Replace both keys? Apps with the old keys stop working.", *yes); err != nil {
			return err
		}
		p, s, err := c.RotateKeys()
		if err != nil {
			return err
		}
		table([]string{"Publishable key", p}, []string{"Secret key", s})
		fmt.Println(restart)
		return nil
	}
	rows := [][]string{{"Address", c.cfg.PublicURL}}
	for _, k := range c.keys() {
		if v := k.value; k.public || *reveal {
			rows = append(rows, []string{k.name, v})
		} else {
			rows = append(rows, []string{k.name, mask(v)})
		}
	}
	table(rows...)
	return nil
}

func cell(v *string) string {
	if v == nil {
		return "NULL"
	}
	return clean(*v)
}

func sqlCmd(ctx context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("sql", flag.ContinueOnError)
	asCSV := f.Bool("csv", false, "")
	w, err := parse(f, args)
	if err != nil {
		return err
	}
	q := strings.Join(w, " ")
	if q == "" {
		if term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New(`usage: goatbase sql "select 1", or goatbase sql < script.sql`)
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		q = string(b)
	}
	c, err := New(envFile)
	if err != nil {
		return err
	}
	r, err := c.SQL(ctx, q)
	if err != nil {
		return err
	}
	if *asCSV {
		o := csv.NewWriter(os.Stdout)
		o.Write(r.Columns)
		for _, l := range r.Rows {
			line := make([]string, len(l))
			for i, v := range l {
				if v != nil {
					line[i] = *v
				}
			}
			o.Write(line)
		}
		o.Flush()
		return o.Error()
	}
	if len(r.Columns) > 0 {
		fmt.Println(grid(r, 60))
	}
	fmt.Println(r.info())
	if r.Cut {
		fmt.Println("The result was cut. Use a limit.")
	}
	return nil
}

func (r Result) info() string {
	s := "s"
	if len(r.Rows) == 1 {
		s = ""
	}
	return fmt.Sprintf("%d row%s, %d ms", len(r.Rows), s, r.MS)
}

// grid draws a result with columns of at most wide characters.
func grid(r Result, wide int) string {
	w := make([]int, len(r.Columns))
	for i, c := range r.Columns {
		w[i] = lipgloss.Width(clean(c))
	}
	for _, l := range r.Rows {
		for i, v := range l {
			w[i] = max(w[i], min(wide, lipgloss.Width(cell(v))))
		}
	}
	var b strings.Builder
	line := func(l []string) {
		for i, v := range l {
			if v = cut(v, max(w[i], 1)); i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(v)
			if i < len(l)-1 {
				b.WriteString(strings.Repeat(" ", max(0, w[i]-lipgloss.Width(v))))
			}
		}
		b.WriteByte('\n')
	}
	head, rule := make([]string, len(w)), make([]string, len(w))
	for i, c := range r.Columns {
		head[i], rule[i] = clean(c), strings.Repeat("─", w[i])
	}
	line(head)
	line(rule)
	for _, l := range r.Rows {
		o := make([]string, len(l))
		for i, v := range l {
			o[i] = cell(v)
		}
		line(o)
	}
	return strings.TrimRight(b.String(), "\n")
}

func cut(s string, n int) string {
	if lipgloss.Width(s) <= n {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > n {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

func (e Entry) line() []string {
	return []string{e.Time.Local().Format("15:04:05"), fmt.Sprint(e.Status), e.Method, e.Service, fmt.Sprintf("%.1f ms", e.MS), clean(e.Path)}
}

func logsCmd(ctx context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow, service, n := f.Bool("f", false, ""), f.String("service", "", ""), f.Int("n", 50, "")
	if _, err := parse(f, args); err != nil {
		return err
	}
	c, err := New(envFile)
	if err != nil {
		return err
	}
	last := uint64(0)
	for {
		l, err := c.Logs(ctx, last, *service, *n)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		for i := len(l) - 1; i >= 0; i-- {
			e := l[i].line()
			fmt.Printf("%s  %s  %-6s  %-9s  %9s  %s\n", e[0], e[1], e[2], e[3], e[4], e[5])
			last = max(last, l[i].ID)
		}
		if !*follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
}

func updateCmd(ctx context.Context, _ string, args []string) error {
	f := flag.NewFlagSet("update", flag.ContinueOnError)
	check, tag := f.Bool("check", false, ""), f.String("version", "", "")
	if _, err := parse(f, args); err != nil {
		return err
	}
	find := release.Latest
	if *tag != "" {
		find = func(ctx context.Context) (*release.Release, error) { return release.Tagged(ctx, *tag) }
	}
	r, err := find(ctx)
	if err != nil {
		return err
	}
	if *tag == "" && !release.Newer(r.Tag, release.Version) {
		fmt.Println("GoatBase", release.Version, "is up to date.")
		return nil
	}
	if *check {
		fmt.Printf("GoatBase %s is available, this is %s.\n%s\n", r.Tag, release.Version, r.URL)
		return nil
	}
	if release.InContainer() {
		return errors.New("this server runs in a container; run \"sh update.sh\" in the project folder instead")
	}
	path, err := os.Executable()
	if err != nil {
		return err
	}
	fmt.Println("Downloading GoatBase", r.Tag)
	if err := release.Install(ctx, r, path); err != nil {
		return err
	}
	fmt.Printf("Updated %s from %s to %s. Restart the server to use it.\n", path, release.Version, r.Tag)
	return nil
}
