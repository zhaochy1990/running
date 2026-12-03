package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/storage"
)

const wechatFriendInvitation = "wechat_friend"

type FriendInvitationStore interface {
	FriendInvitationSummary(context.Context, string) (storage.FriendInvitationSummary, error)
	IssueFriendInvitationCode(context.Context, string) (string, error)
	ValidateFriendInvitation(context.Context, string) (bool, error)
	AcceptFriendInvitation(context.Context, string, time.Time) (string, time.Time, error)
}

type friendInvitationRoutes struct {
	store FriendInvitationStore
	log   *zap.Logger
}

type friendInvitationRequest struct {
	Channel string `json:"channel"`
	Code    string `json:"code"`
}

type friendInvitationResponse struct {
	Valid           bool       `json:"valid"`
	InvitationToken string     `json:"invitation_token,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
}

func (r friendInvitationRoutes) registerPublic(engine *gin.Engine) {
	if r.store == nil {
		return
	}
	group := engine.Group("/api/public/invitations", limitBody(1024))
	group.POST("/validate", r.validate)
	group.POST("/accept", r.accept)
}

func (r friendInvitationRoutes) registerUser(authed *gin.RouterGroup) {
	if r.store == nil {
		return
	}
	group := authed.Group("/api/users/me/invitations")
	group.GET("", r.summary)
	group.POST("/code", r.issueCode)
}

func (r friendInvitationRoutes) summary(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	summary, err := r.store.FriendInvitationSummary(c.Request.Context(), uid)
	if err != nil {
		r.internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, summary)
}

func (r friendInvitationRoutes) issueCode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	code, err := r.store.IssueFriendInvitationCode(c.Request.Context(), uid)
	if errors.Is(err, storage.ErrInvitationAccountErased) {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	if err != nil {
		r.internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": code})
}

func (r friendInvitationRoutes) validate(c *gin.Context) {
	code, ok := wechatFriendCode(c)
	if !ok {
		return
	}
	valid, err := r.store.ValidateFriendInvitation(c.Request.Context(), code)
	if err != nil {
		r.internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, friendInvitationResponse{Valid: valid})
}

func (r friendInvitationRoutes) accept(c *gin.Context) {
	code, ok := wechatFriendCode(c)
	if !ok {
		return
	}
	token, expiresAt, err := r.store.AcceptFriendInvitation(c.Request.Context(), code, time.Now())
	if err != nil {
		r.internalError(c, err)
		return
	}
	var response friendInvitationResponse
	if token != "" {
		response = friendInvitationResponse{Valid: true, InvitationToken: token, ExpiresAt: &expiresAt}
	}
	c.JSON(http.StatusOK, response)
}

func wechatFriendCode(c *gin.Context) (string, bool) {
	c.Header("Cache-Control", "no-store")
	var body friendInvitationRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid invitation request"})
		return "", false
	}
	if body.Channel != wechatFriendInvitation {
		c.JSON(http.StatusOK, friendInvitationResponse{})
		return "", false
	}
	return body.Code, true
}

func (r friendInvitationRoutes) internalError(c *gin.Context, err error) {
	r.log.Error("friend invitation request failed", zapErr(err))
	c.JSON(http.StatusInternalServerError, errorResponse{Error: "invitation request failed"})
}
