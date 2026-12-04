package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"google.golang.org/adk/v2/model"

	"voyantia/orchestration"
	"voyantia/state"
)

func Serve(ctx context.Context, cfg Config, llm model.LLM, logger *slog.Logger) error {
	settings, err := loadControl(cfg)
	if err != nil {
		return err
	}
	cfg.Backend = settings.Backend
	store, err := state.Open(ctx, cfg.Backend, cfg.Database)
	if err != nil {
		return err
	}
	defer store.Close()
	manager := &control{ctx: ctx, cfg: cfg, settings: settings, llm: llm, log: logger, store: store}
	if err := manager.configureAX(ctx); err != nil {
		return err
	}
	if manager.ax != nil {
		defer manager.ax.Executor.Close()
	}
	handler, err := manager.handler()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return err
	}

	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	if cfg.AX != nil {
		server.WriteTimeout = 95 * time.Second
	}
	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	var group sync.WaitGroup
	if manager.settings.Running {
		manager.start()
	}
	for id, def := range manager.settings.Additional {
		if def.Running {
			manager.others[id].run(id, ctx, store, cfg.Workers, logger)
		}
	}
	if manager.ax != nil {
		group.Go(func() { manager.ax.Run(workerCtx) })
		group.Go(func() { manager.ax.RunDeliveries(workerCtx) })
	}
	group.Go(func() { orchestration.Maintain(workerCtx, store, cfg.Retention, logger) })
	logger.Info("incident gateway listening", "address", listener.Addr().String(), "workers", cfg.Workers)
	done := make(chan error, 1)
	go func() {
		if cfg.AX != nil && cfg.AX.TLSCert != "" {
			done <- server.ServeTLS(listener, cfg.AX.TLSCert, cfg.AX.TLSKey)
		} else {
			done <- server.Serve(listener)
		}
	}()

	select {
	case <-ctx.Done():
	case err = <-done:
	}
	stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = server.Close()
	}
	manager.mu.Lock()
	manager.stop()
	for _, g := range manager.others {
		g.stop()
	}
	manager.mu.Unlock()
	group.Wait()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return shutdownErr
}
