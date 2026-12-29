package test

import (
	"goatbase/internal/gotrue/conf"
	"goatbase/internal/gotrue/storage"
)

func SetupDBConnection(globalConfig *conf.GlobalConfiguration) (*storage.Connection, error) {
	return storage.Dial(globalConfig)
}
