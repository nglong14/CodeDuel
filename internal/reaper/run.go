package reaper

import (
	"context"

	"github.com/nglong14/CodeDuel/internal/app"
	"github.com/nglong14/CodeDuel/internal/redisx"
	"golang.org/x/sync/errgroup"
)

func Run(ctx context.Context, deps *app.Dependencies) error {
	service, err := newService(
		deps.Logger,
		deps.Postgres,
		redisx.PublishNotification(deps.Redis),
		deps.Config.Reaper,
	)
	if err != nil {
		return err
	}

	deps.Logger.Info("ready",
		"redis_addr", deps.Config.Redis.Addr,
		"interval", deps.Config.Reaper.Interval,
		"max_attempts", deps.Config.Reaper.MaxAttempts,
		"batch_size", deps.Config.Reaper.BatchSize,
	)
	group, runCtx := errgroup.WithContext(ctx)
	group.Go(func() error { return service.run(runCtx) })
	group.Go(func() error { return deps.Bus.RunDeadLetters(runCtx, service.handleDeadLetter) })
	err = group.Wait()
	deps.Logger.Info("shutting down")
	return err
}
