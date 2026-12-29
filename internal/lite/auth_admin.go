package lite

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/uuid"
	"golang.org/x/crypto/bcrypt"

	"gobibase/internal/gotrue/api"
	"gobibase/internal/gotrue/api/apierrors"
	"gobibase/internal/gotrue/crypto"
	"gobibase/internal/gotrue/mailer"
	"gobibase/internal/gotrue/models"
	"gobibase/internal/gotrue/utilities"
	litedb "gobibase/internal/lite/db"
)

// updateUser is PUT /user.
func (a *auth) updateUser(w http.ResponseWriter, r *http.Request, l *login) error {
	var p struct {
		Email    string          `json:"email"`
		Phone    string          `json:"phone"`
		Password *string         `json:"password"`
		Current  string          `json:"current_password"`
		Nonce    string          `json:"nonce"`
		Data     map[string]any  `json:"data"`
		AppData  json.RawMessage `json:"app_metadata"`
		pkce
	}
	if err := body(r, &p); err != nil {
		return err
	}
	u := l.user
	if p.Email != "" {
		email, err := validEmail(p.Email)
		if err != nil {
			return err
		}
		p.Email = email
	}
	if err := errors.Join(noPhone(p.Phone), p.validate()); err != nil {
		return err
	}
	if p.Password != nil {
		if err := a.checkPassword(*p.Password); err != nil {
			return err
		}
	}
	if p.AppData != nil && string(p.AppData) != "null" {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeNotAdmin, "Updating app_metadata requires admin privileges")
	}
	if u.IsAnonymous && p.Password != nil && *p.Password != "" && p.Email == "" {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeValidationFailed, "Updating password of an anonymous user without an email or phone is not allowed")
	}
	newEmail := p.Email != "" && p.Email != u.GetEmail()
	if newEmail {
		if x, err := a.byEmail(r.Context(), p.Email); err != nil {
			return err
		} else if x != nil {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, api.DuplicateEmailMsg)
		}
	}
	var hash *string
	nonce := ""
	if p.Password != nil {
		c := a.cfg.Security
		if c.UpdatePasswordRequireReauthentication && (l.session == nil || time.Since(*l.session.created) > 24*time.Hour) {
			if p.Nonce == "" {
				return apierrors.NewBadRequestError(apierrors.ErrorCodeReauthenticationNeeded, "Password update requires reauthentication")
			}
			nonce = crypto.GenerateTokenHash(u.GetEmail(), p.Nonce)
		}
		if *p.Password != "" && u.HasPassword() {
			if c.UpdatePasswordRequireCurrentPassword && !l.session.recovery() {
				if p.Current == "" {
					return apierrors.NewBadRequestError(apierrors.ErrorCodeCurrentPasswordRequired, "Current password required when setting new password.")
				}
				if crypto.CompareHashAndPassword(r.Context(), *u.EncryptedPassword, p.Current) != nil {
					return apierrors.NewBadRequestError(apierrors.ErrorCodeCurrentPasswordMismatch, "Current password required when setting new password.")
				}
			}
			if crypto.CompareHashAndPassword(r.Context(), *u.EncryptedPassword, *p.Password) == nil {
				return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeSamePassword, "New password should be different from the old password.")
			}
		}
		if *p.Password != "" {
			h, err := crypto.GenerateFromPassword(r.Context(), *p.Password)
			if err != nil {
				return err
			}
			hash = &h
		}
	}
	var m *sent
	direct := newEmail && u.IsAnonymous && a.cfg.Mailer.Autoconfirm
	if newEmail && !direct {
		u.EmailChange = p.Email
		var err error
		if m, err = a.mail(r, u, mailer.EmailChangeVerification, p.pkce); err != nil {
			return err
		}
	}
	err := a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		now, err := findUser(tx, "id = ?", u.ID.String())
		if err != nil {
			return err
		}
		if now == nil {
			return apierrors.NewForbiddenError(apierrors.ErrorCodeUserNotFound, "User from sub claim in JWT does not exist")
		}
		*u = *now
		if nonce != "" {
			var at *time.Time
			ok, err := tx.Row(q(`SELECT created_at FROM "auth.one_time_tokens" WHERE user_id = ? AND kind = ? AND hash = ?`, u.ID.String(), reauth, nonce), timeDst{&at})
			if err != nil {
				return err
			}
			if !ok || time.Now().After(at.Add(time.Duration(a.cfg.Mailer.OtpExp)*time.Second)) {
				return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeReauthenticationNotValid, api.InvalidNonceMessage)
			}
		}
		if p.Password != nil {
			keep := ""
			if l.session != nil {
				keep = l.session.id
			}
			if err := setPassword(tx, u, hash, keep); err != nil {
				return err
			}
		}
		merge(&u.UserMetaData, p.Data)
		if direct {
			u.EmailChange = p.Email
			if err := a.changeEmail(tx, u); err != nil {
				return err
			}
		}
		if err := saveUser(tx, u, saveIdentities); err != nil || m == nil {
			return err
		}
		if err := m.store(tx, u); err != nil {
			return err
		}
		u, err = findUser(tx, "id = ?", u.ID.String())
		return err
	})
	if err != nil {
		return err
	}
	return send(w, u)
}

