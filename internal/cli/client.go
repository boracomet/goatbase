// Package cli manages a running server from the terminal: single commands and
// a full-screen view. Both use the server's own HTTP API.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"goatbase/internal/config"
)

// Client talks to one server with the keys of its .env file.
type Client struct {
	cfg *config.Config
	env string // path of the .env file
	url string
}

func New(envFile string) (*Client, error) {
	if _, err := os.Stat(envFile); err != nil && os.Getenv("JWT_SECRET") == "" {
		return nil, fmt.Errorf("%s does not exist; run \"goatbase init\" first, or name the file with -env", envFile)
	}
	cfg, err := config.Load(envFile)
	if err != nil {
		return nil, err
	}
	u := strings.TrimRight(os.Getenv("GOATBASE_URL"), "/")
	if u == "" {
		if u = cfg.Listen; strings.HasPrefix(u, ":") {
			u = "127.0.0.1" + u
		}
		u = "http://" + strings.Replace(u, "0.0.0.0", "127.0.0.1", 1)
	}
	return &Client{cfg, envFile, u}, nil
}

func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.HasPrefix(path, "/project/") {
		req.SetBasicAuth(c.cfg.DashboardUser, c.cfg.DashboardPass)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	} else {
		req.Header.Set("apikey", c.cfg.ServiceKey)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("no server answers at %s; start it first", c.url)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var e struct{ Message, Msg, Error string }
		json.Unmarshal(b, &e)
		for _, m := range []string{e.Message, e.Msg, e.Error} {
			if m != "" {
				return errors.New(m)
			}
		}
		if res.StatusCode == http.StatusUnauthorized {
			return errors.New("the server refused the login; it may run with an older .env file, restart it")
		}
		return errors.New(res.Status)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

type Status struct {
	Version, Engine, URL string
	Uptime               int
	Memory               int64
	Database             struct {
		Version                       string
		Users, Buckets, Files, Tables int
		Size                          int64
	}
}

func (c *Client) Status(ctx context.Context) (s Status, err error) {
	return s, c.call(ctx, "GET", "/project/default/_/status", nil, &s)
}

type User struct {
	ID        string     `json:"id"`
	Email     string     `json:"email"`
	Phone     string     `json:"phone"`
	CreatedAt time.Time  `json:"created_at"`
	LastLogin *time.Time `json:"last_sign_in_at"`
	Confirmed *time.Time `json:"confirmed_at"`
	Banned    *time.Time `json:"banned_until"`
	Anonymous bool       `json:"is_anonymous"`
}

func (u User) Name() string {
	for _, n := range []string{u.Email, u.Phone} {
		if n != "" {
			return n
		}
	}
	return "anonymous"
}

func (u User) State() string {
	switch {
	case u.Banned != nil && u.Banned.After(time.Now()):
		return "banned"
	case u.Anonymous:
		return "anonymous"
	case u.Confirmed == nil:
		return "unconfirmed"
	}
	return "active"
}

const usersPage = 200

// Users returns one page, the newest first; q searches in address and phone.
func (c *Client) Users(ctx context.Context, q string, page int) ([]User, error) {
	var out struct{ Users []User }
	v := url.Values{"page": {strconv.Itoa(page)}, "per_page": {strconv.Itoa(usersPage)}}
	err := c.call(ctx, "GET", "/auth/v1/admin/users?"+v.Encode(), nil, &out)
	if q == "" || err != nil {
		return out.Users, err
	}
	var l []User
	for _, u := range out.Users {
		if q = strings.ToLower(q); strings.Contains(strings.ToLower(u.Email+" "+u.Phone+" "+u.ID), q) {
			l = append(l, u)
		}
	}
	return l, nil
}

// Find looks a user up by id or exact address.
func (c *Client) Find(ctx context.Context, who string) (*User, error) {
	for page := 1; ; page++ {
		l, err := c.Users(ctx, "", page)
		if err != nil {
			return nil, err
		}
		for i := range l {
			if u := &l[i]; u.ID == who || who != "" && (strings.EqualFold(u.Email, who) || u.Phone == strings.TrimPrefix(who, "+")) {
				return u, nil
			}
		}
		if len(l) < usersPage {
			return nil, fmt.Errorf("there is no user %q", who)
		}
	}
}

func (c *Client) AddUser(ctx context.Context, email, password string) error {
	return c.call(ctx, "POST", "/auth/v1/admin/users", map[string]any{"email": email, "password": password, "email_confirm": true}, nil)
}

func (c *Client) SetPassword(ctx context.Context, id, password string) error {
	return c.call(ctx, "PUT", "/auth/v1/admin/users/"+url.PathEscape(id), map[string]any{"password": password}, nil)
}

func (c *Client) Ban(ctx context.Context, id string, on bool) error {
	d := "none"
	if on {
		d = "876000h"
	}
	return c.call(ctx, "PUT", "/auth/v1/admin/users/"+url.PathEscape(id), map[string]any{"ban_duration": d}, nil)
}

func (c *Client) DeleteUser(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/auth/v1/admin/users/"+url.PathEscape(id), nil, nil)
}

type Result struct {
	Columns []string
	Rows    [][]*string
	Tag     string
	MS      int
	Cut     bool
}

func (c *Client) SQL(ctx context.Context, sql string) (r Result, err error) {
	return r, c.call(ctx, "POST", "/project/default/_/query", map[string]any{"sql": sql, "role": "postgres"}, &r)
}

type Entry struct {
	ID                        uint64
	Time                      time.Time
	Service, Method, Path, IP string
	Status                    int
	MS                        float64
}

// Logs returns requests after an id, the newest first.
func (c *Client) Logs(ctx context.Context, after uint64, service string, n int) ([]Entry, error) {
	var out struct {
		Enabled bool
		Entries []Entry
	}
	v := url.Values{"after": {strconv.FormatUint(after, 10)}, "service": {service}, "limit": {strconv.Itoa(n)}}
	err := c.call(ctx, "GET", "/project/default/_/entries?"+v.Encode(), nil, &out)
	if err == nil && !out.Enabled {
		err = errors.New("logging is off: GOATBASE_LOGS is 0")
	}
	return out.Entries, err
}
