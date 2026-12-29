package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gobibase/internal/jwt"
)

// clientError is an error with the words of the original's error catalog. An
// empty code is not shown to the client.
type clientError struct{ code, msg string }

func (e *clientError) Error() string {
	if e.code == "" {
		return e.msg
	}
	return e.code + ": " + e.msg
}

var (
	errMalformed   = &clientError{"MalformedJWT", "The token provided is not a valid JWT"}
	errSigner      = &clientError{"JwtSignerError", "Failed to generate JWT signer, check your JWT secret or JWKS configuration"}
	errSignature   = &clientError{"JwtSignatureError", "Failed to validate JWT signature"}
	errClaims      = &clientError{"InvalidJWTToken", "Fields `role` and `exp` are required in JWT"}
	errPool        = &clientError{"IncreaseConnectionPool", "Please increase your connection pool size"}
	errPartition   = &clientError{"MissingPartition", "Realtime was unable to find the expected messages partition"}
	errUnavailable = &clientError{"UnableToConnectToProject", "Realtime was unable to connect to the project database"}
	errPolicy      = &clientError{"RlsPolicyError", "The RLS policies of realtime.messages failed"}
	errUnknown     = &clientError{"", "Unknown Error on Channel"}
)

func errInvalidClaim(name string) *clientError {
	return &clientError{"InvalidJWTToken", "JWT claim `" + name + "` is invalid"}
}

// identity is who a token stands for.
type identity struct {
	claims    map[string]any
	role, sub string
	exp       time.Time
}

// verify checks a token like the original does: without clock skew, and with
// its error messages.
func (s *server) verify(token string) (*identity, *clientError) {
	if t, err := url.PathUnescape(token); err == nil {
		token = t
	}
	token = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, token)

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errMalformed
	}
	var header, claims map[string]any
	for i, v := range []*map[string]any{&header, &claims} {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[i], "="))
		if err != nil || json.Unmarshal(b, v) != nil || *v == nil {
			return nil, errMalformed
		}
	}
	switch header["alg"] {
	case "HS256", "ES256", "RS256", "EdDSA":
	default:
		return nil, errSigner
	}
	verified, err := s.jwt.Verify(token)
	switch {
	case err == nil:
		claims = verified
	case errors.Is(err, gojwt.ErrTokenUnverifiable):
		return nil, errSigner
	case errors.Is(err, jwt.ErrExpired), errors.Is(err, gojwt.ErrTokenInvalidClaims):
	default:
		return nil, errSignature
	}

	id := &identity{claims: claims}
	if v, ok := claims["exp"]; ok {
		exp, ok := number(v)
		if !ok {
			return nil, errInvalidClaim("exp")
		}
		id.exp = time.Unix(int64(math.Round(exp)), 0)
		if now := time.Now().Unix(); id.exp.Unix() <= now {
			return nil, &clientError{"InvalidJWTToken", fmt.Sprintf("Token has expired %d seconds ago", now-id.exp.Unix())}
		}
	}
	if v, ok := claims["iat"]; ok {
		if _, ok := number(v); !ok {
			return nil, errInvalidClaim("iat")
		}
	}
	if err != nil {
		return nil, errInvalidClaim("nbf")
	}
	role, hasRole := claims["role"]
	if _, hasExp := claims["exp"]; !hasRole || !hasExp {
		return nil, errClaims
	}
	id.role, _ = role.(string)
	id.sub, _ = claims["sub"].(string)
	return id, nil
}

func number(v any) (float64, bool) {
	switch v := v.(type) {
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case float64:
		return v, true
	}
	return 0, false
}

// policy is the result of an RLS check, which is only made when needed.
type policy int8

const (
	unchecked policy = iota
	allowed
	denied
)

// authorize asks the policies on realtime.messages what the identity may do
// with the topic. The function rolls its probe rows back itself.
func (s *server) authorize(ctx context.Context, id *identity, headers json.RawMessage, topic string, read, write []string) (r, w []policy, cerr *clientError) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if s.lite != nil {
		return s.liteAuthorize(ctx, id, topic, read, write)
	}
	var readAllowed, writeAllowed []bool
	if read == nil {
		read = []string{}
	}
	if write == nil {
		write = []string{}
	}
	var sub *string
	if id.sub != "" {
		sub = &id.sub
	}
	err := s.pool.QueryRow(ctx, `SELECT read_allowed, write_allowed FROM realtime.authorize(
		role_name => $1, topic_name => $2, claims => $3, sub => $4, headers => $5, read_extensions => $6, write_extensions => $7)`,
		id.role, topic, string(encode(id.claims)), sub, string(headers), read, write).Scan(&readAllowed, &writeAllowed)
	if err != nil {
		var pe *pgconn.PgError
		switch {
		case errors.As(err, &pe) && pe.Code == "23514" && strings.HasPrefix(pe.TableName, "messages"):
			return nil, nil, errPartition
		case errors.As(err, &pe) && pe.Code == "57014":
			return nil, nil, &clientError{"QueryCanceled", pe.Message}
		case errors.As(err, &pe):
			s.log.Warn("realtime authorization failed", "topic", topic, "error", err)
			return nil, nil, errPolicy
		case errors.Is(err, context.DeadlineExceeded):
			return nil, nil, errPool
		default:
			s.log.Warn("realtime authorization failed", "error", err)
			return nil, nil, errUnavailable
		}
	}
	conv := func(in []bool) []policy {
		out := make([]policy, len(in))
		for i, ok := range in {
			out[i] = denied
			if ok {
				out[i] = allowed
			}
		}
		return out
	}
	r, w = conv(readAllowed), conv(writeAllowed)
	if len(r) != len(read) || len(w) != len(write) {
		return nil, nil, errUnknown
	}
	return r, w, nil
}

// xHeaders returns the x- headers as the JSON that policies can read.
func xHeaders(h http.Header) json.RawMessage {
	m := map[string]string{}
	for k, v := range h {
		if k = strings.ToLower(k); strings.HasPrefix(k, "x-") {
			m[k] = strings.Join(v, ", ")
		}
	}
	return encode(m)
}
