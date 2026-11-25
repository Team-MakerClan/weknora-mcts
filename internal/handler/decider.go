package handler

import (
	"net/http"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

// DeciderHandler exposes the coarse-gate readiness. It never triggers a boot;
// it only reports what the manager already knows.
type DeciderHandler struct {
	decider interfaces.KnowledgeDecider
	judge   interfaces.KnowledgeJudge
	cfg     *config.Config
}

func NewDeciderHandler(
	decider interfaces.KnowledgeDecider, judge interfaces.KnowledgeJudge, cfg *config.Config,
) *DeciderHandler {
	return &DeciderHandler{decider: decider, judge: judge, cfg: cfg}
}

// GetStatus serves GET /api/v1/system/decider.
func (h *DeciderHandler) GetStatus(c *gin.Context) {
	status := types.DeciderStatus{
		DeciderHealth: types.DeciderHealth{State: types.DeciderStateStopped, Bypass: true},
		Counters:      types.DeciderCounters{Bands: map[string]int64{}},
	}
	if h != nil && h.decider != nil {
		status = h.decider.Status(c.Request.Context())
	}
	if h != nil && h.judge != nil {
		counters := h.judge.Status(c.Request.Context())
		status.Judge = &counters
	}
	if h != nil && h.cfg != nil {
		effective := h.cfg.EffectiveMCTS()
		status.Effective = &effective
	}
	c.JSON(http.StatusOK, gin.H{"code": 0, "msg": "success", "data": status})
}

// GetReady serves GET /ready. It returns 503 only when the gate is configured
// as required and is not ready; optional gates never fail readiness.
func (h *DeciderHandler) GetReady(c *gin.Context) {
	health := types.DeciderHealth{State: types.DeciderStateStopped, Bypass: true}
	if h != nil && h.decider != nil {
		health = h.decider.Health(c.Request.Context())
	}
	if h.required() && health.State != types.DeciderStateReady {
		c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "decider": health})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok", "decider": health})
}

func (h *DeciderHandler) required() bool {
	return h.cfg != nil && h.cfg.Decider != nil &&
		h.cfg.Decider.IsEnabled() && h.cfg.Decider.Required
}
