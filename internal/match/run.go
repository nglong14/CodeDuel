package match

import (
	"context"
	"errors"
	"fmt"

	"github.com/nglong14/CodeDuel/internal/app"
	"github.com/nglong14/CodeDuel/internal/redisx"
	"github.com/nglong14/CodeDuel/internal/submission"
)

func Run(ctx context.Context, deps *app.Dependencies) error {
	if deps.Config.Match.Duration.Milliseconds() <= 0 {
		return fmt.Errorf("match duration must be at least one millisecond")
	}
	relay, err := submission.NewRelay(
		deps.Logger,
		deps.Postgres,
		deps.Bus,
		deps.Config.Match.SubmissionDispatchInterval,
		submission.DefaultDispatchBatchSize,
	)
	if err != nil {
		return err
	}
	backlog, err := submission.ObserveBacklog(deps.Postgres)
	if err != nil {
		return fmt.Errorf("observe submission backlog: %w", err)
	}
	defer func() { _ = backlog.Unregister() }()
	queue := redisx.NewQueue(deps.Redis, redisx.DefaultScanLimit)
	service, err := newService(
		deps.Logger,
		queue,
		func(callCtx context.Context, players [2]redisx.QueueMember) (CreatedMatch, error) {
			return createMatch(callCtx, deps.Postgres, deps.Config.Match.Duration, players)
		},
		redisx.PublishNotification(deps.Redis),
	)
	if err != nil {
		return err
	}

	deps.Logger.Info("ready",
		"redis_addr", deps.Config.Redis.Addr,
		"match_duration", deps.Config.Match.Duration,
	)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	relayDone := make(chan error, 1)
	go func() {
		relayDone <- runSubmissionRelay(runCtx, deps.Logger, relay, deps.Config.Match.SubmissionDispatchInterval)
	}()
	err = service.run(runCtx)
	cancel()
	relayErr := <-relayDone
	if err == nil && relayErr != nil && !errors.Is(relayErr, context.Canceled) {
		err = relayErr
	}
	deps.Logger.Info("shutting down")
	return err
}
