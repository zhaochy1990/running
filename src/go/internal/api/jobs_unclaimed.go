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
