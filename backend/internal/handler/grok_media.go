package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

var errGrokImageUploadTooLarge = errors.New("image file exceeds the 10MB limit")

// GrokImages handles xAI image generation/editing through Grok groups.
func (h *OpenAIGatewayHandler) GrokImages(c *gin.Context) {
	endpoint := service.GrokMediaEndpointImagesGenerations
	if strings.Contains(c.Request.URL.Path, "/images/edits") {
		endpoint = service.GrokMediaEndpointImagesEdits
	}
	h.handleGrokMedia(c, endpoint, "")
}

// GrokImageUpload forwards a reference image to the selected Grok media account.
func (h *OpenAIGatewayHandler) GrokImageUpload(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointUploadsImages, "")
}

// GrokVideoGeneration handles xAI video generation through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoGeneration(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosGenerations, "")
}

// GrokVideoEdit handles asynchronous xAI video edits through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoEdit(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosEdits, "")
}

// GrokVideoExtension handles asynchronous xAI video extensions through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoExtension(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideosExtensions, "")
}

// GrokVideoStatus handles xAI video status retrieval through Grok groups.
func (h *OpenAIGatewayHandler) GrokVideoStatus(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideoStatus, c.Param("request_id"))
}

// GrokVideoContent proxies downloadable video content through the task's upstream account.
func (h *OpenAIGatewayHandler) GrokVideoContent(c *gin.Context) {
	h.handleGrokMedia(c, service.GrokMediaEndpointVideoContent, c.Param("request_id"))
}