// recovery tells whether the session began with a password recovery.
func (s *session) recovery() bool {
	if s != nil {
		for _, x := range s.amr {
			if x.Method == models.Recovery.String() || x.Method == models.OTP.String() || x.Method == models.MagicLink.String() {
				return true
			}
		}
	}
	return false
}

// setPassword also ends the other sessions and drops all pending codes.
func setPassword(tx *litedb.Tx, u *models.User, hash *string, keep string) error {
	u.EncryptedPassword = hash
	u.ConfirmationSentAt, u.RecoverySentAt, u.EmailChangeSentAt, u.ReauthenticationSentAt = nil, nil, nil, nil
	return errors.Join(clearTokens(tx, u), tx.Exec(q(`DELETE FROM "auth.sessions" WHERE user_id = ? AND id <> ?`, u.ID.String(), keep)))
}

type adminParams struct {
	ID           string         `json:"id"`
	Role         string         `json:"role"`
	Email        string         `json:"email"`
	Phone        string         `json:"phone"`
	Password     *string        `json:"password"`
	PasswordHash string         `json:"password_hash"`
	Confirm      bool           `json:"email_confirm"`
	UserData     map[string]any `json:"user_metadata"`
	AppData      map[string]any `json:"app_metadata"`
	Ban          string         `json:"ban_duration"`
}

func (a *auth) adminList(w http.ResponseWriter, r *http.Request) error {
	v := r.URL.Query()
	page, err := pageNumber(v.Get("page"), 1)
	if err != nil {
		return err
	}
	per, err := pageNumber(v.Get("per_page"), 50)
	if err != nil {
		return err
	}
	dir := " DESC"
	if s := v.Get("sort"); s != "" {
		field, d, _ := strings.Cut(s, " ")
		if field != "created_at" {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Bad Sort Parameters: bad field for sort '%v'", field)
		}
		if strings.EqualFold(d, "asc") {
			dir = " ASC"
		}
	}
	where, args := `FROM "auth.users" WHERE aud = ?`, []any{a.cfg.JWT.Aud}
	if f := v.Get("filter"); f != "" {
		where += ` AND (email LIKE ? OR raw_user_meta_data ->> 'full_name' LIKE ?)`
		args = append(args, "%"+f+"%", "%"+f+"%")
	}
	users, total := []*models.User{}, 0
	err = a.db.Read(r.Context(), func(tx *litedb.Tx) error {
		if _, err := tx.Row(q("SELECT count(*) "+where, args...), &total); err != nil {
			return err
		}
		return tx.Rows(q("SELECT "+userColumns+" "+where+" ORDER BY created_at"+dir+", id LIMIT ? OFFSET ?", append(args, per, (page-1)*per)...), func(scan func(...any) error) error {
			u, err := scanUser(scan)
			users = append(users, u)
			return err
		})
	})
	if err != nil {
		return err
	}
	last := (total + per - 1) / per
	link := func(n int, rel string) string {
		v.Set("page", strconv.Itoa(n))
		return "<" + r.URL.Path + "?" + v.Encode() + `>; rel="` + rel + `"`
	}
	h := link(last, "last")
	if last > page {
		h = link(page+1, "next") + ", " + h
	}
	w.Header().Set("Link", h)
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	return send(w, api.AdminListUsersResponse{Users: users, Aud: a.cfg.JWT.Aud})
}

