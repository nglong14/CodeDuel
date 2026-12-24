package reaper

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

const eventKindMatchFinalized = "match-finalized"

func buildFailedResultEvents(ctx context.Context, submissionID, requestID, matchID, playerID uuid.UUID, players [2]uuid.UUID, totalTests int) ([]bus.Notification, error) {
	if submissionID == uuid.Nil || requestID == uuid.Nil || matchID == uuid.Nil || playerID == uuid.Nil || totalTests < 0 ||
		players[0] == uuid.Nil || players[1] == uuid.Nil || players[0] == players[1] ||
		(playerID != players[0] && playerID != players[1]) {
		return nil, errors.New("build failed result events: invalid arguments")
	}

	failureKind := "infrastructure_error"
	events := make([]bus.Notification, 0, len(players))
	for _, recipientID := range players {
		data := proto.ResultData{
			EventID:      proto.StableEventID(proto.InfrastructureFailedEventKind, submissionID, recipientID).String(),
			RequestID:    requestID.String(),
			SubmissionID: submissionID.String(),
			MatchID:      matchID.String(),
			PlayerID:     playerID.String(),
			Verdict:      proto.VerdictFailed,
			TestsPassed:  0,
			TotalTests:   totalTests,
			FailureKind:  &failureKind,
		}
		event, err := proto.EncodeJudgeCompletedV1(ctx, proto.JudgeCompletedV1Data{ResultData: data, RecipientID: recipientID.String()})
		if err != nil {
			return nil, fmt.Errorf("build failed result event for %s: %w", recipientID, err)
		}
		events = append(events, bus.Notification{Recipients: []uuid.UUID{recipientID}, Event: event})
	}
	return events, nil
}

func buildMatchEndEvents(
	matchID uuid.UUID,
	players [2]uuid.UUID,
	scores [2]int,
	totalTests int,
	winner uuid.NullUUID,
) ([]bus.Notification, error) {
	if matchID == uuid.Nil || totalTests < 0 ||
		players[0] == uuid.Nil || players[1] == uuid.Nil || players[0] == players[1] ||
		scores[0] < 0 || scores[1] < 0 {
		return nil, errors.New("build match end events: invalid arguments")
	}
	if winner.Valid && winner.UUID != players[0] && winner.UUID != players[1] {
		return nil, errors.New("build match end events: winner is not a match player")
	}

	events := make([]bus.Notification, 0, len(players))
	for index, recipientID := range players {
		data := proto.MatchEndData{
			EventID:     proto.StableEventID(eventKindMatchFinalized, matchID, recipientID).String(),
			MatchID:     matchID.String(),
			TestsPassed: scores[index],
			TotalTests:  totalTests,
		}
		if winner.Valid {
			data.WinnerID = winner.UUID.String()
			if recipientID == winner.UUID {
				data.Outcome = proto.OutcomeWin
			} else {
				data.Outcome = proto.OutcomeLoss
			}
		} else {
			data.Outcome = proto.OutcomeDraw
		}
		notification, err := bus.ClientNotification(recipientID, proto.TypeMatchEnd, data)
		if err != nil {
			return nil, fmt.Errorf("build match end event for %s: %w", recipientID, err)
		}
		notification.Event.Metadata = map[string]string{proto.HeaderEventID: data.EventID}
		events = append(events, notification)
	}
	return events, nil
}

func (s *service) publishEvents(ctx context.Context, events []bus.Notification) error {
	if len(events) == 0 {
		return nil
	}
	var publishErrors []error
	for _, event := range events {
		if err := s.publish(ctx, event); err != nil {
			publishErrors = append(publishErrors, fmt.Errorf("publish to %s: %w", event.Recipients, err))
		}
	}
	return errors.Join(publishErrors...)
}
