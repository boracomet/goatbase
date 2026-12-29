package lite

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/badoux/checkmail"
	"github.com/didip/tollbooth/v5"
	"github.com/didip/tollbooth/v5/limiter"
	"github.com/gofrs/uuid"
	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/v2/jwa"

	"gobibase/internal/gotrue"
	"gobibase/internal/gotrue/api"
	"gobibase/internal/gotrue/api/apierrors"
	"gobibase/internal/gotrue/api/apilimiter"
	"gobibase/internal/gotrue/conf"
	"gobibase/internal/gotrue/conf/confload"
	"gobibase/internal/gotrue/crypto"
	"gobibase/internal/gotrue/mailer"
	"gobibase/internal/gotrue/mailer/templatemailer"
	"gobibase/internal/gotrue/models"
	"gobibase/internal/gotrue/security"
	"gobibase/internal/gotrue/tokens"
	"gobibase/internal/gotrue/utilities"
	litedb "gobibase/internal/lite/db"
)

// auth answers /auth/v1 with GoTrue's shapes and error codes.
type auth struct {
	cfg      *conf.GlobalConfiguration
	db       *litedb.DB
	mailer   mailer.Mailer
	limits   *apilimiter.Limiter
	external *url.URL
	mux      *http.ServeMux
}

type authHandler func(w http.ResponseWriter, r *http.Request) error

func newAuth(db *litedb.DB) (*auth, error) {
	if utilities.Version == "" {
		utilities.Version = gotrue.Version
	}
	cfg, err := confload.LoadGlobalFromEnv()
	if err != nil {
		return nil, fmt.Errorf("auth configuration: %w", err)
	}
	// These options restrict who gets in, so they must not be ignored.
	h := &cfg.Hook
	for name, on := range map[string]bool{
		"GOTRUE_HOOK_*": h.CustomAccessToken.Enabled || h.SendEmail.Enabled || h.SendSMS.Enabled || h.BeforeUserCreated.Enabled ||
			h.AfterUserCreated.Enabled || h.PasswordVerificationAttempt.Enabled || h.MFAVerificationAttempt.Enabled,
		"GOTRUE_SECURITY_CAPTCHA_ENABLED": cfg.Security.Captcha.Enabled,
		"GOTRUE_SESSIONS_SINGLE_PER_USER": cfg.Sessions.SinglePerUser,
		"GOTRUE_PASSWORD_HIBP_ENABLED":    cfg.Password.HIBP.Enabled,
		"GOTRUE_SECURITY_DB_ENCRYPTION_*": cfg.Security.DBEncryption.Encrypt,
	} {
		if on {
			return nil, fmt.Errorf("%s is not supported in SQLite mode", name)
		}
	}
	cfg.Mailer.EmailBackgroundSending = false
	a := &auth{cfg: cfg, db: db, limits: apilimiter.New(cfg), mux: http.NewServeMux()}
	a.mailer = templatemailer.FromConfig(cfg, templatemailer.NewCache())
	if a.external, err = url.Parse(cfg.API.ExternalURL); err != nil {
		return nil, err
	}
	a.routes()
	return a, nil
}

