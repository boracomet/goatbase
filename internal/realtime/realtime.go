package realtime

import (
	"context"
	"net/http"

	"gobibase/internal/config"
	"gobibase/internal/jwt"
)

// New starts the service. The handler sees paths without the public prefix.
func New(ctx context.Context, cfg *config.Config, v *jwt.Verifier) (http.Handler, error) {
	return http.NotFoundHandler(), nil
}
