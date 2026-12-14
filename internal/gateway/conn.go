package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/redisx"
	"github.com/nglong14/CodeDuel/internal/submission"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 256 << 10
	sendBufSize    = 16
)

// conn wraps a WebSocket so reader, heartbeat, and pub/sub never write concurrently.
type conn struct {
	ctx              context.Context
	userID           uuid.UUID
	connectionID     uuid.UUID
	presenceKey      string
	route            string
	ws               *websocket.Conn
	send             chan []byte
	closed           chan struct{}
	writeMu          sync.Mutex
	deliveryMu       sync.Mutex
	closeOnce        sync.Once
	cleanupOnce      sync.Once
	registry         *Registry
	registered       bool
	logger           *slog.Logger
	enqueue          func(context.Context, redisx.QueueMember) error
	dequeue          func(context.Context, redisx.QueueMember) (bool, error)
	acceptSubmission func(context.Context, submission.Request) (uuid.UUID, error)
	refreshPresence  func(context.Context) error
	onClose          func()
	tokenExpiresAt   time.Time
}

func newConn(userID uuid.UUID, ws *websocket.Conn, registry *Registry) *conn {
	connectionID := uuid.New()
	return &conn{
		ctx:          context.Background(),
		userID:       userID,
		connectionID: connectionID,
		presenceKey:  redisx.PresenceKey(userID, connectionID),
		route:        redisx.UserChannel(userID),
		ws:           ws,
		send:         make(chan []byte, sendBufSize),
		closed:       make(chan struct{}),
		registry:     registry,
		logger:       slog.Default(),
	}
}

func (c *conn) serve() {
	go c.writePump()
	c.readPump()
	c.cleanup()
}

func (c *conn) cleanup() {
	c.cleanupOnce.Do(func() {
		defer c.registry.Done(c)
		c.registry.Remove(c)
		if c.onClose != nil {
			c.onClose()
		}
		c.close()
	})
}

func (c *conn) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		if c.ws != nil {
			_ = c.ws.Close()
		}
	})
}

func (c *conn) closeSetupFailure() {
	if c.ws != nil {
		c.writeMu.Lock()
		_ = c.ws.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "connection setup failed"),
			time.Now().Add(writeWait),
		)
		c.writeMu.Unlock()
	}
	c.close()
}

func (c *conn) Send(msg []byte) bool {
	select {
	case c.send <- msg:
		return true
	case <-c.closed:
	default:
		c.close()
	}
	return false
}

func (c *conn) write(messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return c.ws.WriteMessage(messageType, data)
}

func (c *conn) readPump() {
	c.ws.SetReadLimit(maxMessageSize)
	_ = c.ws.SetReadDeadline(time.Now().Add(pongWait))
	c.ws.SetPongHandler(func(string) error {
		if err := c.ws.SetReadDeadline(time.Now().Add(pongWait)); err != nil {
			return err
		}
		if c.refreshPresence != nil {
			if err := c.refreshPresence(c.ctx); err != nil {
				c.logger.Warn("refresh presence failed", "user_id", c.userID, "err", err)
			}
		}
		return nil
	})

	for {
		_, raw, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		if err := c.handleAndSend(raw); err != nil {
			return
		}
	}
}

func (c *conn) handleAndSend(raw []byte) error {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	resp, err := c.handleInbound(raw)
	if err != nil {
		return err
	}
	if len(resp) > 0 {
		c.Send(resp)
	}
	return nil
}

func (c *conn) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	var expiry <-chan time.Time
	var expiryTimer *time.Timer
	if !c.tokenExpiresAt.IsZero() {
		expiryTimer = time.NewTimer(time.Until(c.tokenExpiresAt))
		expiry = expiryTimer.C
		defer expiryTimer.Stop()
	}

	for {
		select {
		case msg := <-c.send:
			if err := c.write(websocket.TextMessage, msg); err != nil {
				c.close()
				return
			}
		case <-ticker.C:
			if err := c.write(websocket.PingMessage, nil); err != nil {
				c.close()
				return
			}
		case <-expiry:
			_ = c.write(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "token expired"))
			c.close()
			return
		case <-c.closed:
			_ = c.write(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			return
		}
	}
}

type inboundIntent struct {
	typ        string
	submission proto.SubmitCodeData
}

func decodeInbound(raw []byte) (inboundIntent, string) {
	env, err := proto.Decode(raw)
	if err != nil {
		return inboundIntent{}, "invalid message"
	}

	switch env.Type {
	case proto.TypeJoinQueue:
		if err := decodeEmptyData(env.Data); err != nil {
			return inboundIntent{}, "invalid join_queue"
		}
		return inboundIntent{typ: proto.TypeJoinQueue}, ""
	case proto.TypeLeaveQueue:
		if err := decodeEmptyData(env.Data); err != nil {
			return inboundIntent{}, "invalid leave_queue"
		}
		return inboundIntent{typ: proto.TypeLeaveQueue}, ""
	case proto.TypeSubmitCode:
		data, err := proto.DecodeSubmitCodeData(env.Data)
		if err != nil {
			return inboundIntent{}, "invalid submit_code"
		}
		return inboundIntent{typ: proto.TypeSubmitCode, submission: data}, ""
	default:
		return inboundIntent{}, "unknown message type"
	}
}