func (h *OpenAIGatewayHandler) handleGrokMedia(c *gin.Context, endpoint service.GrokMediaEndpoint, requestID string) {
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)

	requestStart := time.Now()
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return
	}

	reqLog := requestLogger(
		c,
		"handler.openai_gateway.grok_media",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
		zap.String("endpoint", string(endpoint)),
	)
	contentType := c.GetHeader("Content-Type")
	var body []byte
	var err error
	if endpoint.IsImageUploadRequest() {
		body, err = pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil {
			if maxErr, ok := extractMaxBytesError(err); ok {
				h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", buildBodyTooLargeMessage(maxErr.Limit))
				return
			}
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
			return
		}
		if err := validateGrokImageUpload(contentType, body); err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, errGrokImageUploadTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			h.errorResponse(c, status, "invalid_request_error", err.Error())
			return
		}
	}
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	if endpoint.RequiresRequestBody() && body == nil {
		body, err = pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
		if err != nil {
			if maxErr, ok := extractMaxBytesError(err); ok {
				h.errorResponse(c, http.StatusRequestEntityTooLarge, "invalid_request_error", buildBodyTooLargeMessage(maxErr.Limit))
				return
			}
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
			return
		}
		if len(body) == 0 {
			h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Request body is empty")
			return
		}
	}

	requestInfo := service.ParseGrokMediaRequest(contentType, body)
	if endpoint == service.GrokMediaEndpointImagesGenerations {
		resolved, _ := service.ResolvedUpstreamModelFromContext(c.Request.Context())
		if service.IsMetasoImageModel(requestInfo.Model) || service.IsMetasoImageModel(resolved) {
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
			h.Images(c)
			return
		}
	}
	// MiniMax-H3 走哪条线路由运营在 CRM 配置，不由请求里写的名字决定（已装的旧版桌面端可能直接提交线路名）。
	// 在入口解析一次并把请求体里的模型名改写成目标线路名，下游（规格校验、选账号、预留、回执）都以改写后的为准。
	// 顺序：同一幂等键已有回执则沿用原线路 > 管理员测试头 > 运营策略；见 service.ResolveH3Line。
	h3Line := ""
	h3Resolved := false
	var h3Resolution service.H3LineResolution
	if endpoint == service.GrokMediaEndpointVideosGenerations && service.IsCompShareH3Model(requestInfo.Model) {
		h3Resolution = h.gatewayService.ResolveH3Line(c.Request.Context(), apiKey, body, h3IdempotencyID(c), c.GetHeader(service.H3LineTestHeader))
		h3Line = h3Resolution.Line
		h3Resolved = true
		body = service.H3BodyForLine(body, h3Line)
		requestInfo = service.ParseGrokMediaRequest(contentType, body)
	}
	requestModel := requestInfo.Model
	routingModel := service.NormalizeGrokMediaModelForEndpoint(endpoint, requestModel, requestInfo.HasInputImage())
	if endpoint.IsGenerationRequest() && strings.TrimSpace(requestModel) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if endpoint.IsVideoLookupRequest() && strings.TrimSpace(requestID) == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "request_id is required")
		return
	}
	// 规格超出当前线路能力的新提交在提交前就拒绝并说明，不预留、不扣积分，也不依赖账号是否在服务。
	// 同一幂等键已有回执的重放先按回执处理，不再核对规格：切线后不会把已经成功的任务误拒。
	// 「自动」时按两条线路规格的并集核对：任何一家能接的请求都放行。
	if h3Resolved && h3Resolution.Receipt == nil && h3Resolution.ReceiptErr == nil {
		if specErr := service.ValidateH3Request(body, h3Line); specErr != nil {
			h.writeH3RequestRejection(c, specErr)
			return
		}
	}

	opsModel := requestModel
	if endpoint.IsImageUploadRequest() {
		opsModel = routingModel
	}
	reqLog = reqLog.With(zap.String("model", opsModel))
	setOpsRequestContext(c, opsModel, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))

	if endpoint.RequiresMediaGenerationCapability() {
		if !service.GroupAllowsImageGeneration(apiKey.Group) {
			h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
			return
		}
		if moderationBody := requestInfo.ModerationBody(); len(moderationBody) > 0 {
			decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIImages, requestModel, moderationBody)
			if decision != nil && !decision.AllowNextStage {
				h.openAISecurityAuditError(c, decision)
				return
			}
		}
	}
	if endpoint.IsGenerationRequest() {
		imageReleaseFunc, acquired := h.acquireImageGenerationSlot(c, streamStarted)
		if !acquired {
			return
		}
		if imageReleaseFunc != nil {
			defer imageReleaseFunc()
		}
	}

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())

	userReleaseFunc, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, false, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	// A paid task must remain retrievable after its charge exhausts the balance.
	// Read requests still pass API-key authentication and the owner binding below.
	if !endpoint.IsVideoLookupRequest() {
		if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.QuotaPlatform(c.Request.Context(), apiKey)); err != nil {
			reqLog.Info("grok_media.billing_eligibility_check_failed", zap.Error(err))
			status, code, message, retryAfter := billingErrorDetails(err)
			if retryAfter > 0 {
				c.Header("Retry-After", strconv.Itoa(retryAfter))
			}
			h.errorResponse(c, status, code, message)
			return
		}
	}

	sessionSeed := body
	if len(sessionSeed) == 0 && strings.TrimSpace(requestID) != "" {
		sessionSeed = []byte(requestID)
	}
	sessionHash := h.gatewayService.GenerateExplicitSessionHash(c, sessionSeed)
	requestCtx := c.Request.Context()
	failedAccountIDs := make(map[int64]struct{})
	sameAccountRetryCount := make(map[int64]int)
	var lastFailoverErr *service.UpstreamFailoverError
	var oauth429FailoverState service.OpenAIOAuth429FailoverState
	mediaEligibilityRejected := false
	switchCount := 0
	maxAccountSwitches := h.maxAccountSwitches
	if maxAccountSwitches <= 0 {
		maxAccountSwitches = 3
	}
	routingStart := time.Now()
	requiredCapability := grokMediaRequiredCapability(endpoint)
	if endpoint == service.GrokMediaEndpointVideosGenerations && service.IsCompShareH3Model(requestModel) {
		requiredCapability = service.OpenAIEndpointCapabilityCompShareH3
	}
	mediaPlatform := service.PlatformGrok
	unavailableCode, unavailableMessage := "grok_media_no_eligible_account", "No eligible Grok media accounts"
	if endpoint == service.GrokMediaEndpointVideosGenerations && apiKey.Group != nil {
		platform := apiKey.Group.Platform
		if resolved, ok := service.ResolvedTargetPlatformFromContext(requestCtx); ok {
			platform = resolved
		}
		if platform == service.PlatformOpenAI {
			mediaPlatform = service.PlatformOpenAI
			requiredCapability = service.OpenAIEndpointCapabilityArkVideo
			unavailableCode, unavailableMessage = "ark_video_no_eligible_account", "No eligible official Ark video accounts"
		}
	}

	// H3 有两家上游（CompShare、秘塔）：同一幂等键的重放必须回到原账号；
	// 明确未建单的拒绝可以换另一家，换之前预留已整笔释放。
	h3Generation := endpoint == service.GrokMediaEndpointVideosGenerations && service.IsCompShareH3Model(requestModel)
	if h3Generation {
		// 两家上游都不可用时，用户看到的是明确的中文提示；错误码不变。此时没有预留，不扣积分。
		unavailableMessage = "视频生成暂时不可用，未扣积分，请稍后再试。"
	}
	if h3Line != "" {
		// 运营指定的线路没有可用账号：不悄悄换到另一家，错误码为 h3_line_unavailable，文案不含线路名。此时没有预留，不扣积分。
		unavailableCode, unavailableMessage = service.H3LineUnavailableCode, service.H3LineUnavailableMessage
	}
	replayRequestID := ""
	var h3Failover *service.H3SubmissionFailoverError
	if h3Generation {
		// 入口解析线路时已经按幂等键查过回执（同一个请求体），直接用，不再查一遍。
		receipt, receiptErr := h3Resolution.Receipt, h3Resolution.ReceiptErr
		if receiptErr != nil {
			if errors.Is(receiptErr, service.ErrUsageBillingRequestConflict) {
				h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", receiptErr.Error())
				return
			}
			reqLog.Warn("grok_media.h3_receipt_lookup_failed", zap.Error(receiptErr))
		} else if receipt != nil {
			if (receipt.Dispatched || receipt.Settled) && !receipt.NeedsSubmissionVerification() {
				writeH3Replay(c, receipt)
				return
			}
			replayRequestID = receipt.RequestID
		}
	}
	writeH3Exhausted := func() bool {
		if h3Failover != nil {
			h3Failover.WriteResponse(c)
			return true
		}
		if ineligible, ok := c.Get(h3IneligibleContextKey); ok {
			if cause, ok := ineligible.(error); ok {
				if specErr, ok := service.H3VendorIneligibleSpecError(cause); ok {
					h.writeH3RequestRejection(c, specErr)
				} else {
					h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", cause.Error())
				}
				return true
			}
		}
		return false
	}

	for {
		if failoverClientGone(c) {
			return
		}
		var selection *service.AccountSelectionResult
		var scheduleDecision service.OpenAIAccountScheduleDecision
		if endpoint.IsVideoLookupRequest() || replayRequestID != "" {
			lookupID := requestID
			if replayRequestID != "" {
				lookupID = replayRequestID
			}
			selection, err = h.gatewayService.SelectGrokMediaVideoLookupAccount(requestCtx, apiKey.GroupID, lookupID, subject.UserID, apiKey.ID)
			scheduleDecision.Layer = "video_owner_binding"
			if err != nil {
				if errors.Is(err, service.ErrGrokVideoBindingNotFound) && replayRequestID == "" {
					h.errorResponse(c, http.StatusNotFound, "not_found_error", "Video request not found")
				} else {
					c.Header("Retry-After", "15")
					h.errorResponse(c, http.StatusServiceUnavailable, "video_status_temporarily_unavailable", "Video status is temporarily unavailable; continue querying the original task")
				}
				return
			}
		} else {
			excluded := failedAccountIDs
			// fallbackExcluded 是第一轮选不出、放开低优先级后仍要排除的账号。
			// 线路请求在这里永远带着「不属于这条线路的账号」，所以不会落到另一家。
			fallbackExcluded := failedAccountIDs
			if h3Line != "" {
				wrong, lower, _ := h.gatewayService.H3LineCandidates(requestCtx, apiKey.GroupID, failedAccountIDs, h3Line)
				fallbackExcluded = make(map[int64]struct{}, len(failedAccountIDs)+len(wrong))
				for id := range failedAccountIDs {
					fallbackExcluded[id] = struct{}{}
				}
				for id := range wrong {
					fallbackExcluded[id] = struct{}{}
				}
				excluded = fallbackExcluded
				if len(lower) > 0 {
					excluded = make(map[int64]struct{}, len(fallbackExcluded)+len(lower))
					for id := range fallbackExcluded {
						excluded[id] = struct{}{}
					}
					for id := range lower {
						excluded[id] = struct{}{}
					}
				}
			} else if h3Generation {
				// 严格按账号优先级选：只让最高优先级那一档参与，选不出再放开。
				if lower, _ := h.gatewayService.H3AccountTiers(requestCtx, apiKey.GroupID, failedAccountIDs); len(lower) > 0 {
					excluded = make(map[int64]struct{}, len(failedAccountIDs)+len(lower))
					for id := range failedAccountIDs {
						excluded[id] = struct{}{}
					}
					for id := range lower {
						excluded[id] = struct{}{}
					}
				}
			}
			selection, scheduleDecision, err = h.gatewayService.SelectAccountWithSchedulerForCapability(
				requestCtx,
				apiKey.GroupID,
				"",
				sessionHash,
				routingModel,
				excluded,
				service.OpenAIUpstreamTransportHTTPSSE,
				requiredCapability,
				false,
				false,
				false,
				mediaPlatform,
			)
			if (err != nil || selection == nil || selection.Account == nil) && len(excluded) > len(fallbackExcluded) {
				selection, scheduleDecision, err = h.gatewayService.SelectAccountWithSchedulerForCapability(
					requestCtx,
					apiKey.GroupID,
					"",
					sessionHash,
					routingModel,
					fallbackExcluded,
					service.OpenAIUpstreamTransportHTTPSSE,
					requiredCapability,
					false,
					false,
					false,
					mediaPlatform,
				)
			}
		}
		if err != nil {
			if failoverClientGone(c) {
				reqLog.Info("grok_media.account_select_aborted_client_disconnected", zap.Error(err))
				return
			}
			if writeH3Exhausted() {
				return
			}
			reqLog.Warn("grok_media.account_select_failed",
				zap.Error(err),
				zap.Int("excluded_account_count", len(failedAccountIDs)),
			)
			if endpoint.RequiresMediaGenerationCapability() && errors.Is(err, service.ErrNoAvailableAccounts) &&
				(len(failedAccountIDs) == 0 || (mediaEligibilityRejected && lastFailoverErr == nil)) {
				markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				h.errorResponse(c, http.StatusServiceUnavailable, unavailableCode, unavailableMessage)
				return
			}
			if len(failedAccountIDs) == 0 {
				cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, requestModel, routingModel, mediaPlatform)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
				return
			}
			if lastFailoverErr != nil {
				h.handleFailoverExhausted(c, lastFailoverErr, false)
			} else {
				h.errorResponse(c, http.StatusBadGateway, "api_error", "Upstream request failed")
			}
			return
		}
		if selection == nil || selection.Account == nil {
			if writeH3Exhausted() {
				return
			}
			if endpoint.RequiresMediaGenerationCapability() {
				markOpsRoutingCapacityLimited(c)
				h.errorResponse(c, http.StatusServiceUnavailable, unavailableCode, unavailableMessage)
				return
			}
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, requestModel, routingModel, mediaPlatform)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			h.errorResponse(c, cls.Status, cls.ErrType, cls.Message)
			return
		}

		reqLog.Debug("grok_media.account_schedule_decision",
			zap.String("layer", scheduleDecision.Layer),
			zap.Bool("sticky_session_hit", scheduleDecision.StickySessionHit),
			zap.Int("candidate_count", scheduleDecision.CandidateCount),
			zap.Int("top_k", scheduleDecision.TopK),
			zap.Int64("latency_ms", scheduleDecision.LatencyMs),
			zap.Float64("load_skew", scheduleDecision.LoadSkew),
		)

		account := selection.Account
		// 线路核对只对新提交做：重放与继续提交回到回执绑定的账号，线路后来被停接也不该把它挡回选号循环。
		if endpoint.IsGenerationRequest() && service.IsCompShareH3Model(requestModel) && (!account.IsH3VideoAccount() || (replayRequestID == "" && h3Line != "" && !service.H3AccountServesLine(account, h3Line))) {
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			failedAccountIDs[account.ID] = struct{}{}
			continue
		}
		if endpoint.RequiresMediaGenerationCapability() && !account.IsArkVideoAccount() && !account.IsH3VideoAccount() {
			eligible, eligibilityReason, eligibilityErr := h.ensureGrokMediaAccountEligibility(requestCtx, account)
			if !eligible {
				mediaEligibilityRejected = true
				failedAccountIDs[account.ID] = struct{}{}
				reqLog.Warn("grok_media.account_eligibility_rejected",
					zap.Int64("account_id", account.ID),
					zap.String("reason", eligibilityReason),
					zap.Bool("probe_failed", eligibilityErr != nil),
				)
				if switchCount >= maxAccountSwitches {
					markOpsRoutingCapacityLimited(c)
					h.errorResponse(c, http.StatusServiceUnavailable, unavailableCode, unavailableMessage)
					return
				}
				switchCount++
				continue
			}
		}
		sessionHash = ensureOpenAIPoolModeSessionHash(sessionHash, account)
		if endpoint.IsVideoLookupRequest() {
			// Queue acquisition must not replace the durable task binding with
			// a short-lived sticky session or mutate it on a failed lookup.
			sessionHash = ""
		}
		setOpsSelectedAccount(c, account.ID, account.Platform)

		accountReleaseFunc, accountAcquired := h.acquireResponsesAccountSlot(c, apiKey.GroupID, sessionHash, selection, false, &streamStarted, reqLog)
		if !accountAcquired {
			return
		}

		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		if endpoint.IsGenerationRequest() && !h.beginMediaQuotaDispatch(c) {
			if accountReleaseFunc != nil {
				accountReleaseFunc()
			}
			return
		}
		if account.IsH3VideoAccount() {
			ready := true
			if endpoint == service.GrokMediaEndpointVideosGenerations {
				// 还有别的 H3 账号可接力时，上游明确拒单会整笔释放预留并换账号；没有时按原行为立即拒绝。
				exclude := make(map[int64]struct{}, len(failedAccountIDs)+1)
				for id := range failedAccountIDs {
					exclude[id] = struct{}{}
				}
				exclude[account.ID] = struct{}{}
				others := 0
				if h3Line != "" {
					// 线路请求只在同一条线路内换账号；线路里没有第二个账号就整笔退款、直接回用户。
					_, _, others = h.gatewayService.H3LineCandidates(requestCtx, apiKey.GroupID, exclude, h3Line)
				} else {
					_, others = h.gatewayService.H3AccountTiers(requestCtx, apiKey.GroupID, exclude)
				}
				c.Set(service.H3FailoverAllowedKey, others > 0)
				switch h.prepareCompShareH3(c, apiKey, account, body) {
				case h3PrepareNextAccount:
					if accountReleaseFunc != nil {
						accountReleaseFunc()
					}
					failedAccountIDs[account.ID] = struct{}{}
					continue
				case h3PrepareResponded:
					ready = false
				}
			} else if endpoint.IsVideoLookupRequest() {
				snap, lookupErr := h.gatewayService.GetCompShareH3(requestCtx, requestID, subject.UserID, apiKey.ID)
				if lookupErr != nil || snap == nil || snap.AccountID != account.ID {
					h.errorResponse(c, 404, "not_found_error", "Video request not found")
					ready = false
				} else {
					c.Set(service.CompShareH3ContextKey, snap)
				}
			}
			if !ready {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
				return
			}
		}
		forwardStart := time.Now()
		writerSizeBeforeForward := c.Writer.Size()
		result, err := func() (*service.OpenAIForwardResult, error) {
			defer func() {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
			}()
			if account.IsH3VideoAccount() && h.apiKeyService != nil {
				defer h.apiKeyService.InvalidateAuthCacheByKey(context.WithoutCancel(requestCtx), apiKey.Key)
			}
			return h.gatewayService.ForwardGrokMedia(requestCtx, c, account, endpoint, requestID, body, contentType)
		}()
		if err == nil && result != nil && endpoint.IsGenerationRequest() {
			c.Set("organization_media_image_count", result.ImageCount)
		}

		forwardDurationMs := time.Since(forwardStart).Milliseconds()
		upstreamLatencyMs, _ := getContextInt64(c, service.OpsUpstreamLatencyMsKey)
		responseLatencyMs := forwardDurationMs
		if upstreamLatencyMs > 0 && forwardDurationMs > upstreamLatencyMs {
			responseLatencyMs = forwardDurationMs - upstreamLatencyMs
		}
		service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, responseLatencyMs)

		if err != nil {
			var submissionFailover *service.H3SubmissionFailoverError
			if errors.As(err, &submissionFailover) {
				// 上游明确没有建单且预留已整笔释放：记账号失败，换另一家上游重新预留。
				h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, grokMediaScheduleModel(account, routingModel, nil), false, nil)
				failedAccountIDs[account.ID] = struct{}{}
				h3Failover = submissionFailover
				reqLog.Warn("grok_media.h3_submission_failover",
					zap.Int64("account_id", account.ID),
					zap.String("vendor", submissionFailover.Vendor),
					zap.Int("upstream_status", submissionFailover.Status),
					zap.String("category", submissionFailover.Category),
					zap.Int("vendor_http_status", submissionFailover.UpstreamStatus),
					zap.String("vendor_code", submissionFailover.UpstreamCode),
					zap.String("vendor_request_id", submissionFailover.UpstreamRequestID),
				)
				continue
			}
			var failoverErr *service.UpstreamFailoverError
			if errors.As(err, &failoverErr) {
				if failoverClientGone(c) {
					reqLog.Info("grok_media.failover_aborted_client_disconnected",
						zap.Int64("account_id", account.ID),
						zap.Int("upstream_status", failoverErr.StatusCode),
					)
					return
				}
				if failoverErr.ShouldReportAccountScheduleFailure() {
					h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, grokMediaScheduleModel(account, routingModel, nil), false, nil)
				}
				if c.Writer.Size() != writerSizeBeforeForward {
					h.handleFailoverExhausted(c, failoverErr, true)
					return
				}
				if endpoint.IsVideoLookupRequest() && failoverErr.StatusCode >= 500 {
					c.Header("Retry-After", "15")
					h.errorResponse(c, http.StatusServiceUnavailable, "video_status_temporarily_unavailable", "Video status is temporarily unavailable; continue querying the original task")
					return
				}
				if !failoverErr.ShouldRetryNextAccount() {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				if endpoint.IsVideoLookupRequest() {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				if failoverErr.RetryableOnSameAccount {
					retryLimit := account.GetPoolModeRetryCount()
					if sameAccountRetryCount[account.ID] < retryLimit {
						sameAccountRetryCount[account.ID]++
						reqLog.Warn("grok_media.pool_mode_same_account_retry",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
							zap.Int("retry_limit", retryLimit),
							zap.Int("retry_count", sameAccountRetryCount[account.ID]),
						)
						select {
						case <-requestCtx.Done():
							return
						case <-time.After(sameAccountRetryDelay):
						}
						continue
					}
				}
				h.gatewayService.RecordOpenAIAccountSwitch()
				failedAccountIDs[account.ID] = struct{}{}
				lastFailoverErr = failoverErr
				if switchCount >= maxAccountSwitches {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				switchCount++
				if h.gatewayService.ShouldStopOpenAIOAuth429Failover(account, failoverErr.StatusCode, switchCount, &oauth429FailoverState) {
					h.handleFailoverExhausted(c, failoverErr, false)
					return
				}
				reqLog.Warn("grok_media.upstream_failover_switching",
					zap.Int64("account_id", account.ID),
					zap.Int("upstream_status", failoverErr.StatusCode),
					zap.Int("switch_count", switchCount),
					zap.Int("max_switches", maxAccountSwitches),
				)
				continue
			}
			h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, grokMediaScheduleModel(account, routingModel, nil), false, nil)
			if !service.IsResponseCommitted(c) && c.Writer.Size() == writerSizeBeforeForward {
				h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream request failed")
			}
			reqLog.Warn("grok_media.forward_failed",
				zap.Int64("account_id", account.ID),
				zap.Error(err),
			)
			return
		}

		h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, grokMediaScheduleModel(account, routingModel, result), true, nil)
		if endpoint.IsGenerationRequest() && strings.TrimSpace(result.ResponseID) != "" {
			if err := h.gatewayService.BindGrokMediaVideoRequestAccount(
				requestCtx, apiKey.GroupID, result.ResponseID, subject.UserID, apiKey.ID, account.ID,
			); err != nil {
				reqLog.Warn("grok_media.bind_video_request_account_failed",
					zap.Int64("account_id", account.ID),
					zap.String("request_id", result.ResponseID),
					zap.Error(err),
				)
			}
		}
		// 视频生成是异步的：提交时已按时长全额扣费，任务随后可能失败，而上游对失败
		// 任务不计费。状态查询发现终态失败时按原额退回；退款额来自提交阶段的记录，
		// 取出即删，反复轮询同一失败任务只会退一次。
		if endpoint.IsVideoLookupRequest() && result.TaskFailed {
			if credits, refunded := h.gatewayService.RefundOpenAIImageTaskCharge(
				requestCtx, apiKey.GroupID, requestID, subject.UserID, apiKey.ID,
			); refunded {
				reqLog.Info("grok_media.task_failed_refunded",
					zap.Int64("account_id", account.ID),
					zap.String("request_id", requestID),
					zap.Float64("credits", credits),
				)
			} else {
				// 同 openai.images.task_failed_no_charge_record：重复轮询已退款任务（良性）与
				// 记录过 TTL / Redis 重启丢失（真问题）在这里无法区分，
				// 盯「同一 request_id 首次出现」而不是原始条数。
				reqLog.Warn("grok_media.task_failed_no_charge_record",
					zap.Int64("account_id", account.ID),
					zap.String("request_id", requestID),
				)
			}
		}
		if shouldRecordGrokMediaUsage(endpoint, requestModel) && !account.IsH3VideoAccount() {
			recordGrokMediaUsage(c, h, reqLog, apiKey, subject, subscription, account, result, requestModel, body, requestID)
		}
		reqLog.Debug("grok_media.request_completed",
			zap.Int64("account_id", account.ID),
			zap.Int("switch_count", switchCount),
		)
		return
	}
}

