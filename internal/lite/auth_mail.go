package lite

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"goatbase/internal/gotrue/api"
	"goatbase/internal/gotrue/api/apierrors"
	"goatbase/internal/gotrue/crypto"
	"goatbase/internal/gotrue/mailer"
	"goatbase/internal/gotrue/models"
	"goatbase/internal/gotrue/tokens"
	"goatbase/internal/gotrue/utilities"
	litedb "goatbase/internal/lite/db"
)

// Kinds of one-time tokens.
const (
	confirmation = "confirmation"
	recovery     = "recovery"
	changeOld    = "email_change_current"
	changeNew    = "email_change_new"
	reauth       = "reauthentication"
)

// sent is a mail that went out and what has to be stored about it.
type sent struct {
	columns map[string]any
	tokens  map[string]string
	method  string
	flow    pkce
}

// mail sends a mail with a one-time code. It runs outside of a transaction,
// because SQLite has a single writer; call store afterwards.
func (a *auth) mail(r *http.Request, u *models.User, action string, flow pkce) (*sent, error) {
	c := &a.cfg.Mailer
	now := time.Now()
	otp := crypto.GenerateOtp(c.OtpLength, a.cfg.OtpCharacterSet)
	prefix := ""
	if flow.Challenge != "" {
		prefix = api.PKCEPrefix
	}
	token := prefix + crypto.GenerateTokenHash(u.GetEmail(), otp)
	ref := utilities.GetReferrer(r, a.cfg)
	s := &sent{method: action, flow: flow}
	var last *time.Time
	var what string
	var f func() error
	switch action {
	case mailer.SignupVerification, mailer.InviteVerification:
		last, what = u.ConfirmationSentAt, "confirmation"
		if action == mailer.InviteVerification {
			last, what = nil, "invite"
		}
		u.ConfirmationToken = token
		s.columns, s.tokens = map[string]any{"confirmation_sent_at": stamp(&now)}, map[string]string{confirmation: token}
		f = func() error { return a.mailer.ConfirmationMail(r, u, otp, ref, a.external) }
		if action == mailer.InviteVerification {
			s.columns["invited_at"] = stamp(&now)
			f = func() error { return a.mailer.InviteMail(r, u, otp, ref, a.external) }
		}
	case mailer.RecoveryVerification, mailer.MagicLinkVerification:
		last, what = u.RecoverySentAt, "recovery"
		u.RecoveryToken = token
		s.columns, s.tokens = map[string]any{"recovery_sent_at": stamp(&now)}, map[string]string{recovery: token}
		f = func() error { return a.mailer.RecoveryMail(r, u, otp, ref, a.external) }
		if action == mailer.MagicLinkVerification {
			what = "magic link"
			f = func() error { return a.mailer.MagicLinkMail(r, u, otp, ref, a.external) }
		}
	case mailer.EmailChangeVerification: // u.EmailChange is the new address
		last, what = u.EmailChangeSentAt, "email change"
		newOTP, oldOTP := otp, ""
		u.EmailChangeTokenNew = prefix + crypto.GenerateTokenHash(u.EmailChange, newOTP)
		s.tokens = map[string]string{changeNew: u.EmailChangeTokenNew}
		if c.SecureEmailChangeEnabled && u.GetEmail() != "" {
			oldOTP = crypto.GenerateOtp(c.OtpLength, a.cfg.OtpCharacterSet)
			u.EmailChangeTokenCurrent = prefix + crypto.GenerateTokenHash(u.GetEmail(), oldOTP)
			s.tokens[changeOld] = u.EmailChangeTokenCurrent
		}
		s.columns = map[string]any{"email_change": u.EmailChange, "email_change_sent_at": stamp(&now), "email_change_confirm_status": 0}
		f = func() error { return a.mailer.EmailChangeMail(r, u, newOTP, oldOTP, ref, a.external) }
	case mailer.ReauthenticationVerification:
		last, what = u.ReauthenticationSentAt, "reauthentication"
		s.columns, s.tokens = map[string]any{"reauthentication_sent_at": stamp(&now)}, map[string]string{reauth: token}
		f = func() error { return a.mailer.ReauthenticateMail(r, u, otp) }
	default:
		return nil, fmt.Errorf("no mail for %q", action)
	}
	if wait := a.cfg.SMTP.MaxFrequency; last != nil && last.Add(wait).After(now) {
		return nil, apierrors.NewTooManyRequestsError(apierrors.ErrorCodeOverEmailSendRateLimit, "For security purposes, you can only request this after %d seconds.", last.Add(wait).Sub(now)/time.Second)
	}
	for _, to := range []string{u.GetEmail(), u.EmailChange} {
		if to != "" && !a.authorized(to) {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeEmailAddressNotAuthorized, "Email address %q cannot be used as it is not authorized", to)
		}
	}
	if a.cfg.RateLimitEmailSent.Events == 0 || !a.cfg.Mailer.Autoconfirm && !a.limits.Email.Allow() {
		return nil, apierrors.NewTooManyRequestsError(apierrors.ErrorCodeOverEmailSendRateLimit, "email rate limit exceeded")
	}
	err := errors.New("SMTP_HOST is not set")
	if a.cfg.SMTP.Host != "" {
		err = f()
	}
	if err != nil {
		slog.Error("auth: sending mail", "kind", what, "error", err)
		return nil, apierrors.NewInternalServerError("Error sending %s email", what).WithInternalError(err)
	}
	switch action {
	case mailer.SignupVerification, mailer.InviteVerification:
		u.ConfirmationSentAt = &now
		if action == mailer.InviteVerification {
			u.InvitedAt = &now
		}
	case mailer.EmailChangeVerification:
		u.EmailChangeSentAt = &now
	}
	return s, nil
}

