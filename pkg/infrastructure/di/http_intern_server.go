// nolint: dupl // normal to have the internal and external servers very similar
package di

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

	middleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/scality/metalk8s-registry-node-agent/pkg/presentation/http/intern"
)

const httpServerIdleTimeout = 2 * time.Minute

func (c *Container) GetHTTPInternServer() *http.Server {
	if c.httpInternServer == nil {
		swagger, err := intern.GetSpec()
		if err != nil {
			c.GetLogger().ErrorContext(c.ctx, "failed to get swagger", slog.Any("error", err))
			os.Exit(1) //nolint:revive // Fatal-equivalent for DI initialization failure.
		}

		mainRouter := http.NewServeMux()

		// Healthcheck endpoint for liveness status
		mainRouter.HandleFunc("/healthz", func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		})

		apiRouter := http.NewServeMux()

		// Register the intern handlers
		intern.HandlerFromMux(intern.NewStrictHandler(c.getHTTPInternResolver(), nil), apiRouter)

		validatorOptions := &middleware.Options{
			ErrorHandlerWithOpts: func(
				ctx context.Context,
				err error,
				writer http.ResponseWriter,
				_ *http.Request,
				opts middleware.ErrorHandlerOpts,
			) {
				c.GetLogger().ErrorContext(ctx, "OAPI request validation error",
					slog.String("message", err.Error()),
					slog.Int("status_code", opts.StatusCode),
				)

				http.Error(writer, err.Error(), opts.StatusCode)
			},
			DoNotValidateServers: true,
		}

		// Use the middleware to check all requests
		mainRouter.Handle(
			c.GetRootInternAPIPath()+"/",
			http.StripPrefix(
				c.GetRootInternAPIPath(),
				middleware.OapiRequestValidatorWithOptions(swagger, validatorOptions)(apiRouter),
			),
		)

		c.httpInternServer = &http.Server{
			Handler:     mainRouter,
			Addr:        c.config.Intern.Addr,
			TLSConfig:   c.getInternTLSConfig(),
			IdleTimeout: httpServerIdleTimeout,
		}
	}

	return c.httpInternServer
}