func (a *auth) routes() {
	l := a.limits
	h := func(pattern string, f authHandler) {
		a.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := f(w, r); err != nil {
				api.HandleResponseError(authError(err), w, r)
			}
		})
	}
	h("GET /health", func(w http.ResponseWriter, r *http.Request) error {
		return send(w, api.HealthCheckResponse{Version: utilities.Version, Name: "GoTrue", Description: "GoTrue is a user registration and authentication API"})
	})
	h("GET /settings", a.settings)
	h("GET /.well-known/jwks.json", a.jwks)
	h("POST /signup", a.signup)
	h("POST /token", a.token)
	h("POST /recover", a.limit(l.Recover, a.recover))
	h("POST /otp", a.limit(l.Otp, a.otp))
	h("POST /magiclink", a.limit(l.MagicLink, a.otp))
	h("POST /resend", a.limit(l.Resend, a.resend))
	h("GET /verify", a.limit(l.Verify, a.verifyGet))
	h("POST /verify", a.limit(l.Verify, a.verifyPost))
	h("GET /user", a.user(func(w http.ResponseWriter, r *http.Request, c *login) error { return send(w, c.user) }))
	h("PUT /user", a.user(func(w http.ResponseWriter, r *http.Request, c *login) error {
		if err := a.limited(l.User, r); err != nil {
			return err
		}
		return a.updateUser(w, r, c)
	}))
	h("POST /logout", a.user(a.logout))
	h("GET /reauthenticate", a.user(a.reauthenticate))
	h("POST /invite", a.admin(a.invite))
	h("GET /admin/users", a.admin(a.adminList))
	h("POST /admin/users", a.admin(a.adminCreate))
	h("GET /admin/users/{id}", a.admin(a.adminUser(func(w http.ResponseWriter, r *http.Request, u *models.User) error { return send(w, u) })))
	h("PUT /admin/users/{id}", a.admin(a.adminUser(a.adminUpdate)))
	h("DELETE /admin/users/{id}", a.admin(a.adminUser(a.adminDelete)))
	h("POST /admin/generate_link", a.admin(a.generateLink))
	h("GET /authorize", func(w http.ResponseWriter, r *http.Request) error {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Unsupported provider: provider is not enabled")
	})
	for _, p := range []string{"/callback", "/factors", "/passkeys", "/sso", "/oauth", "/admin/sso", "/admin/oauth", "/admin/audit",
		"/admin/custom-providers", "/admin/users/{id}/factors", "/admin/users/{id}/passkeys", "/user/identities", "/user/oauth"} {
		h(p, unsupported)
		h(p+"/", unsupported)
	}
	h("/", func(w http.ResponseWriter, r *http.Request) error {
		http.Error(w, "404 page not found", http.StatusNotFound)
		return nil
	})
}

func unsupported(http.ResponseWriter, *http.Request) error {
	return apierrors.NewHTTPError(http.StatusNotImplemented, apierrors.ErrorCodeFeatureDisabled, "This feature is not supported in SQLite mode")
}

func (a *auth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if p := r.URL.Path; len(p) > 1 && strings.HasSuffix(p, "/") {
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = strings.TrimRight(p, "/"), ""
	}
	a.mux.ServeHTTP(w, r)
}

// authError keeps the errors made for clients and hides the others.
func authError(err error) error {
	var he *apierrors.HTTPError
	var oe *apierrors.OAuthError
	var we *api.WeakPasswordError
	if errors.As(err, &he) || errors.As(err, &oe) || errors.As(err, &we) {
		return err
	}
	slog.Error("auth", "error", err)
	return apierrors.NewInternalServerError("Database error").WithInternalError(err)
}

func send(w http.ResponseWriter, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
	return nil
}

func body(r *http.Request, v any) error {
	b, err := utilities.GetBodyBytes(r)
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return apierrors.NewHTTPError(http.StatusRequestEntityTooLarge, apierrors.ErrorCodeRequestEntityTooLarge, "Request body too large (max %d bytes)", tooBig.Limit)
	}
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not parse request body as JSON: %v", err)
	}
	return nil
}

func (a *auth) limit(l *limiter.Limiter, f authHandler) authHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if err := a.limited(l, r); err != nil {
			return err
		}
		return f(w, r)
	}
}

// limited counts requests per client when GOTRUE_RATE_LIMIT_HEADER is set.
func (a *auth) limited(l *limiter.Limiter, r *http.Request) error {
	if a.cfg.RateLimitHeader == "" {
		return nil
	}
	key, _, _ := strings.Cut(r.Header.Get(a.cfg.RateLimitHeader), ",")
	if key = strings.TrimSpace(key); key != "" && tollbooth.LimitByKeys(l, []string{key}) != nil {
		return apierrors.NewTooManyRequestsError(apierrors.ErrorCodeOverRequestRateLimit, "Request rate limit reached")
	}
	return nil
}

func (a *auth) settings(w http.ResponseWriter, r *http.Request) error {
	return send(w, api.Settings{
		ExternalProviders:            api.ProviderSettings{Email: a.cfg.External.Email.Enabled, AnonymousUsers: a.cfg.External.AnonymousUsers.Enabled},
		DisableSignup:                a.cfg.DisableSignup,
		MailerAutoconfirm:            a.cfg.Mailer.Autoconfirm,
		SmsProvider:                  a.cfg.Sms.Provider,
		SAMLPrivateKeyNextConfigured: a.cfg.SAML.CertificateNext != nil,
	})
}