func (a *auth) adminUser(f func(http.ResponseWriter, *http.Request, *models.User) error) authHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := uuid.FromString(r.PathValue("id"))
		if err != nil {
			return apierrors.NewNotFoundError(apierrors.ErrorCodeValidationFailed, "user_id must be an UUID")
		}
		var u *models.User
		err = a.db.Read(r.Context(), func(tx *litedb.Tx) (err error) {
			u, err = findUser(tx, "id = ?", id.String())
			return
		})
		if err != nil {
			return err
		}
		if u == nil {
			return apierrors.NewNotFoundError(apierrors.ErrorCodeUserNotFound, "User not found")
		}
		return f(w, r, u)
	}
}

func (a *auth) adminCreate(w http.ResponseWriter, r *http.Request) error {
	var p adminParams
	if err := body(r, &p); err != nil {
		return err
	}
	if err := noPhone(p.Phone); err != nil {
		return err
	}
	if p.Email == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Cannot create a user without either an email or phone")
	}
	email, err := validEmail(p.Email)
	if err != nil {
		return err
	}
	if p.Password != nil && p.PasswordHash != "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Only a password or a password hash should be provided")
	}
	password := ""
	if p.Password != nil && *p.Password != "" {
		password = *p.Password
		if err := a.checkPassword(password); err != nil {
			return err
		}
	}
	u, err := a.newUser(email, password, p.UserData)
	if err != nil {
		return err
	}
	merge(&u.AppMetaData, p.AppData)
	if p.PasswordHash != "" {
		x, err := models.NewUserWithPasswordHash("", email, p.PasswordHash, u.Aud, nil)
		if err != nil {
			if errors.Is(err, bcrypt.ErrPasswordTooLong) {
				return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", err)
			}
			return apierrors.NewInternalServerError("Error creating user").WithInternalError(err)
		}
		u.EncryptedPassword = x.EncryptedPassword
	}
	if p.ID != "" {
		id, err := uuid.FromString(p.ID)
		if err != nil {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "ID must conform to the uuid v4 format")
		}
		if id == uuid.Nil {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "ID cannot be a nil uuid")
		}
		u.ID = id
		d := &u.Identities[0]
		d.UserID, d.ProviderID, d.IdentityData["sub"] = id, id.String(), id.String()
	}
	if p.Role != "" {
		u.Role = p.Role
	}
	if p.Confirm {
		confirm(u)
	}
	ban, err := parseBan(p.Ban)
	if err != nil {
		return err
	}
	if ban != nil {
		u.BannedUntil = *ban
	}
	if err := a.create(r, u); err != nil {
		return err
	}
	return send(w, u)
}

// create stores a new user unless the address is taken.
func (a *auth) create(r *http.Request, u *models.User) error {
	return a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		x, err := findUser(tx, "email = ?", u.GetEmail())
		if err != nil {
			return err
		}
		if x != nil {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, api.DuplicateEmailMsg)
		}
		return insertUser(tx, u)
	})
}

