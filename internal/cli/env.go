package cli

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

func secret(bytes int) string {
	b := make([]byte, bytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// apiKey has the form that client libraries expect: a random part and a
// checksum.
func apiKey(prefix string) string {
	b := make([]byte, 17)
	rand.Read(b)
	k := prefix + base64.RawURLEncoding.EncodeToString(b)[:22]
	sum := sha256.Sum256([]byte("goatbase|" + k))
	return k + "_" + base64.RawURLEncoding.EncodeToString(sum[:])[:8]
}

var plain = regexp.MustCompile(`^[A-Za-z0-9._~+/=:@-]+$`)

// SetEnv changes values in an .env file and keeps everything else in it. The
// file is rewritten in place, so its owner and mode stay the same.
func SetEnv(path string, values [][2]string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	for _, kv := range values {
		if !plain.MatchString(kv[1]) {
			return fmt.Errorf("%s may only have letters, digits and . _ ~ + / = : @ -", kv[0])
		}
		found := false
		for i, l := range lines {
			if k, _, ok := strings.Cut(l, "="); ok && strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(k), "export ")) == kv[0] {
				lines[i], found = kv[0]+"="+kv[1], true
			}
		}
		if !found {
			lines = append(lines, kv[0]+"="+kv[1])
		}
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// ResetDashboard stores a new dashboard password; an empty one is made up.
func (c *Client) ResetDashboard(password string) (string, error) {
	if password == "" {
		password = secret(12)
	}
	if len(password) < 8 {
		return "", errors.New("the password needs at least 8 characters")
	}
	return password, SetEnv(c.env, [][2]string{{"DASHBOARD_PASSWORD", password}})
}

// RotateKeys stores new publishable and secret keys.
func (c *Client) RotateKeys() (publishable, private string, err error) {
	if c.cfg.PublishableKey == "" {
		return "", "", errors.New("this project has only the older anon and service_role keys, which follow from JWT_SECRET")
	}
	publishable, private = apiKey("sb_publishable_"), apiKey("sb_secret_")
	return publishable, private, SetEnv(c.env, [][2]string{{"GOATBASE_PUBLISHABLE_KEY", publishable}, {"GOATBASE_SECRET_KEY", private}})
}

func hs256(claims, key string) string {
	enc := base64.RawURLEncoding.EncodeToString
	s := enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(claims))
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(s))
	return s + "." + enc(m.Sum(nil))
}
