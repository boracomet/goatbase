package lite

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gofrs/uuid"

	"goatbase/internal/gotrue/models"
	"goatbase/internal/gotrue/storage"
	"goatbase/internal/gotrue/tokens"
	litedb "goatbase/internal/lite/db"
)

// q is a statement of our own with its parameters.
func q(sql string, args ...any) *litedb.SQL { return (&litedb.SQL{Args: args}).W(sql) }

// stamp is a time in stored form; nil means now.
func stamp(t *time.Time) string {
	if t == nil {
		now := time.Now()
		t = &now
	}
	return t.UTC().Format("2006-01-02T15:04:05.999999") + "+00:00"
}

func stampOrNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return stamp(t)
}

// timeDst scans a stored time.
type timeDst struct{ t **time.Time }

func (d timeDst) Scan(v any) error {
	switch x := v.(type) {
	case nil:
		*d.t = nil
	case time.Time:
		x = x.UTC()
		*d.t = &x
	case string:
		t, err := time.Parse(time.RFC3339Nano, x)
		if err != nil {
			return err
		}
		t = t.UTC()
		*d.t = &t
	default:
		return fmt.Errorf("unexpected time %T", v)
	}
	return nil
}

type jsonDst struct{ p any }

func (d jsonDst) Scan(v any) error {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return json.Unmarshal([]byte(x), d.p)
	case []byte:
		return json.Unmarshal(x, d.p)
	}
	return fmt.Errorf("unexpected JSON %T", v)
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

const userColumns = `id, coalesce(aud, ''), coalesce(role, ''), email, encrypted_password, email_confirmed_at, invited_at, phone, phone_confirmed_at,
	confirmation_sent_at, recovery_sent_at, email_change, email_change_sent_at, email_change_confirm_status, reauthentication_sent_at,
	last_sign_in_at, raw_app_meta_data, raw_user_meta_data, created_at, updated_at, banned_until, deleted_at, is_anonymous`

func scanUser(scan func(...any) error) (*models.User, error) {
	u := &models.User{AppMetaData: models.JSONMap{}, UserMetaData: models.JSONMap{}}
	var created, updated *time.Time
	err := scan(&u.ID, &u.Aud, &u.Role, &u.Email, &u.EncryptedPassword, timeDst{&u.EmailConfirmedAt}, timeDst{&u.InvitedAt}, &u.Phone, timeDst{&u.PhoneConfirmedAt},
		timeDst{&u.ConfirmationSentAt}, timeDst{&u.RecoverySentAt}, &u.EmailChange, timeDst{&u.EmailChangeSentAt}, &u.EmailChangeConfirmStatus, timeDst{&u.ReauthenticationSentAt},
		timeDst{&u.LastSignInAt}, jsonDst{&u.AppMetaData}, jsonDst{&u.UserMetaData}, timeDst{&created}, timeDst{&updated}, timeDst{&u.BannedUntil}, timeDst{&u.DeletedAt}, &u.IsAnonymous)
	if err != nil {
		return nil, err
	}
	u.CreatedAt, u.UpdatedAt = *created, *updated
	u.ConfirmedAt = u.EmailConfirmedAt
	if p := u.PhoneConfirmedAt; p != nil && (u.ConfirmedAt == nil || p.Before(*u.ConfirmedAt)) {
		u.ConfirmedAt = p
	}
	return u, nil
}

// findUser returns the first user that meets a condition, or nil.
func findUser(tx *litedb.Tx, where string, args ...any) (u *models.User, err error) {
	err = tx.Rows(q("SELECT "+userColumns+` FROM "auth.users" WHERE `+where+" LIMIT 1", args...), func(scan func(...any) error) (err error) {
		u, err = scanUser(scan)
		return
	})
	if u == nil || err != nil {
		return nil, err
	}
	u.Identities = []models.Identity{}
	err = tx.Rows(q(`SELECT id, provider_id, user_id, identity_data, provider, last_sign_in_at, created_at, updated_at FROM "auth.identities" WHERE user_id = ? ORDER BY created_at`, u.ID.String()),
		func(scan func(...any) error) error {
			i := models.Identity{IdentityData: models.JSONMap{}}
			var created, updated *time.Time
			if err := scan(&i.ID, &i.ProviderID, &i.UserID, jsonDst{&i.IdentityData}, &i.Provider, timeDst{&i.LastSignInAt}, timeDst{&created}, timeDst{&updated}); err != nil {
				return err
			}
			i.CreatedAt, i.UpdatedAt = *created, *updated
			if s, ok := i.IdentityData["email"].(string); ok {
				i.Email = storage.NullString(s)
			}
			u.Identities = append(u.Identities, i)
			return nil
		})
	return u, err
}

func (a *auth) byEmail(ctx context.Context, email string) (u *models.User, err error) {
	err = a.db.Read(ctx, func(tx *litedb.Tx) (err error) {
		u, err = findUser(tx, "email = ?", email)
		return
	})
	return
}

func insertUser(tx *litedb.Tx, u *models.User) error {
	if err := tx.Exec(q(`INSERT INTO "auth.users" (id, created_at, updated_at) VALUES (?, ?, ?)`, u.ID.String(), stamp(&u.CreatedAt), stamp(&u.UpdatedAt))); err != nil {
		return err
	}
	return saveUser(tx, u, saveIdentities)
}