func (a *auth) authorized(email string) bool {
	list := a.cfg.External.Email.AuthorizedAddresses
	if local, domain, ok := strings.Cut(email, "@"); ok {
		local, _, _ = strings.Cut(local, "+")
		email = local + "@" + domain
	}
	for _, x := range list {
		if strings.EqualFold(x, email) {
			return true
		}
	}
	return len(list) == 0
}

func (s *sent) store(tx *litedb.Tx, u *models.User) error {
	id := u.ID.String()
	for k, v := range s.columns {
		if err := tx.Exec(q(`UPDATE "auth.users" SET `+litedb.Quote(k)+` = ? WHERE id = ?`, v, id)); err != nil {
			return err
		}
	}
	for kind, hash := range s.tokens {
		if err := setToken(tx, id, kind, hash); err != nil {
			return err
		}
	}
	if s.flow.Challenge == "" {
		return nil
	}
	return tx.Exec(q(`INSERT OR REPLACE INTO "auth.flow_state" (user_id, method, challenge, challenge_method) VALUES (?, ?, ?, ?)`, id, s.method, s.flow.Challenge, s.flow.Method))
}

func setToken(tx *litedb.Tx, user, kind, hash string) error {
	return tx.Exec(q(`INSERT OR REPLACE INTO "auth.one_time_tokens" (user_id, kind, hash, created_at) VALUES (?, ?, ?, ?)`, user, kind, hash, stamp(nil)))
}

// mailTo sends a mail to a stored user and records it.
func (a *auth) mailTo(r *http.Request, u *models.User, action string, flow pkce) error {
	m, err := a.mail(r, u, action, flow)
	if err != nil {
		return err
	}
	return a.db.Write(r.Context(), func(tx *litedb.Tx) error { return m.store(tx, u) })
}

func (a *auth) recover(w http.ResponseWriter, r *http.Request) error {
	var p struct {
		Email string `json:"email"`
		pkce
	}
	if err := body(r, &p); err != nil {
		return err
	}
	if !a.cfg.External.Email.Enabled {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailProviderDisabled, "Email logins are disabled")
	}
	if p.Email == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Password recovery requires an email")
	}
	email, err := validEmail(p.Email)
	if err = errors.Join(err, p.validate()); err != nil {
		return err
	}
	u, err := a.byEmail(r.Context(), email)
	if err != nil {
		return err
	}
	if u != nil {
		if err := a.mailTo(r, u, mailer.RecoveryVerification, p.pkce); err != nil {
			return err
		}
	}
	return send(w, struct{}{})
}