func (a *auth) jwks(w http.ResponseWriter, r *http.Request) error {
	keys := []any{}
	for _, k := range a.cfg.JWT.Keys {
		if k.PublicKey != nil && k.PublicKey.KeyType() != jwa.OctetSeq {
			keys = append(keys, k.PublicKey)
		}
	}
	w.Header().Set("Cache-Control", "public, max-age=600")
	return send(w, map[string]any{"keys": keys})
}

// login is the user behind an access token.
type login struct {
	user    *models.User
	session *session // nil for a token without session_id
}

var bearerRe = regexp.MustCompile(`^(?:B|b)earer (\S+$)`)

func (a *auth) claims(r *http.Request) (*tokens.AccessTokenClaims, error) {
	m := bearerRe.FindStringSubmatch(r.Header.Get("Authorization"))
	if m == nil {
		return nil, apierrors.NewHTTPError(http.StatusUnauthorized, apierrors.ErrorCodeNoAuthorization, "This endpoint requires a valid Bearer token")
	}
	c := &tokens.AccessTokenClaims{}
	_, err := jwt.NewParser(jwt.WithValidMethods(a.cfg.JWT.ValidMethods)).ParseWithClaims(m[1], c, func(t *jwt.Token) (any, error) {
		if kid, ok := t.Header["kid"].(string); ok {
			if key, err := conf.FindPublicKeyByKid(r.Context(), kid, &a.cfg.JWT); key != nil || err != nil {
				return key, err
			}
		}
		if t.Method == jwt.SigningMethodHS256 {
			return []byte(a.cfg.JWT.Secret), nil
		}
		return nil, fmt.Errorf("unrecognized JWT kid %v for algorithm %v", t.Header["kid"], t.Header["alg"])
	})
	if err != nil {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid JWT: unable to parse or verify signature, %v", err)
	}
	return c, nil
}

func (a *auth) user(f func(http.ResponseWriter, *http.Request, *login) error) authHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		c, err := a.claims(r)
		if err != nil {
			return err
		}
		if c.Subject == "" {
			return apierrors.NewForbiddenError(apierrors.ErrorCodeBadJWT, "invalid claim: missing sub claim")
		}
		id, err := uuid.FromString(c.Subject)
		if err != nil {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJWT, "invalid claim: sub claim must be a UUID")
		}
		l := &login{}
		err = a.db.Read(r.Context(), func(tx *litedb.Tx) (err error) {
			if l.user, err = findUser(tx, "id = ?", id.String()); err != nil {
				return err
			}
			if l.user == nil {
				return apierrors.NewForbiddenError(apierrors.ErrorCodeUserNotFound, "User from sub claim in JWT does not exist")
			}
			if c.SessionId == "" || c.SessionId == uuid.Nil.String() {
				return nil
			}
			if l.session, err = findSession(tx, c.SessionId); err == nil && (l.session == nil || l.session.user != l.user.ID.String()) {
				err = apierrors.NewForbiddenError(apierrors.ErrorCodeSessionNotFound, "Session from session_id claim in JWT does not exist")
			}
			return err
		})
		if err != nil {
			return err
		}
		if l.user.IsBanned() {
			return apierrors.NewForbiddenError(apierrors.ErrorCodeUserBanned, "User is banned")
		}
		return f(w, r, l)
	}
}

func (a *auth) admin(f authHandler) authHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		c, err := a.claims(r)
		if err != nil {
			return err
		}
		if !slices.Contains(a.cfg.JWT.AdminRoles, c.Role) {
			return apierrors.NewForbiddenError(apierrors.ErrorCodeNotAdmin, "User not allowed")
		}
		return f(w, r)
	}
}

func validEmail(s string) (string, error) {
	switch {
	case s == "":
		return "", apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "An email address is required")
	case len(s) > 255:
		return "", apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "An email address is too long")
	}
	if err := checkmail.ValidateFormat(s); err != nil {
		return "", apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Unable to validate email address: %s", err)
	}
	return strings.ToLower(s), nil
}

