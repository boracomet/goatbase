package test

import (
	"gobibase/internal/gotrue/conf"
	"gobibase/internal/gotrue/storage"
)

func SetupDBConnection(globalConfig *conf.GlobalConfiguration) (*storage.Connection, error) {
	return storage.Dial(globalConfig)
}