// otp sends a magic link with a code, to new users too unless told otherwise.
func (a *auth) otp(w http.ResponseWriter, r *http.Request) error {
	p := struct {
		signupParams
		Create bool `json:"create_user"`
	}{Create: true}
	if err := body(r, &p); err != nil {
		return err
	}
	if err := errors.Join(noPhone(p.Phone), p.validate()); err != nil {
		return err
	}
	if p.Email == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "One of email or phone must be set")
	}
	c := a.cfg.External.Email
	if !c.Enabled {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailProviderDisabled, "Email logins are disabled")
	}
	if !c.MagicLinkEnabled {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailProviderDisabled, "Login with magic link is disabled")
	}
	email, err := validEmail(p.Email)
	if err != nil {
		return err
	}
	u, err := a.byEmail(r.Context(), email)
	if err != nil {
		return err
	}
	if u == nil && !p.Create {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeOTPDisabled, "Signups not allowed for otp")
	}
	if u != nil && u.IsConfirmed() {
		if err := a.mailTo(r, u, mailer.MagicLinkVerification, p.pkce); err != nil {
			return err
		}
		return send(w, struct{}{})
	}
	if a.cfg.DisableSignup {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeSignupDisabled, "Signups not allowed for this instance")
	}
	fresh := u == nil
	if fresh {
		if u, err = a.signupUser(email, "", p.Data); err != nil {
			return err
		}
	}
	action := mailer.SignupVerification
	if a.cfg.Mailer.Autoconfirm {
		action = mailer.MagicLinkVerification
	}
	m, err := a.mail(r, u, action, p.pkce)
	if err != nil {
		return err
	}
	err = a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		if fresh {
			if x, err := findUser(tx, "email = ?", email); x != nil || err != nil {
				return errors.Join(err, errTaken)
			}
			if err := insertUser(tx, u); err != nil {
				return err
			}
		}
		// A password that was set before the address was confirmed may belong
		// to someone who does not own it.
		if err := tx.Exec(q(`UPDATE "auth.users" SET encrypted_password = NULL WHERE id = ? AND email_confirmed_at IS NULL`, u.ID.String())); err != nil {
			return err
		}
		return m.store(tx, u)
	})
	if err != nil && !errors.Is(err, errTaken) {
		return err
	}
	return send(w, struct{}{})
}

func (a *auth) resend(w http.ResponseWriter, r *http.Request) error {
	var p struct {
		Type  string `json:"type"`
		Email string `json:"email"`
		Phone string `json:"phone"`
		pkce
	}
	if err := body(r, &p); err != nil {
		return err
	}
	if p.Type != mailer.SignupVerification && p.Type != mailer.EmailChangeVerification && p.Type != "sms" && p.Type != "phone_change" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Missing one of these types: signup, email_change, sms, phone_change")
	}
	if err := errors.Join(noPhone(p.Phone), p.validate()); err != nil {
		return err
	}
	if p.Email == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Type provided requires an email address")
	}
	email, err := validEmail(p.Email)
	if err != nil {
		return err
	}
	u, err := a.byEmail(r.Context(), email)
	if err != nil {
		return err
	}
	if u != nil && (p.Type == mailer.SignupVerification && !u.IsConfirmed() || p.Type == mailer.EmailChangeVerification && u.EmailChange != "") {
		if err := a.mailTo(r, u, p.Type, p.pkce); err != nil {
			return err
		}
	}
	return send(w, struct{}{})
}

func (a *auth) reauthenticate(w http.ResponseWriter, r *http.Request, l *login) error {
	if l.user.GetEmail() == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Reauthentication requires the user to have an email or a phone number")
	}
	if !l.user.IsConfirmed() {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailNotConfirmed, "Please verify your email first.")
	}
	if err := a.mailTo(r, l.user, mailer.ReauthenticationVerification, pkce{}); err != nil {
		return err
	}
	return send(w, struct{}{})
}

type verifyParams struct {
	Type       string `json:"type"`
	Token      string `json:"token"`
	TokenHash  string `json:"token_hash"`
	Email      string `json:"email"`
	Phone      string `json:"phone"`
	RedirectTo string `json:"redirect_to"`
}