func nullString(s storage.NullString) any {
	if s == "" {
		return nil
	}
	return string(s)
}

// saveUser writes a user that was read in the same transaction.
func saveUser(tx *litedb.Tx, u *models.User, more ...func(*litedb.Tx, *models.User) error) error {
	if u.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond); u.UpdatedAt.Before(u.CreatedAt) {
		u.UpdatedAt = u.CreatedAt
	}
	var pw any
	if u.HasPassword() {
		pw = *u.EncryptedPassword
	}
	err := tx.Exec(q(`UPDATE "auth.users" SET aud = ?, role = ?, email = ?, encrypted_password = ?, email_confirmed_at = ?, invited_at = ?, phone = ?, phone_confirmed_at = ?,
		confirmation_sent_at = ?, recovery_sent_at = ?, email_change = ?, email_change_sent_at = ?, email_change_confirm_status = ?, reauthentication_sent_at = ?,
		last_sign_in_at = ?, raw_app_meta_data = ?, raw_user_meta_data = ?, updated_at = ?, banned_until = ?, deleted_at = ?, is_anonymous = ? WHERE id = ?`,
		u.Aud, u.Role, nullString(u.Email), pw, stampOrNull(u.EmailConfirmedAt), stampOrNull(u.InvitedAt), nullString(u.Phone), stampOrNull(u.PhoneConfirmedAt),
		stampOrNull(u.ConfirmationSentAt), stampOrNull(u.RecoverySentAt), u.EmailChange, stampOrNull(u.EmailChangeSentAt), u.EmailChangeConfirmStatus, stampOrNull(u.ReauthenticationSentAt),
		stampOrNull(u.LastSignInAt), toJSON(u.AppMetaData), toJSON(u.UserMetaData), stamp(&u.UpdatedAt), stampOrNull(u.BannedUntil), stampOrNull(u.DeletedAt), u.IsAnonymous, u.ID.String()))
	for _, f := range more {
		if err == nil {
			err = f(tx, u)
		}
	}
	return err
}

func saveIdentities(tx *litedb.Tx, u *models.User) error {
	for _, i := range u.Identities {
		err := tx.Exec(q(`INSERT INTO "auth.identities" (id, provider_id, user_id, identity_data, provider, last_sign_in_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET provider_id = excluded.provider_id, identity_data = excluded.identity_data, updated_at = excluded.updated_at`,
			i.ID.String(), i.ProviderID, u.ID.String(), toJSON(i.IdentityData), i.Provider, stampOrNull(i.LastSignInAt), stamp(&i.CreatedAt), stamp(nil)))
		if err != nil {
			return err
		}
	}
	return nil
}

func clearTokens(tx *litedb.Tx, u *models.User) error {
	return tx.Exec(q(`DELETE FROM "auth.one_time_tokens" WHERE user_id = ?`, u.ID.String()))
}

// setEmail changes the address of the user and of its email identity.
func (a *auth) setEmail(u *models.User, email string, verified bool) {
	u.Email = storage.NullString(email)
	for i := range u.Identities {
		if d := u.Identities[i]; d.Provider == "email" {
			d.IdentityData["email"], d.IdentityData["email_verified"] = email, verified
			u.Identities[i].Email = u.Email
			return
		}
	}
	a.addIdentity(u, verified)
}

// merge applies a change of metadata, where null removes a key.
func merge(dst *models.JSONMap, src map[string]any) {
	if *dst == nil {
		*dst = models.JSONMap{}
	}
	for k, v := range src {
		if v == nil {
			delete(*dst, k)
		} else {
			(*dst)[k] = v
		}
	}
}

// softDelete keeps the row but nothing that tells who it was.
func softDelete(tx *litedb.Tx, u *models.User) error {
	hide := func(s string) string {
		h := sha256.Sum256([]byte(u.ID.String() + s))
		return base64.RawURLEncoding.EncodeToString(h[:])
	}
	now := time.Now()
	u.Email, u.Phone = storage.NullString(hide(u.GetEmail())), storage.NullString(hide(u.GetPhone())[:15])
	u.EmailChange, u.EncryptedPassword, u.DeletedAt = "", nil, &now
	u.UserMetaData, u.AppMetaData = models.JSONMap{}, models.JSONMap{}
	for i := range u.Identities {
		d := &u.Identities[i]
		d.IdentityData, d.ProviderID = models.JSONMap{}, hide(d.Provider+":"+d.ProviderID)
	}
	return errors.Join(saveUser(tx, u, clearTokens, saveIdentities), tx.Exec(q(`DELETE FROM "auth.sessions" WHERE user_id = ?`, u.ID.String())))
}

type session struct {
	id, user           string
	created, refreshed *time.Time
	amr                tokens.AMRClaim
}

func (s *session) last() time.Time {
	if s.refreshed != nil {
		return *s.refreshed
	}
	return *s.created
}

func findSession(tx *litedb.Tx, id string) (*session, error) {
	if _, err := uuid.FromString(id); err != nil {
		return nil, nil
	}
	s := &session{}
	ok, err := tx.Row(q(`SELECT id, user_id, created_at, refreshed_at, amr FROM "auth.sessions" WHERE id = ?`, id),
		&s.id, &s.user, timeDst{&s.created}, timeDst{&s.refreshed}, jsonDst{&s.amr})
	if !ok || err != nil {
		return nil, err
	}
	return s, nil
}
