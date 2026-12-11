package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type h3PrepareResult int

const (
	h3PrepareReady       h3PrepareResult = iota // 已预留并认领，可以向上游提交（或重放校验）
	h3PrepareResponded                          // 已向客户端写出响应，流程结束
	h3PrepareNextAccount                        // 这个账号不能接这个请求，且尚未预留；换下一个账号
)

func h3IdempotencyID(c *gin.Context) string {
	id := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if id == "" {
		id = strings.TrimSpace(c.GetHeader("X-Client-Request-ID"))
	}
	return id
}

func writeH3Replay(c *gin.Context, snap *service.CompShareH3Snapshot) {
	taskID := snap.TaskID
	if taskID == "" {
		taskID = snap.RequestID
	}
	status := "unknown"
	if snap.Settled && snap.TaskID == "" {
		status = "failed"
	}
	c.Header("X-Media-Billing-Mode", snap.BillingMode())
	c.JSON(202, gin.H{"id": taskID, "request_id": taskID, "status": status, "billing_mode": snap.BillingMode(), "idempotent_replay": true, "message": "Query the original request"})
}

// Precharge through the same unified billing command before the only allowed POST.
func (h *OpenAIGatewayHandler) prepareCompShareH3(c *gin.Context, key *service.APIKey, account *service.Account, body []byte) h3PrepareResult {
	id := h3IdempotencyID(c)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 30*time.Second)
	defer cancel()
	snap, err := h.gatewayService.PrepareCompShareH3(ctx, key, account, body, id)
	if err != nil {
		if errors.Is(err, service.ErrH3VendorIneligible) {
			c.Set(h3IneligibleContextKey, err)
			return h3PrepareNextAccount
		}
		if errors.Is(err, service.ErrH3LineUnavailable) {
			// 账号不属于这条线路（上游不对，或映射里已没有线路名）：不预留，换账号；没有账号就回「线路不可用」。
			return h3PrepareNextAccount
		}
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return h3PrepareResponded
	}
	if snap.AccountID != account.ID {
		h.errorResponse(c, 409, "h3_original_account_required", "Query the original request")
		return h3PrepareResponded
	}
	if snap.NeedsSubmissionVerification() && account.IsMetasoH3Account() {
		// 上次提交可能已经建单也可能没有：用同一幂等键向原上游再确认一次，
		// 同参数同键上游会返回原任务而不是新建，不会重复扣费。不重新预留，也不换上游。
		snap.Verify = true
		c.Header("X-Media-Billing-Mode", snap.BillingMode())
		c.Set(service.CompShareH3ContextKey, snap)
		return h3PrepareReady
	}
	if snap.Dispatched || snap.Settled {
		writeH3Replay(c, snap)
		return h3PrepareResponded
	}
	result := &service.OpenAIForwardResult{RequestID: snap.RequestID, Model: snap.PublicModel(), BillingModel: service.CompShareH3Model, UpstreamModel: service.CompShareH3Model, VideoCount: 1, VideoResolution: snap.Resolution, VideoDurationSeconds: snap.Duration, CompShareH3: snap}
	// 用户可见的模型名恒为 MiniMax-H3；实际走了哪条线路只记在映射链里，管理员 DTO 才返回它，用来按线路看用量。
	// UpstreamModel 保持 MiniMax-H3：它参与时长归一与账号定价规则匹配，改成线路名有计价风险。
	usageInput := &service.OpenAIRecordUsageInput{Result: result, APIKey: key, User: key.User, Account: account, APIKeyService: h.apiKeyService, RequestPayloadHash: snap.PayloadHash, InboundEndpoint: GetInboundEndpoint(c), UpstreamEndpoint: service.H3UpstreamPath(account), QuotaPlatform: service.QuotaPlatform(c.Request.Context(), key)}
	usageInput.ModelMappingChain = service.CompShareH3Model + "→" + snap.ActualLineModel()
	if err = h.gatewayService.RecordUsage(ctx, usageInput); err != nil {
		if isH3MediaQuotaError(err) {
			mediaQuotaError(c, err)
			return h3PrepareResponded
		}
		if errors.Is(err, service.ErrInsufficientBalance) {
			h.errorResponse(c, 402, "insufficient_balance", "Insufficient balance for the H3 reservation")
			return h3PrepareResponded
		}
		c.JSON(502, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "unknown", "error": gin.H{"code": "h3_submission_unknown", "message": "Query the original request; billing receipt needs recovery before dispatch"}})
		return h3PrepareResponded
	}
	c.Header("X-Media-Billing-Mode", snap.BillingMode())
	claimed, err := h.gatewayService.ClaimCompShareH3(ctx, snap)
	if isH3MediaQuotaError(err) {
		mediaQuotaError(c, err)
		return h3PrepareResponded
	}
	if err != nil || !claimed {
		c.JSON(409, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "unknown", "error": gin.H{"code": "h3_request_already_dispatched", "message": "Query the original request; do not resubmit"}})
		return h3PrepareResponded
	}
	c.Set(service.CompShareH3ContextKey, snap)
	return h3PrepareReady
}

// h3IneligibleContextKey 暂存「这个上游接不了该请求」的原因，没有别的上游可换时回给用户。
const h3IneligibleContextKey = "h3_vendor_ineligible"

func isH3MediaQuotaError(err error) bool {
	return errors.Is(err, service.ErrMediaQuotaExceeded) || errors.Is(err, service.ErrMediaQuotaConflict) || errors.Is(err, service.ErrMediaQuotaReview)
}

// writeH3RequestRejection 回给用户：请求超出当前线路能力（错误码 h3_spec_unsupported），或请求本身不合法。
// 都发生在预留之前，没有预留、没扣积分。
func (h *OpenAIGatewayHandler) writeH3RequestRejection(c *gin.Context, err error) {
	var spec *service.H3SpecError
	if errors.As(err, &spec) {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "code": service.H3SpecUnsupportedCode, "message": spec.Message}})
		return
	}
	h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
}
