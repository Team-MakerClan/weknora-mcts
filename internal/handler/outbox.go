package handler

import (
	"net/http"
	"strconv"

	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

// OutboxHandler exposes the MCTS inference outbox for operations: backlog
// stats, a filtered list, and a replay escape hatch for failed/skipped rows.
type OutboxHandler struct {
	repo interfaces.InferenceOutboxRepository
}

// NewOutboxHandler builds the outbox admin handler.
func NewOutboxHandler(repo interfaces.InferenceOutboxRepository) *OutboxHandler {
	return &OutboxHandler{repo: repo}
}

func (h *OutboxHandler) available(c *gin.Context) bool {
	if h == nil || h.repo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": 1, "msg": "outbox not available"})
		return false
	}
	return true
}

// GetStats serves GET /api/v1/system/mcts/outbox/stats.
func (h *OutboxHandler) GetStats(c *gin.Context) {
	if !h.available(c) {
		return
	}
	stats, err := h.repo.Stats(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": 1, "msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "msg": "success", "data": stats})
}

// List serves GET /api/v1/system/mcts/outbox?status=&limit=.
func (h *OutboxHandler) List(c *gin.Context) {
	if !h.available(c) {
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "100"))
	rows, err := h.repo.List(c.Request.Context(), c.Query("status"), limit)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": 1, "msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "msg": "success", "data": rows})
}

// Replay serves POST /api/v1/system/mcts/outbox/:id/replay. Only skipped and
// failed rows can be replayed; others are left untouched.
func (h *OutboxHandler) Replay(c *gin.Context) {
	if !h.available(c) {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"code": 1, "msg": "invalid id"})
		return
	}
	if err := h.repo.Replay(c.Request.Context(), id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": 1, "msg": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "msg": "success"})
}