func validateGrokImageUpload(contentType string, body []byte) error {
	mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(contentType))
	if err != nil || !strings.EqualFold(mediaType, "multipart/form-data") || strings.TrimSpace(params["boundary"]) == "" {
		return errors.New("Content-Type must be multipart/form-data")
	}

	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	part, err := reader.NextPart()
	if errors.Is(err, io.EOF) {
		return errors.New("file is required")
	}
	if err != nil {
		return errors.New("invalid multipart upload")
	}
	defer func() { _ = part.Close() }()
	if part.FormName() != "file" || strings.TrimSpace(part.FileName()) == "" {
		return errors.New("exactly one file field is required")
	}

	image, err := io.ReadAll(io.LimitReader(part, service.GrokMediaImageUploadMaxBytes+1))
	if err != nil {
		return errors.New("failed to read image file")
	}
	if int64(len(image)) > service.GrokMediaImageUploadMaxBytes {
		return errGrokImageUploadTooLarge
	}
	switch http.DetectContentType(image) {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return errors.New("file must be a PNG, JPEG, WebP, or GIF image")
	}

	extra, err := reader.NextPart()
	if err == nil {
		_ = extra.Close()
		return errors.New("only one image file is allowed")
	}
	if !errors.Is(err, io.EOF) {
		return errors.New("invalid multipart upload")
	}
	return nil
}

