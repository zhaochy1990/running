package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/storage"
)

const maxPaceCalculationBytes = 16 * 1024

type PaceFavoriteStore interface {
	ListPaceFavorites(context.Context, string) ([]storage.PaceFavorite, error)
	CreatePaceFavorite(context.Context, string, string, json.RawMessage) (storage.PaceFavorite, bool, error)
	DeletePaceFavorite(context.Context, string, uint64) (bool, error)
}

type paceFavoriteRoutes struct {
	store PaceFavoriteStore
	log   *zap.Logger
}

func (f paceFavoriteRoutes) register(rg *gin.RouterGroup) {
	if f.store == nil {
		return
	}
	favorites := rg.Group("/api/users/me/pace-calculator/favorites", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
	})
	favorites.GET("", f.list)
	favorites.POST("", f.create)
	favorites.DELETE("/:id", f.delete)
}

func (f paceFavoriteRoutes) list(c *gin.Context) {
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	favorites, err := f.store.ListPaceFavorites(c.Request.Context(), uid)
	if err != nil {
		f.internalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"favorites": favorites})
}

func (f paceFavoriteRoutes) create(c *gin.Context) {
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	var body struct {
		Name        string          `json:"name"`
		Calculation paceCalculation `json:"calculation"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_body", "detail": "Expected a JSON favorite with name and calculation"})
		return
	}
	if trimPaceInput(body.Name) == "" || utf8.RuneCountInString(body.Name) > 24 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"code": "invalid_name", "detail": "Name must contain 1 to 24 characters"})
		return
	}
	if !body.Calculation.valid() {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"code": "invalid_calculation", "detail": "Invalid pace calculation inputs"})
		return
	}
	calculation, err := json.Marshal(body.Calculation)
	if err != nil {
		f.internalError(c, err)
		return
	}
	if len(calculation) > maxPaceCalculationBytes {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"code": "invalid_calculation", "detail": "Calculation exceeds 16 KiB"})
		return
	}
	favorite, created, err := f.store.CreatePaceFavorite(c.Request.Context(), uid, body.Name, calculation)
	if errors.Is(err, storage.ErrPaceFavoriteLimit) {
		c.JSON(http.StatusConflict, gin.H{"code": "pace_favorite_limit", "detail": fmt.Sprintf("The account already has %d pace favorites", storage.MaxPaceFavorites)})
		return
	}
	if errors.Is(err, storage.ErrPaceFavoriteAccountErased) {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	if err != nil {
		f.internalError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, favorite)
}

func (f paceFavoriteRoutes) delete(c *gin.Context) {
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	id, ok := parseUintParam(c, "id")
	if !ok {
		return
	}
	deleted, err := f.store.DeletePaceFavorite(c.Request.Context(), uid, id)
	if err != nil {
		f.internalError(c, err)
		return
	}
	if !deleted {
		c.JSON(http.StatusNotFound, gin.H{"code": "pace_favorite_not_found", "detail": "Pace favorite not found"})
		return
	}
	c.Status(http.StatusNoContent)
}

func (f paceFavoriteRoutes) internalError(c *gin.Context, err error) {
	f.log.Error("pace favorites request failed", zap.Error(err))
	c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
}
