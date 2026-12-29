package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Init writes an .env file with new secrets for a server on SQLite.
func Init(path string, port int) (password string, err error) {
	jwt, now := secret(32), time.Now().Unix()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	pub, err := key.PublicKey.Bytes() // 4, X, Y
	if err != nil {
		return "", err
	}
	d, err := key.Bytes()
	if err != nil {
		return "", err
	}
	enc, id := base64.RawURLEncoding.EncodeToString, secret(16)
	oct := map[string]any{"kty": "oct", "k": enc([]byte(jwt)), "alg": "HS256"}
	ec := func(ops ...string) map[string]any {
		return map[string]any{"kty": "EC", "kid": id, "use": "sig", "key_ops": ops, "alg": "ES256", "ext": true, "crv": "P-256", "x": enc(pub[1:33]), "y": enc(pub[33:])}
	}
	private, public := ec("sign", "verify"), ec("verify")
	private["d"] = enc(d)
	keys, _ := json.Marshal([]any{private, oct})
	jwks, _ := json.Marshal(map[string]any{"keys": []any{public, oct}})
	claims := func(role string) string {
		return fmt.Sprintf(`{"role":%q,"iss":"goatbase","iat":%d,"exp":%d}`, role, now, now+5*365*24*3600)
	}
	var signErr error
	es256 := func(role string) string {
		s := enc([]byte(`{"alg":"ES256","typ":"JWT","kid":"`+id+`"}`)) + "." + enc([]byte(claims(role)))
		h := sha256.Sum256([]byte(s))
		r, v, err := ecdsa.Sign(rand.Reader, key, h[:])
		if err != nil {
			signErr = err
			return ""
		}
		return s + "." + enc(append(r.FillBytes(make([]byte, 32)), v.FillBytes(make([]byte, 32))...))
	}
	password = secret(12)
	url := "http://localhost:" + strconv.Itoa(port)
	out := strings.NewReplacer(
		"{url}", url, "{port}", strconv.Itoa(port), "{password}", password, "{jwt}", jwt,
		"{anon}", hs256(claims("anon"), jwt), "{service}", hs256(claims("service_role"), jwt),
		"{publishable}", apiKey("sb_publishable_"), "{secret}", apiKey("sb_secret_"),
		"{anon2}", es256("anon"), "{service2}", es256("service_role"), "{keys}", string(keys), "{jwks}", string(jwks),
	).Replace(`# GoatBase. Keep this file secret: it holds the keys of the project.

# sqlite: one file, nothing else to install. postgres needs the POSTGRES_* settings.
GOATBASE_DB=sqlite
GOATBASE_DATA_DIR=./data
# Only this computer can connect; use :{port} to open it to the network.
GOATBASE_LISTEN=127.0.0.1:{port}

# The address that browsers use, and the address of your app.
GOATBASE_PUBLIC_URL={url}
SITE_URL=http://localhost:3000

# Login of the dashboard
DASHBOARD_USERNAME=goatbase
DASHBOARD_PASSWORD={password}

# API keys. The publishable key may be in a browser, the secret key may not.
GOATBASE_PUBLISHABLE_KEY={publishable}
GOATBASE_SECRET_KEY={secret}

# Signing keys, and the older form of the API keys
JWT_SECRET={jwt}
ANON_KEY={anon}
SERVICE_ROLE_KEY={service}
ANON_KEY_ASYMMETRIC={anon2}
SERVICE_ROLE_KEY_ASYMMETRIC={service2}
JWT_KEYS={keys}
JWT_JWKS={jwks}

# Without a mail server new users are confirmed at once.
ENABLE_EMAIL_AUTOCONFIRM=true
SMTP_HOST=
`)
	if signErr != nil {
		return "", signErr
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("%s exists already; nothing was changed", path)
	} else if err != nil {
		return "", err
	}
	_, err = f.WriteString(out)
	return password, errors.Join(err, f.Close())
}
