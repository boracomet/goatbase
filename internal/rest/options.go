package rest

import (
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"gobibase/internal/config"
)

//go:embed sql/roles.sql
var sqlRoles string

const sqlSettings = `
WITH role_setting AS (
  SELECT setdatabase AS database, unnest(setconfig) AS setting
  FROM pg_catalog.pg_db_role_setting
  WHERE setrole = quote_ident(current_user)::regrole::oid
    AND setdatabase IN (0, (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_catalog))
), kv AS (
  SELECT database, substr(setting, 1, strpos(setting, '=') - 1) AS k, substr(setting, strpos(setting, '=') + 1) AS v
  FROM role_setting
)
SELECT DISTINCT ON (k) k AS f1, v AS f2 FROM kv WHERE k LIKE 'pgrst.%' ORDER BY k, database DESC NULLS LAST`

// options is the PostgREST configuration. ALTER ROLE authenticator SET
// pgrst.<name> wins over the PGRST_<NAME> variable, as in PostgREST.
type options struct {
	schemas, extraSearchPath []string
	maxRows                  *int64
	anonRole                 string
	aggregates, plan         bool
	txOverride, txRollback   bool
	preRequest, rootSpec     *qi
	openAPIMode              string
	openAPISecurity          bool
	proxyURI                 string
	audience                 string
	appSettings              []setting
	hoisted                  []string
	roleSettings             map[string][]setting
	roleIsolation            map[string]string
}

func loadOptions(ctx context.Context, tx pgx.Tx, cfg *config.Config) (*options, error) {
	db := map[string]string{}
	if tx != nil {
		var rows []setting
		if err := scanJSON(ctx, tx, sqlSettings, &rows); err != nil {
			return nil, err
		}
		for _, r := range rows {
			db[strings.TrimPrefix(r.Name, "pgrst.")] = r.Value
		}
	}
	get := func(name, def string) string {
		if v, ok := db[name]; ok {
			return v
		}
		if v, ok := os.LookupEnv("PGRST_" + strings.ToUpper(name)); ok {
			return v
		}
		return def
	}
	on := func(name string) bool { return strings.EqualFold(get(name, "false"), "true") }
	list := func(name string, def []string) []string {
		v, ok := db[name]
		if !ok {
			return def
		}
		var out []string
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	name := func(key string) *qi {
		v := get(key, "")
		if v == "" {
			return nil
		}
		if s, n, ok := strings.Cut(v, "."); ok {
			return &qi{s, n}
		}
		return &qi{"", v}
	}
	o := &options{
		schemas:         list("db_schemas", cfg.Schemas),
		extraSearchPath: list("db_extra_search_path", cfg.ExtraSearchPath),
		anonRole:        get("db_anon_role", "anon"),
		aggregates:      on("db_aggregates_enabled"),
		plan:            on("db_plan_enabled"),
		preRequest:      name("db_pre_request"),
		rootSpec:        name("db_root_spec"),
		openAPIMode:     get("openapi_mode", "follow-privileges"),
		openAPISecurity: on("openapi_security_active"),
		proxyURI:        get("openapi_server_proxy_uri", ""),
		audience:        get("jwt_aud", ""),
		appSettings:     []setting{{"app.settings.jwt_exp", strconv.Itoa(cfg.JWTExpiry)}},
		hoisted:         list("db_hoisted_tx_settings", []string{"default_transaction_isolation", "plan_filter.statement_cost_limit", "statement_timeout"}),
		roleSettings:    map[string][]setting{},
		roleIsolation:   map[string]string{},
	}
	if len(o.schemas) == 0 {
		o.schemas = []string{"public"}
	}
	if n := int64(cfg.MaxRows); n > 0 {
		o.maxRows = &n
	}
	if v, ok := db["db_max_rows"]; ok {
		o.maxRows = nil
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			o.maxRows = &n
		}
	}
	switch get("db_tx_end", "commit") {
	case "commit-allow-override":
		o.txOverride = true
	case "rollback":
		o.txRollback = true
	case "rollback-allow-override":
		o.txRollback, o.txOverride = true, true
	}
	if tx != nil {
		var rows []struct {
			Role     string    `json:"rolname"`
			Iso      *string   `json:"iso_lvl"`
			Settings []setting `json:"role_settings"`
		}
		if err := scanJSON(ctx, tx, sqlRoles, &rows); err != nil {
			return nil, err
		}
		for _, r := range rows {
			slices.SortFunc(r.Settings, func(a, b setting) int { return strings.Compare(a.Name, b.Name) })
			o.roleSettings[r.Role] = r.Settings
			if r.Iso != nil {
				o.roleIsolation[r.Role] = *r.Iso
			}
		}
	}
	return o, nil
}

func scanJSON(ctx context.Context, tx pgx.Tx, sql string, dst any) error {
	var b string
	if err := tx.QueryRow(ctx, jsonRows(sql)).Scan(&b); err != nil {
		return err
	}
	return json.Unmarshal([]byte(b), dst)
}

// isolation returns a whitelisted SQL isolation level.
func isolation(s string) string {
	switch strings.ToLower(s) {
	case "repeatable read":
		return "REPEATABLE READ"
	case "serializable":
		return "SERIALIZABLE"
	}
	return "READ COMMITTED"
}
