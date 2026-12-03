package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/balanceregister"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

type BalanceRegisterHandler struct{ Store *balanceregister.Store }

func (h *BalanceRegisterHandler) List(c *gin.Context) {
	f := c.DefaultQuery("filter", "all")
	if f != "all" && f != "low" && f != "checked" {
		response.BadRequest(c, "Invalid balance register filter")
		return
	}
	page, size := response.ParsePagination(c)
	if page > 1000000 || size > 100 || len([]rune(c.Query("search"))) > 100 {
		response.BadRequest(c, "Invalid pagination or search")
		return
	}
	list, err := h.Store.List(c.Request.Context(), time.Now(), f, c.Query("search"), page, size)
	if !response.ErrorFrom(c, err) {
		response.Success(c, list)
	}
}
func (h *BalanceRegisterHandler) Candidates(c *gin.Context) {
	search := c.Query("search")
	if len([]rune(search)) > 100 {
		response.BadRequest(c, "Search exceeds 100 characters")
		return
	}
	items, err := h.Store.Candidates(c.Request.Context(), search)
	if !response.ErrorFrom(c, err) {
		response.Success(c, gin.H{"items": items})
	}
}

func (h *BalanceRegisterHandler) UpdateSettings(c *gin.Context) {
	var req struct {
		Threshold json.Number `json:"threshold" binding:"required"`
	}
	const invalid = "Enter a daily spending threshold from $0.01 to $1,000,000,000 with at most two decimal places"
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, invalid)
		return
	}
	err := h.Store.SetThreshold(c.Request.Context(), req.Threshold.String())
	if errors.Is(err, balanceregister.ErrInvalidThreshold) {
		response.BadRequest(c, invalid)
		return
	}
	if !response.ErrorFrom(c, err) {
		response.Success(c, gin.H{"threshold": req.Threshold})
	}
}

func balanceRegisterIDs(c *gin.Context) (int64, int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(c, "Invalid user ID")
		return 0, 0, false
	}
	admin, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || admin.UserID <= 0 {
		response.Unauthorized(c, "Administrator required")
		return 0, 0, false
	}
	return id, admin.UserID, true
}
func balanceRegisterResult(c *gin.Context, err error, result gin.H) {
	switch {
	case err == nil:
		result["success"] = true
		response.Success(c, result)
	case errors.Is(err, sql.ErrNoRows):
		response.NotFound(c, "User or balance register entry not found")
	case errors.Is(err, balanceregister.ErrConflict):
		response.Error(c, http.StatusConflict, "The removal has changed; refresh the list")
	default:
		response.ErrorFrom(c, err)
	}
}
func (h *BalanceRegisterHandler) Register(c *gin.Context) {
	id, actor, ok := balanceRegisterIDs(c)
	if !ok {
		return
	}
	balanceRegisterResult(c, h.Store.Register(c.Request.Context(), id, actor), gin.H{})
}
func (h *BalanceRegisterHandler) Remove(c *gin.Context) {
	id, actor, ok := balanceRegisterIDs(c)
	if !ok {
		return
	}
	stamp, err := h.Store.Remove(c.Request.Context(), id, actor)
	balanceRegisterResult(c, err, gin.H{"removed_at": stamp})
}
func (h *BalanceRegisterHandler) Restore(c *gin.Context) {
	id, actor, ok := balanceRegisterIDs(c)
	if !ok {
		return
	}
	var req struct {
		RemovedAt time.Time `json:"removed_at" binding:"required"`
	}
	if c.ShouldBindJSON(&req) != nil || req.RemovedAt.IsZero() {
		response.BadRequest(c, "Expected removed_at from the removal")
		return
	}
	balanceRegisterResult(c, h.Store.Restore(c.Request.Context(), id, actor, req.RemovedAt), gin.H{})
}
func (h *BalanceRegisterHandler) Check(c *gin.Context) {
	id, actor, ok := balanceRegisterIDs(c)
	if !ok {
		return
	}
	var req struct {
		Checked *bool `json:"checked" binding:"required"`
	}
	if c.ShouldBindJSON(&req) != nil || req.Checked == nil {
		response.BadRequest(c, "Expected checked flag")
		return
	}
	balanceRegisterResult(c, h.Store.Check(c.Request.Context(), id, actor, *req.Checked, time.Now()), gin.H{})
}
