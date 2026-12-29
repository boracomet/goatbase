// Package jwt verifies the access tokens that Auth issues: HS256 with the
// legacy secret, and ES256/RS256/EdDSA with the keys in JWT_JWKS.
package jwt

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

type Verifier struct {
	secret []byte
	keys   []key
}

type key struct {
	kid, alg string
	pub      any
}

// ErrExpired is returned for a token that is valid except for its expiry.
var ErrExpired = errors.New("JWT expired")

func New(secret, jwks string) (*Verifier, error) {
	v := &Verifier{secret: []byte(secret)}
	if jwks == "" {
		return v, nil
	}
	var set struct {
		Keys []struct{ Kty, Kid, Alg, Crv, X, Y, N, E, K string }
	}
	if err := json.Unmarshal([]byte(jwks), &set); err != nil {
		return nil, fmt.Errorf("JWT_JWKS: %w", err)
	}
	b := func(s string) []byte { d, _ := base64.RawURLEncoding.DecodeString(s); return d }
	n := func(s string) *big.Int { return new(big.Int).SetBytes(b(s)) }
	for _, k := range set.Keys {
		switch {
		case k.Kty == "EC" && k.Crv == "P-256":
			v.keys = append(v.keys, key{k.Kid, "ES256", &ecdsa.PublicKey{Curve: elliptic.P256(), X: n(k.X), Y: n(k.Y)}})
		case k.Kty == "RSA":
			v.keys = append(v.keys, key{k.Kid, "RS256", &rsa.PublicKey{N: n(k.N), E: int(n(k.E).Int64())}})
		case k.Kty == "OKP" && k.Crv == "Ed25519" && len(b(k.X)) == ed25519.PublicKeySize:
			v.keys = append(v.keys, key{k.Kid, "EdDSA", ed25519.PublicKey(b(k.X))})
		case k.Kty == "oct":
			v.keys = append(v.keys, key{k.Kid, "HS256", b(k.K)})
		}
	}
	return v, nil
}

// Verify checks signature, expiry and not-before (30 s of clock skew, like
// PostgREST) and returns the claims with numbers kept as json.Number.
func (v *Verifier) Verify(token string) (map[string]any, error) {
	claims := gojwt.MapClaims{}
	p := gojwt.NewParser(gojwt.WithValidMethods([]string{"HS256", "ES256", "RS256", "EdDSA"}),
		gojwt.WithLeeway(30*time.Second), gojwt.WithJSONNumber())
	_, err := p.ParseWithClaims(token, claims, func(t *gojwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		alg := t.Method.Alg()
		var set gojwt.VerificationKeySet
		for _, k := range v.keys {
			// A key only ever verifies its own algorithm.
			if k.alg == alg && (kid == "" || k.kid == "" || k.kid == kid) {
				set.Keys = append(set.Keys, k.pub)
			}
		}
		if alg == "HS256" && len(v.secret) > 0 {
			set.Keys = append(set.Keys, v.secret)
		}
		if len(set.Keys) == 0 {
			return nil, errors.New("no suitable key was found to decode the JWT")
		}
		return set, nil
	})
	if errors.Is(err, gojwt.ErrTokenExpired) {
		return nil, ErrExpired
	}
	if err != nil {
		return nil, err
	}
	return claims, nil
}
