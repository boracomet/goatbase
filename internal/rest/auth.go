package rest

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"goatbase/internal/jwt"
)

type identity struct {
	role   string
	claims map[string]any
	authed bool // not the anonymous role
}

// authenticate never falls back to the anonymous role when a token is sent.
func authenticate(o *options, v *jwt.Verifier, header string) (identity, *apiError) {
	claims := map[string]any{}
	if token, ok := bearer(header); ok {
		if token == "" {
			return identity{}, errJWT(401, "PGRST301", "Empty JWT is sent in Authorization header")
		}
		if n := strings.Count(token, ".") + 1; n != 3 {
			return identity{}, errJWT(401, "PGRST301", "Expected 3 parts in JWT; got "+strconv.Itoa(n))
		}
		c, err := v.Verify(token)
		signed := err == nil || errors.Is(err, jwt.ErrExpired) || errors.Is(err, gojwt.ErrTokenInvalidClaims)
		if err != nil {
			c = decodeClaims(token)
		}
		if signed {
			if msg := checkClaims(c, o.audience, time.Now()); msg != "" {
				return identity{}, errJWT(401, "PGRST303", msg)
			}
		}
		// With a good signature checkClaims has the last word: it allows
		// {"exp":null}, which the library does not.
		if err != nil && !errors.Is(err, gojwt.ErrTokenInvalidClaims) {
			return identity{}, tokenError(token, err)
		}
		claims = c
	}
	id := identity{role: o.anonRole, claims: claims}
	switch r := claims["role"].(type) {
	case nil:
		if _, set := claims["role"]; set {
			id.role = "null"
		}
	case string:
		id.role = r
	default:
		id.role = string(toJSON(r))
	}
	id.authed = id.role != o.anonRole
	return id, nil
}

func bearer(h string) (string, bool) {
	scheme, rest, _ := strings.Cut(h, " ")
	if !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	return strings.TrimLeft(rest, " \t"), true
}

// tokenError explains a rejected token like the library PostgREST uses.
func tokenError(token string, err error) *apiError {
	parts := strings.Split(token, ".")
	object := func(s string) (m map[string]any, decoded bool) {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			return nil, false
		}
		json.Unmarshal(b, &m)
		return m, true
	}
	head, _ := object(parts[0])
	alg, _ := head["alg"].(string)
	fail := func(msg, details string) *apiError {
		e := errJWT(401, "PGRST301", msg)
		e.Details = nullable(details)
		return e
	}
	switch {
	case alg == "none":
		return fail("Wrong or unsupported encoding algorithm", "JWT is unsecured but expected 'alg' was not 'none'")
	case alg == "" || !slices.Contains(signingAlgs, alg):
		return fail("JWT cryptographic operation failed", "")
	}
	if claims, ok := object(parts[1]); ok && claims == nil {
		return errJWT(401, "PGRST303", "Parsing claims failed")
	}
	if errors.Is(err, gojwt.ErrTokenMalformed) {
		return fail("JWT cryptographic operation failed", "")
	}
	if errors.Is(err, gojwt.ErrTokenUnverifiable) || !slices.Contains(verifiedAlgs, alg) {
		return fail("No suitable key or wrong key type", "No suitable key was found to decode the JWT")
	}
	return fail("No suitable key or wrong key type", "None of the keys was able to decode the JWT")
}

var verifiedAlgs = []string{"HS256", "RS256", "ES256", "EdDSA"}

var signingAlgs = []string{"HS256", "HS384", "HS512", "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA"}

func decodeClaims(token string) map[string]any {
	c := map[string]any{}
	if p := strings.Split(token, "."); len(p) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(p[1]); err == nil {
			d := json.NewDecoder(strings.NewReader(string(b)))
			d.UseNumber()
			d.Decode(&c)
		}
	}
	return c
}

// checkClaims returns the message of the first claim that fails.
func checkClaims(c map[string]any, audience string, now time.Time) string {
	const skew = 30
	t := now.Unix()
	for _, k := range []struct {
		name, msg string
		bad       func(int64) bool
	}{
		{"exp", "JWT expired", func(n int64) bool { return t-skew > n }},
		{"nbf", "JWT not yet valid", func(n int64) bool { return t+skew < n }},
		{"iat", "JWT issued at future", func(n int64) bool { return t+skew < n }},
	} {
		v := c[k.name]
		if v == nil {
			continue
		}
		n, ok := v.(json.Number)
		if !ok {
			return "The JWT '" + k.name + "' claim must be a number"
		}
		// Fractions count as zero, as in PostgREST.
		i, err := n.Int64()
		if f, e := n.Float64(); err != nil && e == nil && f == math.Trunc(f) && math.Abs(f) < 1<<62 {
			i = int64(f)
		}
		if k.bad(i) {
			return k.msg
		}
	}
	const audType = "The JWT 'aud' claim must be a string or an array of strings"
	matches := func(s string) bool { return audience == "" || s == audience }
	switch a := c["aud"].(type) {
	case nil:
	case string:
		if !matches(a) {
			return "JWT not in audience"
		}
	case []any:
		ok := len(a) == 0
		for _, x := range a {
			s, isStr := x.(string)
			if !isStr {
				return audType
			}
			ok = ok || matches(s)
		}
		if !ok {
			return "JWT not in audience"
		}
	default:
		return audType
	}
	return ""
}