const halfway = "Confirmation link accepted. Please proceed to confirm link sent to the other email"

func (a *auth) verifyPost(w http.ResponseWriter, r *http.Request) error {
	var p verifyParams
	if err := body(r, &p); err != nil {
		return err
	}
	bad := func(s string) error {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", s)
	}
	switch {
	case p.Type == "":
		return bad("Verify requires a verification type")
	case (p.Token == "") == (p.TokenHash == ""):
		return bad("Verify requires either a token or a token hash")
	case p.TokenHash != "" && (p.Email != "" || p.Phone != "" || p.RedirectTo != ""):
		return bad("Only the token_hash and type should be provided")
	}
	if err := noPhone(p.Phone); err != nil {
		return err
	}
	hashes, msg := []string{p.TokenHash}, "Email link is invalid or has expired"
	if p.Token != "" {
		if p.Email == "" {
			return bad("Only an email address or phone number should be provided on verify")
		}
		email, err := validEmail(p.Email)
		if err != nil {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeValidationFailed, "Invalid email format")
		}
		h := crypto.GenerateTokenHash(email, p.Token)
		hashes, msg = []string{h, api.PKCEPrefix + h}, "Token has expired or is invalid"
	}
	var t *tokens.AccessTokenResponse
	err := a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		u, err := a.verify(tx, &p, hashes, msg)
		if u == nil || err != nil {
			return err
		}
		t, err = a.startSession(tx, r, u, models.OTP)
		return err
	})
	if err != nil {
		return err
	}
	if t == nil {
		return send(w, map[string]string{"msg": halfway, "code": "200"})
	}
	return send(w, t)
}

// verify uses up a one-time token. No user means that the other address of an
// email change has to be confirmed as well.
func (a *auth) verify(tx *litedb.Tx, p *verifyParams, hashes []string, msg string) (*models.User, error) {
	kinds := map[string][2]string{
		"email": {confirmation, recovery}, mailer.SignupVerification: {confirmation}, mailer.InviteVerification: {confirmation},
		mailer.RecoveryVerification: {recovery}, mailer.MagicLinkVerification: {recovery}, mailer.EmailChangeVerification: {changeOld, changeNew},
	}
	k, ok := kinds[p.Type]
	if !ok {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Invalid email verification type")
	}
	var id, kind string
	var at *time.Time
	found, err := tx.Row(q(`SELECT user_id, kind, created_at FROM "auth.one_time_tokens" WHERE hash IN (?, ?) AND kind IN (?, ?)`,
		hashes[0], hashes[len(hashes)-1], k[0], k[1]), &id, &kind, timeDst{&at})
	if err != nil {
		return nil, err
	}
	if !found || time.Now().After(at.Add(time.Duration(a.cfg.Mailer.OtpExp)*time.Second)) {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeOTPExpired, "%s", msg)
	}
	u, err := findUser(tx, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if u.IsBanned() {
		return nil, apierrors.NewForbiddenError(apierrors.ErrorCodeUserBanned, "User is banned")
	}
	if p.Type == "email" {
		p.Type = map[string]string{confirmation: mailer.SignupVerification, recovery: mailer.MagicLinkVerification}[kind]
	}
	switch kind {
	case confirmation:
		confirm(u)
		for i := range u.Identities {
			if u.Identities[i].Email == u.Email {
				u.Identities[i].IdentityData["email_verified"] = true
			}
		}
	case recovery:
		if !u.IsConfirmed() {
			u.EncryptedPassword = nil // whoever set it did not own the address
			confirm(u)
		}
	default:
		if !a.cfg.Mailer.Autoconfirm && a.cfg.Mailer.SecureEmailChangeEnabled && u.EmailChangeConfirmStatus == 0 && u.GetEmail() != "" {
			u.EmailChangeConfirmStatus = 1
			return nil, errors.Join(saveUser(tx, u), tx.Exec(q(`DELETE FROM "auth.one_time_tokens" WHERE user_id = ? AND kind = ?`, id, kind)))
		}
		if err := a.changeEmail(tx, u); err != nil {
			return nil, err
		}
	}
	return u, saveUser(tx, u, clearTokens, saveIdentities)
}