func (a *auth) adminUpdate(w http.ResponseWriter, r *http.Request, u *models.User) error {
	var p adminParams
	if err := body(r, &p); err != nil {
		return err
	}
	if err := noPhone(p.Phone); err != nil {
		return err
	}
	if p.Email != "" {
		email, err := validEmail(p.Email)
		if err != nil {
			return err
		}
		p.Email = email
	}
	ban, err := parseBan(p.Ban)
	if err != nil {
		return err
	}
	var hash *string
	if p.Password != nil {
		if err := a.checkPassword(*p.Password); err != nil {
			return err
		}
		if *p.Password != "" {
			h, err := crypto.GenerateFromPassword(r.Context(), *p.Password)
			if err != nil {
				return err
			}
			hash = &h
		}
	}
	err = a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		now, err := findUser(tx, "id = ?", u.ID.String())
		if err != nil {
			return err
		}
		if now == nil {
			return apierrors.NewNotFoundError(apierrors.ErrorCodeUserNotFound, "User not found")
		}
		*u = *now
		if p.Role != "" {
			u.Role = p.Role
		}
		if p.Confirm {
			confirm(u)
		}
		if p.Password != nil {
			if err := setPassword(tx, u, hash, ""); err != nil {
				return err
			}
		}
		if p.Email != "" {
			x, err := findUser(tx, "email = ? AND id <> ?", p.Email, u.ID.String())
			if err != nil {
				return err
			}
			if x != nil {
				return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, api.DuplicateEmailMsg)
			}
			a.setEmail(u, p.Email, p.Confirm)
			if p.Confirm {
				u.IsAnonymous = false
			}
			u.ConfirmationSentAt, u.RecoverySentAt, u.EmailChangeSentAt, u.ReauthenticationSentAt = nil, nil, nil, nil
			u.EmailChange, u.EmailChangeConfirmStatus = "", 0
			// Codes that went to the old address must not work any more.
			if err := clearTokens(tx, u); err != nil {
				return err
			}
		}
		merge(&u.AppMetaData, p.AppData)
		merge(&u.UserMetaData, p.UserData)
		if ban != nil {
			u.BannedUntil = *ban
		}
		return saveUser(tx, u, saveIdentities)
	})
	if err != nil {
		return err
	}
	return send(w, u)
}

func (a *auth) adminDelete(w http.ResponseWriter, r *http.Request, u *models.User) error {
	var p struct {
		Soft bool `json:"should_soft_delete"`
	}
	if b, err := utilities.GetBodyBytes(r); err != nil || len(b) > 0 {
		if err := body(r, &p); err != nil {
			return err
		}
	}
	err := a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		if !p.Soft {
			return tx.Exec(q(`DELETE FROM "auth.users" WHERE id = ?`, u.ID.String()))
		}
		now, err := findUser(tx, "id = ?", u.ID.String())
		if err != nil || now == nil || now.DeletedAt != nil {
			return err
		}
		return softDelete(tx, now)
	})
	if err != nil {
		return apierrors.NewInternalServerError("Database error deleting user").WithInternalError(err)
	}
	return send(w, struct{}{})
}

func (a *auth) invite(w http.ResponseWriter, r *http.Request) error {
	var p struct {
		Email string         `json:"email"`
		Data  map[string]any `json:"data"`
	}
	if err := body(r, &p); err != nil {
		return err
	}
	u, fresh, err := a.invited(r, p.Email, "", p.Data)
	if err != nil {
		return err
	}
	m, err := a.mail(r, u, mailer.InviteVerification, pkce{})
	if err != nil {
		return err
	}
	if fresh {
		if err := a.create(r, u); err != nil {
			return err
		}
	}
	if err := a.db.Write(r.Context(), func(tx *litedb.Tx) error { return m.store(tx, u) }); err != nil {
		return err
	}
	return send(w, u)
}

// invited returns the unconfirmed user with an address, or a new one that is
// not stored yet.
func (a *auth) invited(r *http.Request, email, password string, data map[string]any) (*models.User, bool, error) {
	email, err := validEmail(email)
	if err != nil {
		return nil, false, err
	}
	u, err := a.byEmail(r.Context(), email)
	if err != nil {
		return nil, false, err
	}
	if u == nil {
		u, err = a.newUser(email, password, data)
		return u, true, err
	}
	if u.IsConfirmed() {
		return nil, false, apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, api.DuplicateEmailMsg)
	}
	return u, false, nil
}