func (a *auth) checkPassword(pw string) error {
	if len(pw) > api.MaxPasswordLength {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Password cannot be longer than %v characters", api.MaxPasswordLength)
	}
	e := &api.WeakPasswordError{}
	var msg []string
	if c := a.cfg.Password; utf8.RuneCountInString(pw) < c.MinLength {
		e.Reasons = append(e.Reasons, "length")
		msg = append(msg, fmt.Sprintf("Password should be at least %d characters.", c.MinLength))
	}
	for _, set := range a.cfg.Password.RequiredCharacters {
		if set != "" && !strings.ContainsAny(pw, set) {
			e.Reasons = append(e.Reasons, "characters")
			msg = append(msg, fmt.Sprintf("Password should contain at least one character of each: %s.", strings.Join(a.cfg.Password.RequiredCharacters, ", ")))
			break
		}
	}
	if e.Reasons == nil {
		return nil
	}
	e.Message = strings.Join(msg, " ")
	return e
}

func noPhone(phone string) error {
	if phone == "" {
		return nil
	}
	return apierrors.NewBadRequestError(apierrors.ErrorCodePhoneProviderDisabled, "Phone users are not supported in SQLite mode")
}

// pkce is the part of a request that starts a PKCE flow.
type pkce struct {
	Challenge string `json:"code_challenge"`
	Method    string `json:"code_challenge_method"`
}

var challengeRe = regexp.MustCompile("^[a-zA-Z._~0-9-]+$")

func (p pkce) validate() error {
	bad := func(m string) error {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", m)
	}
	switch {
	case p.Challenge == "" && p.Method == "":
		return nil
	case p.Challenge == "" || p.Method == "":
		return bad(api.InvalidPKCEParamsErrorMessage)
	case len(p.Challenge) < api.MinCodeChallengeLength || len(p.Challenge) > api.MaxCodeChallengeLength:
		return bad(fmt.Sprintf("code challenge has to be between %v and %v characters", api.MinCodeChallengeLength, api.MaxCodeChallengeLength))
	case !challengeRe.MatchString(p.Challenge):
		return bad("code challenge can only contain alphanumeric characters, hyphens, periods, underscores and tildes")
	}
	if _, err := models.ParseCodeChallengeMethod(p.Method); err != nil {
		return bad(err.Error())
	}
	return nil
}

type signupParams struct {
	Email    string         `json:"email"`
	Phone    string         `json:"phone"`
	Password string         `json:"password"`
	Data     map[string]any `json:"data"`
	pkce
}

func (a *auth) signup(w http.ResponseWriter, r *http.Request) error {
	var p signupParams
	if err := body(r, &p); err != nil {
		return err
	}
	anonymous := p.Email == "" && p.Phone == ""
	l := a.limits.Signups
	if anonymous {
		if !a.cfg.External.AnonymousUsers.Enabled {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeAnonymousProviderDisabled, "Anonymous sign-ins are disabled")
		}
		l = a.limits.AnonymousSignIns
	}
	if err := a.limited(l, r); err != nil {
		return err
	}
	if a.cfg.DisableSignup {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeSignupDisabled, "Signups not allowed for this instance")
	}
	if anonymous {
		u, err := a.newUser("", "", p.Data)
		if err != nil {
			return err
		}
		u.IsAnonymous, u.AppMetaData = true, models.JSONMap{}
		return a.signIn(w, r, u, new(models.Anonymous), func(tx *litedb.Tx) error { return insertUser(tx, u) })
	}
	if p.Password == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Signup requires a valid password")
	}
	if err := a.checkPassword(p.Password); err != nil {
		return err
	}
	if err := errors.Join(p.validate(), noPhone(p.Phone)); err != nil {
		return err
	}
	if !a.cfg.External.Email.Enabled {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailProviderDisabled, "Email signups are disabled")
	}
	return a.signupEmail(w, r, p)
}

