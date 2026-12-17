package main

import (
	"context"
	"fmt"
	"net"

	"github.com/belak/x/slogx"
	"github.com/belak/x/versionx"
	"github.com/peterbourgon/ff/v4"

	"github.com/seabird-chat/seabird-core/internal/core"
)

type serveConfig struct {
	BindHost        string
	MetricsBindHost string
}

func newServeCommand(rootFlags *ff.FlagSet, rootConfig *rootConfig) *ff.Command {
	var config serveConfig

	serveFlags := ff.NewFlagSet("serve").SetParent(rootFlags)
	serveFlags.StringVar(&config.BindHost, 0, "bind-host", ":11235", "address to listen on")
	serveFlags.StringVar(&config.MetricsBindHost, 0, "metrics-bind-host", "", "address to serve Prometheus metrics on (disabled if empty)")

	return &ff.Command{
		Name:      "serve",
		Usage:     "seabird-core serve [FLAGS]",
		ShortHelp: "run the seabird-core server",
		Flags:     serveFlags,
		Exec: withDB(rootConfig, func(ctx context.Context, db *core.DB, args []string) error {
			logger := rootConfig.logger()

			logger.Debug("server configuration",
				slogx.String("bind_host", config.BindHost),
				slogx.String("metrics_bind_host", config.MetricsBindHost),
				slogx.String("database_url", rootConfig.DatabaseURL),
			)

			listener, err := net.Listen("tcp", config.BindHost)
			if err != nil {
				return fmt.Errorf("listen: %w", err)
			}
			defer listener.Close()

			server := &core.Server{
				DB:      db,
				Broker:  &core.MemoryBroker{},
				Logger:  logger,
				Version: versionx.Get(Version),
			}

			if config.MetricsBindHost != "" {
				stop, err := startMetrics(ctx, logger, server, config.MetricsBindHost)
				if err != nil {
					return err
				}
				defer stop()
			}

			logger.Info("starting gRPC server", slogx.String("address", listener.Addr().String()))
			return server.Serve(ctx, listener)
		}),
	}
}

// startMetrics serves the server's metrics on bindHost in the background. The
// returned function stops it and waits until it has. If it fails once started,
// that's logged and the server carries on without it.
func startMetrics(ctx context.Context, logger *slogx.Logger, server *core.Server, bindHost string) (func(), error) {
	listener, err := net.Listen("tcp", bindHost)
	if err != nil {
		return nil, fmt.Errorf("listen for metrics: %w", err)
	}
	logger.Info("starting metrics server", slogx.String("address", listener.Addr().String()))

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.ServeMetrics(ctx, listener); err != nil {
			logger.Error("metrics server failed", slogx.Err(err))
		}
	}()
	return func() {
		cancel()
		<-done
	}, nil
}