func (a *auth) generateLink(w http.ResponseWriter, r *http.Request) error {
	var p struct {
		Type       string         `json:"type"`
		Email      string         `json:"email"`
		NewEmail   string         `json:"new_email"`
		Password   string         `json:"password"`
		Data       map[string]any `json:"data"`
		RedirectTo string         `json:"redirect_to"`
	}
	if err := body(r, &p); err != nil {
		return err
	}
	email, err := validEmail(p.Email)
	if err != nil {
		return err
	}
	ref := utilities.GetReferrer(r, a.cfg)
	if utilities.IsRedirectURLValid(a.cfg, p.RedirectTo) {
		ref = p.RedirectTo
	}
	u, err := a.byEmail(r.Context(), email)
	if err != nil {
		return err
	}
	if u == nil && p.Type == mailer.MagicLinkVerification {
		p.Type, p.Password = mailer.SignupVerification, crypto.GeneratePassword(a.cfg.Password.RequiredCharacters, 33)
	}
	c := a.cfg.Mailer
	otp := crypto.GenerateOtp(c.OtpLength, a.cfg.OtpCharacterSet)
	hash := crypto.GenerateTokenHash(email, otp)
	now, fresh := time.Now(), false
	var kind string
	switch p.Type {
	case mailer.SignupVerification, mailer.InviteVerification:
		if u == nil && p.Type == mailer.SignupVerification {
			if p.Password == "" {
				return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Signup requires a valid password")
			}
			if err := a.checkPassword(p.Password); err != nil {
				return err
			}
		}
		if u, fresh, err = a.invited(r, email, p.Password, p.Data); err != nil {
			return err
		}
		kind, u.ConfirmationToken, u.ConfirmationSentAt = confirmation, hash, &now
		if p.Type == mailer.InviteVerification {
			u.InvitedAt = &now
		} else if !fresh {
			merge(&u.UserMetaData, p.Data)
		}
	case mailer.MagicLinkVerification, mailer.RecoveryVerification, mailer.EmailChangeCurrentVerification, mailer.EmailChangeNewVerification:
		if u == nil {
			return apierrors.NewNotFoundError(apierrors.ErrorCodeUserNotFound, "User with this email not found")
		}
		if p.Type == mailer.MagicLinkVerification || p.Type == mailer.RecoveryVerification {
			kind, u.RecoveryToken, u.RecoverySentAt = recovery, hash, &now
			break
		}
		if !c.SecureEmailChangeEnabled && p.Type == mailer.EmailChangeCurrentVerification {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Enable secure email change to generate link for current email")
		}
		if p.NewEmail, err = validEmail(p.NewEmail); err != nil {
			return err
		}
		if x, err := a.byEmail(r.Context(), p.NewEmail); err != nil {
			return err
		} else if x != nil {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, api.DuplicateEmailMsg)
		}
		if u.EmailChange != p.NewEmail {
			u.EmailChangeConfirmStatus = 0
		}
		kind, u.EmailChange, u.EmailChangeSentAt = changeOld, p.NewEmail, &now
		if p.Type == mailer.EmailChangeNewVerification {
			kind, hash = changeNew, crypto.GenerateTokenHash(p.NewEmail, otp)
			u.EmailChangeTokenNew = hash
		} else {
			u.EmailChangeTokenCurrent = hash
		}
	default:
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Invalid email action link type requested: %v", p.Type)
	}
	link, err := a.mailer.GetEmailActionLink(u, p.Type, ref, a.external)
	if err != nil {
		return fmt.Errorf("link: %w", err)
	}
	if fresh {
		if err := a.create(r, u); err != nil {
			return err
		}
	}
	err = a.db.Write(r.Context(), func(tx *litedb.Tx) error {
		x, err := findUser(tx, "id = ?", u.ID.String())
		if err != nil {
			return err
		}
		if x == nil {
			return apierrors.NewNotFoundError(apierrors.ErrorCodeUserNotFound, "User not found")
		}
		x.ConfirmationSentAt, x.InvitedAt, x.RecoverySentAt, x.UserMetaData = u.ConfirmationSentAt, u.InvitedAt, u.RecoverySentAt, u.UserMetaData
		if strings.HasPrefix(p.Type, "email_change") {
			x.EmailChange, x.EmailChangeSentAt, x.EmailChangeConfirmStatus = u.EmailChange, u.EmailChangeSentAt, u.EmailChangeConfirmStatus
		}
		if err := saveUser(tx, x); err != nil {
			return err
		}
		*u = *x
		return setToken(tx, u.ID.String(), kind, hash)
	})
	if err != nil {
		return err
	}
	return send(w, api.GenerateLinkResponse{User: *u, ActionLink: link, EmailOtp: otp, HashedToken: hash, VerificationType: p.Type, RedirectTo: ref})
}