func (h *OpenAIGatewayHandler) ensureGrokMediaAccountEligibility(ctx context.Context, account *service.Account) (bool, string, error) {
	if account == nil {
		return false, "missing_account", errors.New("grok media account is required")
	}
	eligible, reason := account.GrokMediaGenerationEligibility()
	if eligible || reason != "billing_unobserved" {
		return eligible, reason, nil
	}
	if h == nil || h.grokMediaEligibilityProber == nil {
		return false, "billing_probe_unavailable", errors.New("grok media eligibility probe is not configured")
	}
	return h.grokMediaEligibilityProber.ProbeMediaEligibility(ctx, account.ID)
}

func grokMediaRequiredCapability(endpoint service.GrokMediaEndpoint) service.OpenAIEndpointCapability {
	if endpoint.RequiresMediaGenerationCapability() {
		return service.OpenAIEndpointCapabilityGrokMediaGeneration
	}
	return ""
}

func grokMediaScheduleModel(account *service.Account, routingModel string, result *service.OpenAIForwardResult) string {
	if result != nil && strings.TrimSpace(result.UpstreamModel) != "" {
		return result.UpstreamModel
	}
	if account == nil {
		return strings.TrimSpace(routingModel)
	}
	return account.GetMappedModel(routingModel)
}

func shouldRecordGrokMediaUsage(endpoint service.GrokMediaEndpoint, requestModel string) bool {
	return endpoint.IsGenerationRequest() && strings.TrimSpace(requestModel) != ""
}