// changeEmail makes u.EmailChange the user's address.
func (a *auth) changeEmail(tx *litedb.Tx, u *models.User) error {
	x, err := findUser(tx, "email = ? AND id <> ?", u.EmailChange, u.ID.String())
	if err != nil {
		return err
	}
	if x != nil {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, api.DuplicateEmailMsg)
	}
	a.setEmail(u, u.EmailChange, true)
	u.EmailChange, u.EmailChangeConfirmStatus, u.IsAnonymous = "", 0, false
	if !u.IsConfirmed() {
		confirm(u)
	}
	return nil
}

func (a *auth) verifyGet(w http.ResponseWriter, r *http.Request) error {
	p := verifyParams{Token: r.FormValue("token"), Type: r.FormValue("type"), RedirectTo: utilities.GetReferrer(r, a.cfg)}
	if p.Type == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Verify requires a verification type")
	}
	if p.Token == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Verify requires a token or a token hash")
	}
	flow := strings.HasPrefix(p.Token, api.PKCEPrefix)
	to, err := url.Parse(p.RedirectTo)
	if err != nil {
		return err
	}
	// Tell the site in the fragment, and in the query for PKCE.
	back := func(v url.Values, inQuery bool) error {
		if inQuery {
			query := to.Query()
			for k := range v {
				query.Set(k, v.Get(k))
			}
			to.RawQuery = query.Encode()
		}
		v.Set("sb", "")
		to.Fragment = ""
		http.Redirect(w, r, to.String()+"#"+v.Encode(), http.StatusSeeOther)
		return nil
	}
	var t *tokens.AccessTokenResponse
	var code string
	err = a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		u, err := a.verify(tx, &p, []string{p.Token}, "Email link is invalid or has expired")
		if u == nil || err != nil {
			return err
		}
		if !flow {
			t, err = a.startSession(tx, r, u, models.OTP)
			return err
		}
		c := crypto.SecureAlphanumeric(36)
		if err := tx.Exec(q(`UPDATE "auth.flow_state" SET code_hash = ?, issued_at = ? WHERE user_id = ? AND method = ?`, hashToken(c), stamp(nil), u.ID.String(), p.Type)); err != nil {
			return err
		}
		if ok, err := tx.Row(q(`SELECT 1 FROM "auth.flow_state" WHERE code_hash = ?`, hashToken(c)), new(int)); !ok || err != nil {
			return errors.Join(err, apierrors.NewBadRequestError(apierrors.ErrorCodeFlowStateNotFound, "No associated flow state found."))
		}
		code = c
		return nil
	})
	var he *apierrors.HTTPError
	switch {
	case errors.As(err, &he):
		v := url.Values{"error_code": {he.ErrorCode}, "error_description": {he.Message}}
		if s := map[int]string{400: "invalid_request", 401: "unauthorized_client", 403: "access_denied", 500: "server_error", 503: "temporarily_unavailable"}[he.HTTPStatus]; s != "" {
			v.Set("error", s)
		}
		return back(v, flow)
	case err != nil:
		return err
	case t != nil:
		http.Redirect(w, r, t.AsRedirectURL(p.RedirectTo, url.Values{"type": {p.Type}}), http.StatusSeeOther)
	case code != "":
		query := to.Query()
		query.Set("code", code)
		to.RawQuery = query.Encode()
		http.Redirect(w, r, to.String(), http.StatusSeeOther)
	default:
		return back(url.Values{"message": {halfway}}, flow)
	}
	return nil
}

func parseBan(s string) (**time.Time, error) {
	if s == "" {
		return nil, nil
	}
	var until *time.Time
	if s != "none" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "invalid format for ban duration: %v", err)
		}
		if d != 0 {
			t := time.Now().Add(d)
			until = &t
		}
	}
	return &until, nil
}

func pageNumber(s string, def int) (int, error) {
	if s == "" {
		return def, nil
	}
	n, err := strconv.ParseUint(s, 10, 31)
	if err != nil {
		return 0, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Bad Pagination Parameters: %v", err)
	}
	return max(int(n), 1), nil
}