func (c *conn) handleInbound(raw []byte) ([]byte, error) {
	intent, protocolErr := decodeInbound(raw)
	if protocolErr != "" {
		return encodeError(protocolErr)
	}

	switch intent.typ {
	case proto.TypeJoinQueue:
		if c.enqueue == nil {
			return encodeErrorCode("queue_unavailable", "unable to join queue")
		}
		member := c.queueMember()
		if err := c.enqueue(c.ctx, member); err != nil {
			c.logger.Warn("enqueue failed", "user_id", c.userID, "err", err)
			var activeErr *alreadyInActiveMatchError
			if errors.As(err, &activeErr) {
				return proto.Encode(proto.TypeError, proto.ErrorData{
					Code:    "already_in_match",
					Message: "player already has an active match",
					MatchID: activeErr.matchID.String(),
				})
			}
			return encodeErrorCode("queue_unavailable", "unable to join queue")
		}
		return proto.Encode(proto.TypeQueued, proto.QueuedData{})
	case proto.TypeLeaveQueue:
		if c.dequeue == nil {
			return encodeErrorCode("queue_unavailable", "unable to leave queue")
		}
		removed, err := c.dequeue(c.ctx, c.queueMember())
		if err != nil {
			c.logger.Warn("dequeue failed", "user_id", c.userID, "err", err)
			return encodeErrorCode("queue_unavailable", "unable to leave queue")
		}
		return proto.Encode(proto.TypeQueueLeft, proto.QueueLeftData{Removed: removed})
	case proto.TypeSubmitCode:
		if c.acceptSubmission == nil {
			return encodeError("unable to accept submission")
		}
		matchID, _ := uuid.Parse(intent.submission.MatchID)
		requestID, _ := uuid.Parse(intent.submission.RequestID)
		ctx, span := telemetry.Tracer.Start(c.ctx, "gateway.submit_code")
		defer span.End()
		span.SetAttributes(attribute.String("match.id", matchID.String()))
		submissionID, err := c.acceptSubmission(ctx, submission.Request{
			PlayerID:  c.userID,
			MatchID:   matchID,
			RequestID: requestID,
			Language:  intent.submission.Language,
			Code:      intent.submission.Code,
		})
		if err != nil {
			span.SetStatus(codes.Error, "submission rejected")
			c.logger.WarnContext(ctx, "accept submission failed", "user_id", c.userID, "err", err)
			return encodeSubmissionError(err, intent.submission.RequestID)
		}
		span.SetAttributes(attribute.String("submission.id", submissionID.String()))
		return proto.Encode(proto.TypeJudging, proto.JudgingData{
			RequestID:    intent.submission.RequestID,
			SubmissionID: submissionID.String(),
		})
	default:
		return encodeError("unknown message type")
	}
}

func (c *conn) queueMember() redisx.QueueMember {
	return redisx.QueueMember{
		UserID:      c.userID,
		PresenceKey: c.presenceKey,
		Route:       c.route,
	}
}

func decodeEmptyData(raw json.RawMessage) error {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&proto.JoinQueueData{}); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data")
	}
	return nil
}

func encodeError(message string) ([]byte, error) {
	return proto.Encode(proto.TypeError, proto.ErrorData{Message: message})
}

func encodeErrorCode(code, message string) ([]byte, error) {
	return proto.Encode(proto.TypeError, proto.ErrorData{Code: code, Message: message})
}

func encodeSubmissionError(err error, requestID string) ([]byte, error) {
	encode := func(code, message string) ([]byte, error) {
		return proto.Encode(proto.TypeError, proto.ErrorData{
			Code:      code,
			Message:   message,
			RequestID: requestID,
		})
	}
	switch {
	case errors.Is(err, submission.ErrInvalidRequest):
		return encode("invalid_request", "invalid request")
	case errors.Is(err, submission.ErrNotMatchPlayer):
		return encode("not_match_player", "not a match player")
	case errors.Is(err, submission.ErrDeadlinePassed):
		return encode("deadline_passed", "deadline passed")
	case errors.Is(err, submission.ErrMatchNotFound), errors.Is(err, submission.ErrMatchNotActive):
		return encode("match_not_active", "match not active")
	case errors.Is(err, submission.ErrIdempotencyConflict):
		return encode("idempotency_conflict", "idempotency conflict")
	default:
		return encode("submission_unavailable", "unable to accept submission")
	}
}