// signupEmail creates the user, or repeats the confirmation of one that was
// never confirmed. An address that is taken gets an answer that does not tell.
func (a *auth) signupEmail(w http.ResponseWriter, r *http.Request, p signupParams) error {
	email, err := validEmail(p.Email)
	if err != nil {
		return err
	}
	u, err := a.signupUser(email, p.Password, p.Data)
	if err != nil {
		return err
	}
	taken := func() error {
		if a.cfg.Mailer.Autoconfirm {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeUserAlreadyExists, "User already registered")
		}
		now := time.Now()
		return send(w, &models.User{ID: uuid.Must(uuid.NewV4()), Aud: u.Aud, Email: u.Email, ConfirmationSentAt: &now, CreatedAt: now, UpdatedAt: now,
			UserMetaData: p.Data, AppMetaData: u.AppMetaData, Identities: []models.Identity{}})
	}
	old, err := a.byEmail(r.Context(), email)
	if err != nil {
		return err
	}
	if old != nil && old.IsConfirmed() {
		return taken()
	}
	if a.cfg.Mailer.Autoconfirm {
		err := a.signIn(w, r, u, new(models.PasswordGrant), func(tx *litedb.Tx) error {
			old, err := findUser(tx, "email = ?", email)
			if err != nil {
				return err
			}
			if old == nil {
				confirm(u)
				return insertUser(tx, u)
			}
			if old.IsConfirmed() {
				return errTaken
			}
			// Whoever signed up before never proved to own the address.
			old.EncryptedPassword, old.UserMetaData = u.EncryptedPassword, u.UserMetaData
			*u = *old
			confirm(u)
			return saveUser(tx, u, clearTokens)
		})
		if errors.Is(err, errTaken) {
			return taken()
		}
		return err
	}
	if old != nil {
		u = old
	}
	m, err := a.mail(r, u, mailer.SignupVerification, p.pkce)
	if err != nil {
		return err
	}
	err = a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		if old == nil {
			if x, err := findUser(tx, "email = ?", email); x != nil || err != nil {
				return errors.Join(err, errTaken)
			}
			if err := insertUser(tx, u); err != nil {
				return err
			}
		}
		return m.store(tx, u)
	})
	if errors.Is(err, errTaken) {
		return taken()
	}
	if err != nil {
		return err
	}
	if u.InvitedAt != nil {
		u.UserMetaData, u.Identities = models.JSONMap{}, []models.Identity{}
	}
	return send(w, u)
}

var errTaken = errors.New("the email address is taken")

// newUser makes a user that is not stored yet.
func (a *auth) newUser(email, password string, data map[string]any) (*models.User, error) {
	u, err := models.NewUser("", email, password, a.cfg.JWT.Aud, nil)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	u.CreatedAt, u.UpdatedAt = now, now
	if password == "" {
		u.EncryptedPassword = nil
	}
	u.Role = a.cfg.JWT.DefaultGroupName
	u.UserMetaData, u.AppMetaData = models.JSONMap{}, models.JSONMap{}
	u.Identities = []models.Identity{}
	merge(&u.UserMetaData, data)
	if email != "" {
		a.addIdentity(u, false)
	}
	return u, nil
}

// signupUser is newUser for people who sign up themselves: their data goes
// into the identity too, but cannot replace its claims.
func (a *auth) signupUser(email, password string, data map[string]any) (*models.User, error) {
	u, err := a.newUser(email, password, data)
	if err != nil {
		return nil, err
	}
	claims := u.Identities[0].IdentityData
	for k, v := range data {
		if _, ok := claims[k]; !ok && k != "phone" {
			claims[k] = v
		}
	}
	for _, k := range []string{"sub", "email", "email_verified", "phone_verified"} {
		u.UserMetaData[k] = claims[k]
	}
	return u, nil
}

// addIdentity adds the email identity of a user.
func (a *auth) addIdentity(u *models.User, verified bool) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	u.Identities = append(u.Identities, models.Identity{
		ID: uuid.Must(uuid.NewV4()), ProviderID: u.ID.String(), UserID: u.ID, Provider: "email", Email: u.Email,
		IdentityData: models.JSONMap{"sub": u.ID.String(), "email": u.GetEmail(), "email_verified": verified, "phone_verified": false},
		LastSignInAt: &now, CreatedAt: now, UpdatedAt: now,
	})
	u.AppMetaData["provider"], u.AppMetaData["providers"] = "email", []string{"email"}
}

