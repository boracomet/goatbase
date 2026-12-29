// Package envy replaces github.com/gobuffalo/envy, which pop imports. The
// original loads ./.env over the environment before main starts, so that
// neither real variables nor another -env file could win. This one only reads.
package envy

import "os"

func Load(...string) error { return nil }

func Get(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}
