package api

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/zhaochy1990/stride/internal/job"
)

type unclaimedJobsRequest struct {
	OlderThan *time.Time `json:"older_than" binding:"required"`
}

func (s *Service) failUnclaimedQueuedJobs(c *gin.Context) {
	if callerFrom(c).Tier != TierInternal {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	var body unclaimedJobsRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return
	}
	if s.jobsStale == nil {
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	count, err := s.jobsStale.FailUnclaimedQueuedJobs(
		c.Request.Context(), *body.OlderThan, time.Now().UTC().Truncate(time.Millisecond), job.RollingQueueUnclaimedCode,
		[]string{job.RollingJobType}, job.IsClosableRollingRequest,
	)
	if err != nil {
		s.log.Error("fail unclaimed queued jobs failed", zapErr(err))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"failed": count})
}

func (s *Service) getInternalJobByKey(c *gin.Context) {
	if callerFrom(c).Tier != TierInternal {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	userID, key := c.Query("user_id"), c.Query("idempotency_key")
	if userID == "" || key == "" || s.jobsIdem == nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return
	}
	stored, err := s.jobsIdem.JobByIdempotencyKey(c.Request.Context(), userID, key)
	if job.IsNotFound(err) {
		c.JSON(http.StatusNotFound, errorResponse{Error: "not found"})
		return
	}
	if err != nil {
		s.log.Error("internal job lookup by key failed", zapErr(err))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	c.JSON(http.StatusOK, toJobStateResponse(stored))
}