// confirm marks the email address as verified.
func confirm(u *models.User) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	u.EmailConfirmedAt, u.ConfirmedAt = &now, &now
	if u.UserMetaData == nil {
		u.UserMetaData = models.JSONMap{}
	}
	u.UserMetaData["email_verified"] = true
}

func (a *auth) token(w http.ResponseWriter, r *http.Request) error {
	grant := r.FormValue("grant_type")
	f := map[string]authHandler{"password": a.passwordGrant, "refresh_token": a.refreshGrant, "pkce": a.pkceGrant}[grant]
	if f == nil {
		if slices.Contains([]string{"id_token", "web3"}, grant) {
			return unsupported(w, r)
		}
		return apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, "unsupported_grant_type")
	}
	return a.limit(a.limits.Token, f)(w, r)
}

func (a *auth) passwordGrant(w http.ResponseWriter, r *http.Request) error {
	var p struct{ Email, Phone, Password string }
	if err := body(r, &p); err != nil {
		return err
	}
	switch {
	case p.Email != "" && p.Phone != "":
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Only an email address or phone number should be provided on login.")
	case p.Phone != "":
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodePhoneProviderDisabled, "Phone logins are disabled")
	case p.Email == "":
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "missing email or phone")
	case !a.cfg.External.Email.Enabled:
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailProviderDisabled, "Email logins are disabled")
	}
	bad := apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, api.InvalidLoginMessage)
	u, err := a.byEmail(r.Context(), strings.ToLower(p.Email))
	if err != nil {
		return err
	}
	if u == nil || !u.HasPassword() {
		return bad
	}
	if u.IsBanned() {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeUserBanned, "User is banned")
	}
	hash := *u.EncryptedPassword
	if crypto.CompareHashAndPassword(r.Context(), hash, p.Password) != nil {
		return bad
	}
	if !u.IsConfirmed() {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailNotConfirmed, "Email not confirmed")
	}
	return a.signIn(w, r, u, new(models.PasswordGrant), func(tx *litedb.Tx) error {
		// The password or the user may have changed since it was checked.
		now, err := findUser(tx, "id = ?", u.ID.String())
		if err != nil {
			return err
		}
		if now == nil || !now.HasPassword() || *now.EncryptedPassword != hash || now.IsBanned() {
			return bad
		}
		*u = *now
		return nil
	}, func(t *tokens.AccessTokenResponse) {
		var weak *api.WeakPasswordError // null in the answer unless the rules became stricter
		errors.As(a.checkPassword(p.Password), &weak)
		t.WeakPassword = weak
	})
}

func (a *auth) pkceGrant(w http.ResponseWriter, r *http.Request) error {
	var p struct {
		Code     string `json:"auth_code"`
		Verifier string `json:"code_verifier"`
	}
	if err := body(r, &p); err != nil {
		return err
	}
	if p.Code == "" || p.Verifier == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "invalid request: both auth code and code verifier should be non-empty")
	}
	u, method := &models.User{}, models.OTP
	return a.signIn(w, r, u, &method, func(tx *litedb.Tx) error {
		var id, kind, challenge, how string
		var issued *time.Time
		ok, err := tx.Row(q(`SELECT user_id, method, challenge, challenge_method, issued_at FROM "auth.flow_state" WHERE code_hash = ?`, hashToken(p.Code)),
			&id, &kind, &challenge, &how, timeDst{&issued})
		if err != nil {
			return err
		}
		if !ok || issued == nil {
			return apierrors.NewNotFoundError(apierrors.ErrorCodeFlowStateNotFound, "invalid flow state, no valid flow state found")
		}
		if time.Now().After(issued.Add(a.cfg.External.FlowStateExpiryDuration)) {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeFlowStateExpired, "invalid flow state, flow state has expired")
		}
		if err := security.VerifyPKCEChallenge(challenge, how, p.Verifier); err != nil {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeBadCodeVerifier, "%s", err)
		}
		if method, err = models.ParseAuthenticationMethod(kind); err != nil {
			return err
		}
		found, err := findUser(tx, "id = ?", id)
		if err != nil {
			return err
		}
		if found == nil || found.IsBanned() {
			return apierrors.NewForbiddenError(apierrors.ErrorCodeUserBanned, "User is banned")
		}
		*u = *found
		return tx.Exec(q(`DELETE FROM "auth.flow_state" WHERE code_hash = ?`, hashToken(p.Code)))
	})
}

