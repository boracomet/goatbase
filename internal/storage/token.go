package storage

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"gobibase/internal/jwt"
)

var b64 = base64.RawURLEncoding

// The messages below are those of jose, which clients get to see.
const (
	msgMalformed = "Invalid Compact JWS"
	msgSignature = "signature verification failed"
	msgExpired   = `"exp" claim timestamp check failed`
)

// tokenPayload returns the claims exactly as signed.
func tokenPayload(token string) (raw []byte, claims map[string]any, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, nil, errors.New(msgMalformed)
	}
	raw, e := b64.DecodeString(parts[1])
	if e != nil || json.Unmarshal(raw, &claims) != nil || claims == nil {
		return nil, nil, errors.New(msgMalformed)
	}
	return raw, claims, nil
}

func checkTimes(claims map[string]any) error {
	now := float64(time.Now().Unix())
	if v, ok := claims["nbf"].(float64); ok && v > now {
		return errors.New(`"nbf" claim timestamp check failed`)
	}
	if v, ok := claims["exp"].(float64); ok && v <= now {
		return errors.New(msgExpired)
	}
	return nil
}

// authenticate resolves an access token to the identity it stands for.
func (s *Server) authenticate(token string) (identity, error) {
	raw, claims, err := tokenPayload(token)
	if err != nil {
		return identity{}, err
	}
	if _, err := s.verifier.Verify(token); err != nil {
		if errors.Is(err, jwt.ErrExpired) {
			return identity{}, errors.New(msgExpired)
		}
		if strings.Contains(err.Error(), "signing method") {
			return identity{}, errors.New(`"alg" (Algorithm) Header Parameter value not allowed`)
		}
		return identity{}, errors.New(msgSignature)
	}
	if err := checkTimes(claims); err != nil {
		return identity{}, err
	}
	id := identity{jwt: token, claims: string(raw), role: "anon"}
	if r, _ := claims["role"].(string); r != "" {
		id.role = r
	}
	if sub, ok := claims["sub"].(string); ok {
		id.sub, id.owner = sub, &sub
	}
	return id, nil
}

func (s *Server) hs256(signingInput string) string {
	m := hmac.New(sha256.New, []byte(s.cfg.JWTSecret))
	m.Write([]byte(signingInput))
	return b64.EncodeToString(m.Sum(nil))
}

// signURL issues a signed URL token. claims must marshal in the order the
// original writes them.
func (s *Server) signURL(claims any) string {
	in := b64.EncodeToString([]byte(`{"alg":"HS256"}`)) + "." + b64.EncodeToString(encodeJSON(claims))
	return in + "." + s.hs256(in)
}

type downloadClaims struct {
	Transformations string `json:"transformations,omitempty"`
	Format          string `json:"format,omitempty"`
	URL             string `json:"url"`
	Scope           string `json:"scope"`
	VersionID       string `json:"versionId,omitempty"`
	Iat             int64  `json:"iat"`
	Exp             int64  `json:"exp"`
}

type uploadClaims struct {
	Owner  *string `json:"owner,omitempty"`
	URL    string  `json:"url"`
	Upsert bool    `json:"upsert"`
	Scope  string  `json:"scope"`
	Iat    int64   `json:"iat"`
	Exp    int64   `json:"exp"`
}

type signedToken struct {
	url, transformations, format string
	version, owner               *string
	upsert                       bool
	exp                          time.Time
}

const (
	scopeDownload = "download"
	scopeUpload   = "upload"
)

// verifyURL checks a signed URL token for one object and one kind of use.
func (s *Server) verifyURL(token, path, scope string) (*signedToken, error) {
	bad := func(msg string) error { return newErr(400, "InvalidJWT", "", msg) }
	_, claims, err := tokenPayload(token)
	if err != nil {
		return nil, bad(err.Error())
	}
	dot := strings.LastIndexByte(token, '.')
	var head struct{ Alg string }
	h, _ := b64.DecodeString(token[:strings.IndexByte(token, '.')])
	_ = json.Unmarshal(h, &head)
	if head.Alg != "HS256" {
		return nil, bad(`"alg" (Algorithm) Header Parameter value not allowed`)
	}
	if !hmac.Equal([]byte(s.hs256(token[:dot])), []byte(token[dot+1:])) {
		return nil, bad(msgSignature)
	}
	if err := checkTimes(claims); err != nil {
		return nil, bad(err.Error())
	}
	got, scoped := claims["scope"]
	_, uploads := claims["upsert"]
	// Tokens from before scopes existed: only upload ones carry upsert.
	if !(got == scope || (!scoped && uploads == (scope == scopeUpload))) {
		return nil, errInvalidSignature("Token is not scoped for " + scope)
	}
	if claims["url"] != path {
		return nil, errInvalidSignature("")
	}
	exp, ok := claims["exp"].(float64)
	if !ok || math.Abs(exp) > 1e12 {
		return nil, errInvalidSignature("")
	}
	t := &signedToken{url: path, exp: time.Unix(int64(exp), 0)}
	t.transformations, _ = claims["transformations"].(string)
	t.format, _ = claims["format"].(string)
	t.upsert, _ = claims["upsert"].(bool)
	if v, ok := claims["versionId"].(string); ok {
		t.version = &v
	}
	if v, ok := claims["owner"].(string); ok {
		t.owner = &v
	}
	return t, nil
}
