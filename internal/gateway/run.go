package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/nglong14/CodeDuel/internal/app"
	accountauth "github.com/nglong14/CodeDuel/internal/auth"
	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/infrastructure"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/redisx"
	"github.com/nglong14/CodeDuel/internal/submission"
)

const (
	shutdownTimeout        = 5 * time.Second
	connectionDrainTimeout = 10 * time.Second
	presenceTTL            = 75 * time.Second
)

var upgrader = websocket.Upgrader{
	HandshakeTimeout: writeWait,
	// Keep CheckOrigin nil so Gorilla enforces its default same-origin policy.
}

func Run(ctx context.Context, deps *app.Dependencies) error {
	registry := NewRegistry()
	dispatcher, err := submission.NewDispatcher(
		deps.Postgres,
		redisx.NewJudgeQueue(deps.Redis),
		deps.Config.Match.SubmissionReenqueueAfter,
		submission.DefaultDispatchBatchSize,
	)
	if err != nil {
		return fmt.Errorf("initialize submission dispatcher: %w", err)
	}
	service := submission.NewServiceWithDispatcher(deps.Postgres, dispatcher)
	srv := &http.Server{
		Addr:              deps.Config.Gateway.Addr,
		Handler:           newHandlerWithSubmission(ctx, deps, registry, service.Accept, redisx.SubscribeUser(deps.Redis)),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		deps.Logger.Info("ready",
			"addr", srv.Addr,
			"redis_host", infrastructure.RedisHost(deps.Config.Redis.URL, deps.Config.Redis.Addr),
		)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			deps.Logger.Info("http shutdown", "err", err)
		}
		registry.CloseAll()
		if !registry.WaitWithTimeout(connectionDrainTimeout) {
			deps.Logger.Warn("connection drain timed out; exiting with sockets still closing",
				"timeout", connectionDrainTimeout,
			)
		}
		return ctx.Err()
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return ctx.Err()
		}
		return err
	}
}

func newHandler(ctx context.Context, deps *app.Dependencies, registry *Registry) http.Handler {
	return newHandlerWithSubmission(ctx, deps, registry, nil, redisx.SubscribeUser(deps.Redis))
}

func newHandlerWithSubmission(
	ctx context.Context,
	deps *app.Dependencies,
	registry *Registry,
	acceptSubmission func(context.Context, submission.Request) (uuid.UUID, error),
	subscribe bus.SubscribeUser,
) http.Handler {
	mux := http.NewServeMux()
	authHandlers := newAuthHTTP(deps)
	matchHandlers := newMatchHTTP(deps)
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /readyz", handleReadyz(deps))
	mux.HandleFunc("POST /api/auth/register", authHandlers.register)
	mux.HandleFunc("POST /api/auth/login", authHandlers.login)
	mux.HandleFunc("GET /api/me", authHandlers.me)
	mux.HandleFunc("GET /api/me/match", matchHandlers.current)
	mux.HandleFunc("GET /api/matches/{id}", matchHandlers.byID)
	mux.HandleFunc("GET /ws", handleWS(ctx, deps, registry, acceptSubmission, subscribe))
	return mux
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func handleWS(
	ctx context.Context,
	deps *app.Dependencies,
	registry *Registry,
	acceptSubmission func(context.Context, submission.Request) (uuid.UUID, error),
	subscribe bus.SubscribeUser,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, err := AuthenticateWebSocket(
			r.Context(),
			r,
			deps.Config.Gateway.JWTSecret,
			accountauth.NewService(deps.Postgres),
		)
		if err != nil {
			deps.Logger.Info("unauthorized", "err", err)
			if errors.Is(err, errUnauthorized) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			} else {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			}
			return
		}
		userID := principal.User.ID

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			deps.Logger.Info("upgrade failed", "user_id", userID, "err", err)
			return
		}

		c := newConn(userID, ws, registry)
		c.tokenExpiresAt = principal.ExpiresAt
		c.ctx = ctx
		c.logger = deps.Logger
		c.acceptSubmission = acceptSubmission
		queue := redisx.NewQueue(deps.Redis, redisx.DefaultScanLimit)
		c.enqueue = func(callCtx context.Context, member redisx.QueueMember) error {
			return enqueueForMatch(callCtx, deps.Postgres, queue, member)
		}
		c.dequeue = queue.Dequeue
		c.refreshPresence = func(callCtx context.Context) error {
			refreshed, refreshErr := deps.Redis.Expire(callCtx, c.presenceKey, presenceTTL).Result()
			if refreshErr != nil {
				return refreshErr
			}
			if !refreshed {
				return errors.New("presence lease no longer exists")
			}
			return nil
		}
		if err := deps.Redis.Set(r.Context(), c.presenceKey, "1", presenceTTL).Err(); err != nil {
			deps.Logger.Warn("initial presence failed", "user_id", userID, "err", err)
			c.closeSetupFailure()
			return
		}

		sub, err := subscribe(r.Context(), userID)
		if err != nil {
			deps.Logger.Warn("subscribe failed", "user_id", userID, "err", err)
			c.closeSetupFailure()
			deletePresence(deps, c.presenceKey)
			return
		}
		c.onClose = func() {
			_ = sub.Close()
			deletePresence(deps, c.presenceKey)
		}
		if !registry.Add(c) {
			c.cleanup()
			return
		}
		ready, err := proto.Encode(proto.TypeReady, proto.ReadyData{UserID: userID.String()})
		if err != nil {
			deps.Logger.Warn("encode ready failed", "user_id", userID, "err", err)
			c.closeSetupFailure()
			c.cleanup()
			return
		}
		c.Send(ready)
		go fanout(sub.Messages(), c)
		deps.Logger.Info("connected", "user_id", userID, "connection_id", c.connectionID)
		registry.Serve(c)
		deps.Logger.Info("disconnected", "user_id", userID, "connection_id", c.connectionID)
	}
}

func deletePresence(deps *app.Dependencies, key string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), writeWait)
	defer cancel()
	if err := deps.Redis.Del(cleanupCtx, key).Err(); err != nil {
		deps.Logger.Warn("delete presence failed", "err", err)
	}
}