func recordGrokMediaUsage(
	c *gin.Context,
	h *OpenAIGatewayHandler,
	reqLog *zap.Logger,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	subscription *service.UserSubscription,
	account *service.Account,
	result *service.OpenAIForwardResult,
	requestModel string,
	body []byte,
	requestID string,
) {
	userAgent := c.GetHeader("User-Agent")
	clientIP := ip.GetClientIP(c)
	sessionID := service.ExtractClientSessionID(c)
	payloadForHash := body
	if len(payloadForHash) == 0 && strings.TrimSpace(requestID) != "" {
		payloadForHash = []byte(requestID)
	}
	inboundEndpoint := GetInboundEndpoint(c)
	upstreamEndpoint := GetUpstreamEndpoint(c, account.Platform)
	quotaPlatform := service.QuotaPlatform(c.Request.Context(), apiKey)
	// OriginalModel 记录客户端请求的模型：composite 分组下 body 已被改写为具体模型，
	// 公开别名需从 context 取回，与其他端点的用量归因口径一致（计费不受影响：
	// BillingModelSource 为空不会触发来源覆盖）。
	channelUsageFields := service.ChannelUsageFields{
		OriginalModel:      clientRequestedModel(c, requestModel),
		ChannelMappedModel: requestModel,
	}
	h.submitOpenAIUsageRecordTask(c.Request.Context(), result, func(ctx context.Context) {
		if err := h.gatewayService.RecordUsage(ctx, &service.OpenAIRecordUsageInput{
			Result:             result,
			APIKey:             apiKey,
			User:               apiKey.User,
			Account:            account,
			Subscription:       subscription,
			InboundEndpoint:    inboundEndpoint,
			UpstreamEndpoint:   upstreamEndpoint,
			UserAgent:          userAgent,
			IPAddress:          clientIP,
			RequestPayloadHash: service.HashUsageRequestPayload(payloadForHash),
			APIKeyService:      h.apiKeyService,
			QuotaPlatform:      quotaPlatform,
			SessionID:          sessionID,
			ChannelUsageFields: channelUsageFields,
		}); err != nil {
			logger.L().With(
				zap.String("component", "handler.openai_gateway.grok_media"),
				zap.Int64("user_id", subject.UserID),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Any("group_id", apiKey.GroupID),
				zap.String("model", requestModel),
				zap.Int64("account_id", account.ID),
			).Error("grok_media.record_usage_failed", zap.Error(err))
			reqLog.Debug("grok_media.record_usage_failed", zap.Error(err))
		}
	})
}
