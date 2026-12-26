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
	Bus      *bus.JetStream
}

func NewDependencies(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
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

	broker, err := bus.OpenJetStream(ctx, cfg.NATSURL, bus.JetStreamOptions{WorkAckWait: cfg.SubmissionAckWait})
	if err != nil {
		_ = redisClient.Close()
		postgres.Close()
		return nil, fmt.Errorf("initialize submission bus: %w", err)
	}
	if err := broker.ValidateWorkLease(ctx, cfg.Judge.AttemptLease); err != nil {
		broker.Close()
		_ = redisClient.Close()
		postgres.Close()
		return nil, err
	}
	return &Dependencies{
		Bus:      broker,
		Config:   cfg,
		Logger:   logger,
		Postgres: postgres,
		Redis:    redisClient,
	}, nil
}

func (d *Dependencies) Close() {
	d.Bus.Close()
	_ = d.Redis.Close()
	d.Postgres.Close()
}