// signIn runs prepare and starts a session for u, all in one transaction.
func (a *auth) signIn(w http.ResponseWriter, r *http.Request, u *models.User, method *models.AuthenticationMethod, prepare func(*litedb.Tx) error, after ...func(*tokens.AccessTokenResponse)) error {
	var t *tokens.AccessTokenResponse
	err := a.db.Write(r.Context(), func(tx *litedb.Tx) (err error) {
		if err = prepare(tx); err != nil {
			return err
		}
		t, err = a.startSession(tx, r, u, *method)
		return err
	})
	if err != nil {
		return err
	}
	for _, f := range after {
		f(t)
	}
	return send(w, t)
}

func (a *auth) startSession(tx *litedb.Tx, r *http.Request, u *models.User, method models.AuthenticationMethod) (*tokens.AccessTokenResponse, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	u.LastSignInAt = &now
	if err := saveUser(tx, u); err != nil {
		return nil, err
	}
	s := &session{id: uuid.Must(uuid.NewV4()).String(), user: u.ID.String(), created: &now,
		amr: tokens.AMRClaim{{Method: method.String(), Timestamp: now.Unix()}}}
	amr, _ := json.Marshal(s.amr)
	err := tx.Exec(q(`INSERT INTO "auth.sessions" (id, user_id, created_at, user_agent, ip, amr) VALUES (?, ?, ?, ?, ?, ?)`,
		s.id, s.user, stamp(&now), r.UserAgent(), utilities.GetIPAddress(r), string(amr)))
	if err != nil {
		return nil, err
	}
	refresh := crypto.SecureAlphanumeric(24)
	if err := addRefreshToken(tx, refresh, s.id, nil); err != nil {
		return nil, err
	}
	return a.accessToken(r.Context(), u, s, refresh)
}

func (a *auth) accessToken(ctx context.Context, u *models.User, s *session, refresh string) (*tokens.AccessTokenResponse, error) {
	now := time.Now().UTC()
	exp := now.Add(time.Duration(a.cfg.JWT.Exp) * time.Second)
	signed, err := tokens.SignJWT(ctx, &a.cfg.JWT, &tokens.AccessTokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: u.ID.String(), Audience: jwt.ClaimStrings{u.Aud}, Issuer: a.cfg.JWT.Issuer,
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(exp),
		},
		Email: u.GetEmail(), Phone: u.GetPhone(), AppMetaData: u.AppMetaData, UserMetaData: u.UserMetaData, Role: u.Role,
		SessionId: s.id, AuthenticatorAssuranceLevel: "aal1", AuthenticationMethodReference: s.amr, IsAnonymous: u.IsAnonymous,
	})
	if err != nil {
		return nil, err
	}
	return &tokens.AccessTokenResponse{Token: signed, TokenType: "bearer", ExpiresIn: a.cfg.JWT.Exp, ExpiresAt: exp.Unix(), RefreshToken: refresh, User: u}, nil
}

