package handler

import (
	stderrors "errors"
	"net/http"
	"strconv"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// WikiInferenceHandler exposes the MCTS inference run and revert APIs.
type WikiInferenceHandler struct {
	inference interfaces.WikiInferenceService
	kbService interfaces.KnowledgeBaseService
}

// NewWikiInferenceHandler creates the handler.
func NewWikiInferenceHandler(
	inference interfaces.WikiInferenceService,
	kbService interfaces.KnowledgeBaseService,
) *WikiInferenceHandler {
	return &WikiInferenceHandler{inference: inference, kbService: kbService}
}

func (h *WikiInferenceHandler) validateWikiKB(c *gin.Context) (string, uint64, bool) {
	ctx := c.Request.Context()
	kbID := secutils.SanitizeForLog(c.Param("kb_id"))
	tenantID := c.GetUint64(types.TenantIDContextKey.String())
	if kbID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Knowledge base ID is required"})
		return "", 0, false
	}
	kb, err := h.kbService.GetKnowledgeBaseByID(ctx, kbID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Knowledge base not found"})
		return "", 0, false
	}
	if !kb.IsWikiEnabled() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Wiki feature is not enabled for this knowledge base"})
		return "", 0, false
	}
	return kbID, tenantID, true
}

// Run starts an inference run (async by default).
func (h *WikiInferenceHandler) Run(c *gin.Context) {
	kbID, tenantID, ok := h.validateWikiKB(c)
	if !ok {
		return
	}
	var req types.WikiInferenceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	req.KnowledgeBaseID = kbID
	req.TenantID = tenantID
	// The API is asynchronous unless the caller explicitly asks for a dry run
	// or a synchronous execution.
	if !req.DryRun && !req.Async {
		req.Async = true
	}

	run, err := h.inference.Run(c.Request.Context(), &req)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": run})
}

// Revert reverts inferred links produced by one run.
func (h *WikiInferenceHandler) Revert(c *gin.Context) {
	kbID, tenantID, ok := h.validateWikiKB(c)
	if !ok {
		return
	}
	var req types.WikiInferenceRevertRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	req.KnowledgeBaseID = kbID
	req.TenantID = tenantID
	reverted, err := h.inference.Revert(c.Request.Context(), &req)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"reverted": reverted}})
}

// ListRuns lists inference runs of one knowledge base.
func (h *WikiInferenceHandler) ListRuns(c *gin.Context) {
	kbID, _, ok := h.validateWikiKB(c)
	if !ok {
		return
	}
	page := parseIntQuery(c, "page", 1)
	pageSize := parseIntQuery(c, "page_size", 20)
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 20
	}
	runs, total, err := h.inference.ListRuns(c.Request.Context(), kbID, pageSize, (page-1)*pageSize)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": runs, "total": total, "page": page, "page_size": pageSize})
}

// GetRun returns one run with its candidate edges.
func (h *WikiInferenceHandler) GetRun(c *gin.Context) {
	kbID, _, ok := h.validateWikiKB(c)
	if !ok {
		return
	}
	runID := c.Param("run_id")
	view, err := h.inference.GetRun(c.Request.Context(), kbID, runID)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": view})
}

func parseIntQuery(c *gin.Context, key string, fallback int) int {
	raw := c.Query(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func (h *WikiInferenceHandler) writeError(c *gin.Context, err error) {
	ctx := c.Request.Context()
	switch {
	case stderrors.Is(err, service.ErrMCTSDisabled),
		stderrors.Is(err, service.ErrNotWikiKnowledgeBase):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case stderrors.Is(err, service.ErrInferenceRunInFlight):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case stderrors.Is(err, gorm.ErrRecordNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "inference run not found"})
	default:
		logger.ErrorWithFields(ctx, err, nil)
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
}
