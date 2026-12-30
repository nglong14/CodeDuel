package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/config"
	"github.com/nglong14/CodeDuel/internal/infrastructure"
	"github.com/redis/go-redis/v9"
)

type Dependencies struct {
	Config   *config.Config
	Logger   *slog.Logger
	Postgres *pgxpool.Pool
	Redis    *redis.Client
	Bus      *bus.JetStream // nil for roles that do not use the broker
}

func NewDependencies(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	useBus bool,
) (*Dependencies, error) {
	postgres, err := infrastructure.NewPostgres(ctx, cfg.Postgres.DSN)
	if err != nil {
		return nil, fmt.Errorf("initialize postgres: %w", err)
	}

	redisClient, err := infrastructure.NewRedis(ctx, cfg.Redis.URL, cfg.Redis.Addr)
	if err != nil {
		postgres.Close()
		return nil, fmt.Errorf("initialize redis: %w", err)
	}

	deps := &Dependencies{
		Config:   cfg,
		Logger:   logger,
		Postgres: postgres,
		Redis:    redisClient,
	}
	if !useBus {
		return deps, nil
	}
	broker, err := bus.OpenJetStream(ctx, cfg.NATSURL, bus.JetStreamOptions{WorkAckWait: cfg.SubmissionAckWait})
	if err != nil {
		deps.Close()
		return nil, fmt.Errorf("initialize submission bus: %w", err)
	}
	deps.Bus = broker
	if err := broker.ValidateWorkLease(ctx, cfg.Judge.AttemptLease); err != nil {
		deps.Close()
		return nil, err
	}
	return deps, nil
}

func (d *Dependencies) Close() {
	if d.Bus != nil {
		d.Bus.Close()
	}
	_ = d.Redis.Close()
	d.Postgres.Close()
}
