// Command bench measures a running server over HTTP, the way an app uses it.
// It knows nothing about GoatBase: any server with the same API will do.
//
//	go run ./bench -url http://localhost:8000 -anon <key> -secret <key>
//
// bench/README.md tells how the published numbers were made.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	perUser = 1000
	users   = 10
)

var (
	base    = flag.String("url", "http://localhost:8000", "address of the server")
	anon    = flag.String("anon", "", "publishable (anon) key")
	secret  = flag.String("secret", "", "secret (service_role) key")
	workers = flag.Int("c", 32, "requests at the same time")
	length  = flag.Duration("d", 5*time.Second, "time for each test")
	rounds  = flag.Int("rounds", 3, "how often to run each test; the median counts")
	client  *http.Client
)

type user struct{ id, mail, token string }

func call(method, path, key, token, kind string, body []byte) ([]byte, error) {
	req, err := http.NewRequest(method, *base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("apikey", key)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", kind)
		req.Header.Set("Prefer", "return=minimal")
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode >= 300 {
		err = fmt.Errorf("%s %s: %s %.200s", method, path, res.Status, b)
	}
	return b, err
}

func must(method, path, key, token string, body any) []byte {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	r, err := call(method, path, key, token, "application/json", b)
	if err != nil {
		log.Fatal(err)
	}
	return r
}

const password = "bench-password-1"

func login(mail string) ([]byte, error) {
	return call("POST", "/auth/v1/token?grant_type=password", *anon, "", "application/json", []byte(`{"email":"`+mail+`","password":"`+password+`"}`))
}

type result struct {
	Name     string  `json:"name"`
	Rate     float64 `json:"rate"` // requests in one second
	P50, P99 float64 // milliseconds
	Errors   int
}

func measure(name string, f func() error) result {
	var mu sync.Mutex
	var all []time.Duration
	var first error
	errs := 0
	begin := time.Now()
	end := begin.Add(*length)
	var wg sync.WaitGroup
	for range *workers {
		wg.Go(func() {
			var own []time.Duration
			bad := 0
			var e error
			for time.Now().Before(end) {
				t := time.Now()
				if err := f(); err != nil {
					bad, e = bad+1, err
					continue
				}
				own = append(own, time.Since(t))
			}
			mu.Lock()
			defer mu.Unlock()
			all, errs = append(all, own...), errs+bad
			if e != nil {
				first = e
			}
		})
	}
	wg.Wait()
	took := time.Since(begin).Seconds()
	if first != nil {
		log.Println(name, first)
	}
	if len(all) == 0 {
		return result{Name: name, Errors: errs}
	}
	slices.Sort(all)
	ms := func(q float64) float64 { return float64(all[int(q*float64(len(all)-1))].Microseconds()) / 1000 }
	return result{name, float64(len(all)) / took, ms(.5), ms(.99), errs}
}

func main() {
	flag.Parse()
	client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: *workers, MaxConnsPerHost: *workers}}
	run := fmt.Sprint(time.Now().UnixNano())
	var us []user
	for i := range users {
		u := user{mail: fmt.Sprintf("bench-%s-%d@example.com", run, i)}
		must("POST", "/auth/v1/admin/users", *secret, "", map[string]any{"email": u.mail, "password": password, "email_confirm": true})
		b, err := login(u.mail)
		if err != nil {
			log.Fatal(err)
		}
		var s struct {
			AccessToken string `json:"access_token"`
			User        struct{ ID string }
		}
		json.Unmarshal(b, &s)
		u.id, u.token = s.User.ID, s.AccessToken
		var rows []map[string]any
		for n := range perUser {
			rows = append(rows, map[string]any{"id": i*perUser + n + 1, "user_id": u.id, "title": strings.Repeat("a note ", 8), "done": n%2 == 0})
		}
		if i == 0 {
			must("DELETE", "/rest/v1/bench_items?id=gt.0", *secret, "", nil)
		}
		must("POST", "/rest/v1/bench_items", *secret, "", rows)
		us = append(us, u)
	}
	bucket := "bench-" + run
	must("POST", "/storage/v1/bucket", *secret, "", map[string]any{"id": bucket, "name": bucket, "public": true})
	if _, err := call("POST", "/storage/v1/object/"+bucket+"/file.bin", *secret, "", "application/octet-stream", bytes.Repeat([]byte("goat"), 25<<10)); err != nil {
		log.Fatal(err)
	}

	some := func() (int, user) { i := rand.IntN(users); return i, us[i] }
	expect := func(b []byte, err error, rows int) error {
		if err == nil && bytes.Count(b, []byte(`"title"`)) != rows {
			err = fmt.Errorf("want %d rows, got %.200s", rows, b)
		}
		return err
	}
	tests := []struct {
		name string
		f    func() error
	}{
		{"Read one row", func() error {
			i, u := some()
			b, err := call("GET", fmt.Sprintf("/rest/v1/bench_items?select=*&id=eq.%d", i*perUser+rand.IntN(perUser)+1), *anon, u.token, "", nil)
			return expect(b, err, 1)
		}},
		{"List 20 rows", func() error {
			_, u := some()
			b, err := call("GET", "/rest/v1/bench_items?select=*&order=id.desc&limit=20", *anon, u.token, "", nil)
			return expect(b, err, 20)
		}},
		{"Insert a row", func() error {
			_, u := some()
			_, err := call("POST", "/rest/v1/bench_items", *anon, u.token, "application/json", fmt.Appendf(nil, `{"id":%d,"user_id":%q,"title":"new","done":false}`, 1e6+rand.Int64N(1<<52), u.id))
			return err
		}},
		{"Sign in", func() error { _, u := some(); _, err := login(u.mail); return err }},
		{"Download 100 KB", func() error {
			b, err := call("GET", "/storage/v1/object/public/"+bucket+"/file.bin", *anon, "", "", nil)
			if err == nil && len(b) != 100<<10 {
				err = fmt.Errorf("got %d bytes", len(b))
			}
			return err
		}},
	}
	for _, t := range tests { // caches and connections of both sides
		for range 50 {
			if err := t.f(); err != nil {
				log.Fatal(t.name, ": ", err)
			}
		}
	}
	runs := make([][]result, len(tests))
	for range *rounds {
		for i, t := range tests {
			runs[i] = append(runs[i], measure(t.name, t.f))
		}
	}
	var out []result
	for _, r := range runs {
		slices.SortFunc(r, func(a, b result) int { return int(a.Rate*10) - int(b.Rate*10) })
		out = append(out, r[len(r)/2])
	}
	e := json.NewEncoder(os.Stdout)
	for _, r := range out {
		e.Encode(r)
	}
	must("DELETE", "/storage/v1/object/"+bucket+"/file.bin", *secret, "", nil)
	must("DELETE", "/storage/v1/bucket/"+bucket, *secret, "", nil)
	for _, u := range us {
		must("DELETE", "/rest/v1/bench_items?user_id=eq."+u.id, *secret, "", nil)
		must("DELETE", "/auth/v1/admin/users/"+u.id, *secret, "", nil)
	}
}