func hashToken(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func addRefreshToken(tx *litedb.Tx, token, session string, parent any) error {
	now := stamp(nil)
	return tx.Exec(q(`INSERT INTO "auth.refresh_tokens" (hash, session_id, parent, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		hashToken(token), session, parent, now, now))
}

// successor derives the token that replaces another one. Only hashes are
// stored, and still a client that lost the answer gets the same token again.
func (a *auth) successor(token string) string {
	m := hmac.New(sha256.New, []byte(a.cfg.JWT.Secret))
	m.Write([]byte("gobibase refresh token\x00" + token))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:18])
}

func (a *auth) refreshGrant(w http.ResponseWriter, r *http.Request) error {
	var p struct {
		Token string `json:"refresh_token"`
	}
	if err := body(r, &p); err != nil {
		return err
	}
	if len(p.Token) != 24 {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Refresh token is not valid")
	}
	bad := func(code apierrors.ErrorCode, msg string) error {
		return apierrors.NewBadRequestError(code, "Invalid Refresh Token: %s", msg)
	}
	var out *tokens.AccessTokenResponse
	var refused error // the session is removed all the same
	err := a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		var id int64
		var sid string
		var revoked bool
		var used *time.Time
		ok, err := tx.Row(q(`SELECT id, session_id, revoked, updated_at FROM "auth.refresh_tokens" WHERE hash = ?`, hashToken(p.Token)),
			&id, &sid, &revoked, timeDst{&used})
		if err != nil {
			return err
		}
		if !ok {
			return bad(apierrors.ErrorCodeRefreshTokenNotFound, "Refresh Token Not Found")
		}
		s, err := findSession(tx, sid)
		if err != nil {
			return err
		}
		u, err := findUser(tx, "id = ?", s.user)
		if err != nil {
			return err
		}
		now := time.Now()
		c := a.cfg.Sessions
		switch {
		case u == nil || u.IsBanned():
			return bad(apierrors.ErrorCodeUserBanned, "User Banned")
		case c.Timebox != nil && now.After(s.created.Add(*c.Timebox)):
			return bad(apierrors.ErrorCodeSessionExpired, "Session Expired")
		case c.InactivityTimeout != nil && now.After(s.last().Add(*c.InactivityTimeout)):
			return bad(apierrors.ErrorCodeSessionExpired, "Session Expired (Inactivity)")
		}
		next := a.successor(p.Token)
		if revoked {
			var parent, active int64
			var hash string
			if _, err := tx.Row(q(`SELECT id, coalesce(parent, 0), hash FROM "auth.refresh_tokens" WHERE session_id = ? AND NOT revoked ORDER BY id DESC LIMIT 1`, sid), &active, &parent, &hash); err != nil {
				return err
			}
			if parent == id && hash == hashToken(next) {
				// The client did not get the answer to its last refresh.
				out, err = a.accessToken(r.Context(), u, s, next)
				return err
			}
			if now.After(used.Add(time.Duration(a.cfg.Security.RefreshTokenReuseInterval) * time.Second)) {
				refused = bad(apierrors.ErrorCodeRefreshTokenAlreadyUsed, "Already Used")
				if a.cfg.Security.RefreshTokenRotationEnabled {
					return tx.Exec(q(`UPDATE "auth.refresh_tokens" SET revoked = 1 WHERE session_id = ?`, sid))
				}
				return nil
			}
			next = crypto.SecureAlphanumeric(24)
		}
		at := stamp(&now)
		// Old tokens only serve to notice that they are used again.
		old := now.Add(-30 * 24 * time.Hour)
		for _, x := range []*litedb.SQL{
			q(`UPDATE "auth.refresh_tokens" SET revoked = 1, updated_at = ? WHERE id = ? AND NOT revoked`, at, id),
			q(`UPDATE "auth.sessions" SET refreshed_at = ? WHERE id = ?`, at, sid),
			q(`DELETE FROM "auth.refresh_tokens" WHERE session_id = ? AND revoked AND updated_at < ? AND id <> ?`, sid, stamp(&old), id),
		} {
			if err := tx.Exec(x); err != nil {
				return err
			}
		}
		if err := addRefreshToken(tx, next, sid, id); err != nil {
			return err
		}
		out, err = a.accessToken(r.Context(), u, s, next)
		return err
	})
	if err = errors.Join(err, refused); err != nil {
		return err
	}
	return send(w, out)
}

func (a *auth) logout(w http.ResponseWriter, r *http.Request, l *login) error {
	scope := r.URL.Query().Get("scope")
	del := q(`DELETE FROM "auth.sessions" WHERE user_id = ?`, l.user.ID.String())
	switch scope {
	case "", "global", "local", "others":
		if l.session != nil && scope == "local" {
			del.W(" AND id = ").Arg(l.session.id)
		} else if l.session != nil && scope == "others" {
			del.W(" AND id <> ").Arg(l.session.id)
		}
	default:
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Unsupported logout scope %q", scope)
	}
	if err := a.db.Write(r.Context(), func(tx *litedb.Tx) error { return tx.Exec(del) }); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
