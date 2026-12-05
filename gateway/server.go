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
	// Custom incident backends can implement workflow history or use a local companion database.
	var taskFallback *state.Store
	if _, ok := store.(state.WorkflowTaskBackend); !ok {
		taskFallback, err = state.OpenStore(ctx, cfg.ControlFile+".workflow-tasks.sqlite")
		if err != nil {
			return err
		}
		defer taskFallback.Close()
		manager.taskStore = taskFallback
	}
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
	if taskFallback != nil {
		group.Go(func() { orchestration.Maintain(workerCtx, taskFallback, cfg.Retention, logger) })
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
	manager.tasksClosing = true
	for _, task := range manager.activeTasks {
		task.cancel(context.Canceled)
	}
	manager.stop()
	for _, g := range manager.others {
		g.stop()
	}
	manager.mu.Unlock()
	manager.taskWorkers.Wait()
	group.Wait()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return shutdownErr
}
