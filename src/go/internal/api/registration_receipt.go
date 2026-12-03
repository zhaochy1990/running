package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/storage"
)

type RegistrationReceiptStore interface {
	SettleRegistrationReceipt(ctx context.Context, receipt storage.RegistrationReceipt) error
}

type registrationReceiptRequest struct {
	EventID         string    `json:"event_id"`
	UserID          string    `json:"user_id"`
	RegisteredAt    time.Time `json:"registered_at"`
	InvitationToken string    `json:"invitation_token"`
}

func (s *Service) settleRegistrationReceipt(c *gin.Context) {
	if callerFrom(c).Tier != TierInternal {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	var request registrationReceiptRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid registration receipt"})
		return
	}
	eventID, eventErr := uuid.Parse(request.EventID)
	userID, userErr := uuid.Parse(request.UserID)
	if eventErr != nil || userErr != nil || eventID == uuid.Nil || userID == uuid.Nil || request.RegisteredAt.IsZero() {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid registration receipt"})
		return
	}
	if s.registrationReceipts == nil {
		c.JSON(http.StatusServiceUnavailable, errorResponse{Error: "registration settlement unavailable"})
		return
	}

	err := s.registrationReceipts.SettleRegistrationReceipt(c.Request.Context(), storage.RegistrationReceipt{
		EventID: eventID.String(), UserID: userID.String(), RegisteredAt: request.RegisteredAt.UTC(), InvitationToken: request.InvitationToken,
	})
	if errors.Is(err, storage.ErrRegistrationEventConflict) {
		c.JSON(http.StatusConflict, errorResponse{Error: "registration event already received"})
		return
	}
	if err != nil {
		s.log.Error("settle registration receipt", zap.String("event_id", eventID.String()), zapErr(err))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "registration settlement failed"})
		return
	}
	c.Status(http.StatusNoContent)
}
