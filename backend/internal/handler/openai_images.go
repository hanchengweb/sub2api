package handler

import (
	"context"
	"errors"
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

// Images handles OpenAI Images API requests.
// POST /v1/images/generations
// POST /v1/images/edits
func (h *OpenAIGatewayHandler) Images(c *gin.Context) {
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
		"handler.openai_gateway.images",
		zap.Int64("user_id", subject.UserID),
		zap.Int64("api_key_id", apiKey.ID),
		zap.Any("group_id", apiKey.GroupID),
	)
	if !h.ensureResponsesDependencies(c, reqLog) {
		return
	}

	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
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

	if isMultipartImagesContentType(c.GetHeader("Content-Type")) {
		setOpsRequestContext(c, "", false)
	} else {
		setOpsRequestContext(c, "", false)
	}

	parsed, err := h.gatewayService.ParseOpenAIImagesRequest(c, body)
	if err != nil {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "图片生成参数有误，请检查模型、描述、尺寸和参考图。")
		return
	}
	requestModel := parsed.Model
	ensureCompositeTargetPlatform(c, apiKey, requestModel)
	clientRequestModel := clientRequestedModel(c, requestModel)
	routingModel := requestModel
	if resolvedModel, ok := service.ResolvedUpstreamModelFromContext(c.Request.Context()); ok {
		routingModel = resolvedModel
	}
	h3Image := service.IsMetasoImageModel(requestModel) || service.IsMetasoImageModel(routingModel)
	platform := effectiveAPIKeyPlatform(c, apiKey)
	if (!h3Image && !compositeTargetPlatformAllowed(c, apiKey, requestModel, service.PlatformOpenAI)) ||
		(h3Image && platform != service.PlatformGrok && platform != service.PlatformOpenAI) {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Model is not supported by this OpenAI-compatible endpoint for composite groups")
		return
	}

	reqLog = reqLog.With(
		zap.String("model", clientRequestModel),
		zap.String("routing_model", routingModel),
		zap.Bool("stream", parsed.Stream),
		zap.Bool("multipart", parsed.Multipart),
		zap.String("capability", string(parsed.RequiredCapability)),
		zap.String("img_quality", parsed.Quality),
		zap.String("img_size", parsed.Size),
	)

	if !service.GroupAllowsImageGeneration(apiKey.Group) {
		h.errorResponse(c, http.StatusForbidden, "permission_error", service.ImageGenerationPermissionMessage())
		return
	}
	if h3Image {
		if failure := h.gatewayService.MetasoImageSubmissionFailure(); failure != nil {
			c.JSON(failure.HTTPStatus, service.MetasoImageTaskResponse{Status: "failed", Error: failure})
			return
		}
	}
	if decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, service.ContentModerationProtocolOpenAIImages, requestModel, parsed.ModerationBody()); decision != nil && !decision.AllowNextStage {
		h.openAISecurityAuditError(c, decision)
		return
	}
	imageReleaseFunc, acquired := h.acquireImageGenerationSlot(c, streamStarted)
	if !acquired {
		return
	}
	if imageReleaseFunc != nil {
		defer imageReleaseFunc()
	}

	setOpsRequestContext(c, clientRequestModel, parsed.Stream)
	setOpsEndpointContext(c, "", int16(service.RequestTypeFromLegacy(parsed.Stream, false)))

	channelMapping, _ := h.gatewayService.ResolveChannelMappingAndRestrict(c.Request.Context(), apiKey.GroupID, routingModel)
	if h3Image {
		routingModel = service.MetasoImageModel
		parsed.Model = routingModel
	}

	if h.errorPassthroughService != nil {
		service.BindErrorPassthroughService(c, h.errorPassthroughService)
	}

	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	requestPayloadHash := service.HashUsageRequestPayload(body)
	if parsed.Multipart {
		requestPayloadHash = service.HashUsageRequestPayload([]byte(parsed.StickySessionSeed()))
	}
	usageInput := func(account *service.Account, result *service.OpenAIForwardResult) *service.OpenAIRecordUsageInput {
		upstreamModel := ""
		if result != nil {
			upstreamModel = result.UpstreamModel
		}
		return &service.OpenAIRecordUsageInput{
			Result: result, APIKey: apiKey, User: apiKey.User, Account: account, Subscription: subscription,
			InboundEndpoint: GetInboundEndpoint(c), UpstreamEndpoint: GetUpstreamEndpoint(c, account.Platform),
			UserAgent: c.GetHeader("User-Agent"), IPAddress: ip.GetClientIP(c),
			RequestPayloadHash: requestPayloadHash, APIKeyService: h.apiKeyService,
			QuotaPlatform: service.QuotaPlatform(c.Request.Context(), apiKey), SessionID: service.ExtractClientSessionID(c),
			ChannelUsageFields: clientRequestedUsageFields(c, channelMapping, requestModel, upstreamModel),
		}
	}

	service.SetOpsLatencyMs(c, service.OpsAuthLatencyMsKey, time.Since(requestStart).Milliseconds())
	routingStart := time.Now()

	userReleaseFunc, acquired := h.acquireResponsesUserSlot(c, subject.UserID, subject.Concurrency, parsed.Stream, &streamStarted, reqLog)
	if !acquired {
		return
	}
	if userReleaseFunc != nil {
		defer userReleaseFunc()
	}

	sessionHash := h.gatewayService.GenerateExplicitSessionHash(c, body)
	if h3Image {
		sessionHash = service.MetasoImageSession(apiKey, c)
		release, lockErr := h.gatewayService.LockMetasoImageSubmission(c.Request.Context(), sessionHash)
		if lockErr != nil {
			h.errorResponse(c, http.StatusServiceUnavailable, "image_receipt_unavailable", "图片任务回执暂时不可用，请使用原请求编号重试。")
			return
		}
		defer release()
		account, result, recoverErr := h.gatewayService.RecoverMetasoImageSubmission(c, c.Request.Context(), apiKey, parsed, sessionHash, c.GetString(mediaQuotaReplayImageKey))
		if recoverErr != nil {
			var failure *service.MetasoImageFailure
			if errors.As(recoverErr, &failure) {
				h.errorResponse(c, failure.HTTPStatus, failure.Code, failure.Message)
			} else {
				h.errorResponse(c, http.StatusServiceUnavailable, "image_receipt_unavailable", "图片任务回执暂时不可用，请使用原请求编号重试。")
			}
			return
		}
		if result != nil {
			setOpsSelectedAccount(c, account.ID, account.Platform)
			h.writeMetasoImageReceipt(c, usageInput(account, result), reqLog)
			return
		}
		if _, replay := c.Get(mediaQuotaReplayImageKey); replay {
			// The original request already owns this reservation. Only the
			// stored receipt authorizes continuing with billing.
			h.errorResponse(c, http.StatusConflict, "image_receipt_unavailable", "图片任务回执尚未确认，请稍后使用原请求编号重试。")
			return
		}
	}

	if err := h.billingCacheService.CheckBillingEligibility(c.Request.Context(), apiKey.User, apiKey, apiKey.Group, subscription, service.QuotaPlatform(c.Request.Context(), apiKey)); err != nil {
		reqLog.Info("openai.images.billing_eligibility_check_failed", zap.Error(err))
		status, code, message, retryAfter := billingErrorDetails(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.handleStreamingAwareError(c, status, code, message, streamStarted)
		return
	}

	requestCtx := service.WithOpenAIImageGenerationIntent(c.Request.Context())
	if h3Image {
		value, _ := c.Get(mediaQuotaClaimKey)
		if claim, ok := value.(service.MediaQuotaClaim); ok {
			requestCtx = service.WithMetasoImageQuotaRequest(requestCtx, claim.RequestID)
		}
	}

	maxAccountSwitches := h.maxAccountSwitches
	switchCount := 0
	failedAccountIDs := make(map[int64]struct{})
	sameAccountRetryCount := make(map[int64]int)
	var lastFailoverErr *service.UpstreamFailoverError
	stopJSONKeepalive := func() {}
	jsonKeepaliveStarted := false
	defer func() { stopJSONKeepalive() }()
	var oauth429FailoverState service.OpenAIOAuth429FailoverState

	for {
		reqLog.Debug("openai.images.account_selecting", zap.Int("excluded_account_count", len(failedAccountIDs)))
		var selection *service.AccountSelectionResult
		var scheduleDecision service.OpenAIAccountScheduleDecision
		if h3Image {
			selection, scheduleDecision, err = h.gatewayService.SelectMetasoImageAccount(requestCtx, apiKey.GroupID, sessionHash, routingModel, platform)
		} else {
			selection, scheduleDecision, err = h.gatewayService.SelectAccountWithSchedulerForImages(
				requestCtx, apiKey.GroupID, sessionHash, routingModel, failedAccountIDs, parsed.RequiredCapability)
		}
		if h3Image && (err != nil || selection == nil || selection.Account == nil) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "failed", "error": gin.H{
				"code": "image_account_unavailable", "message": "MiniMax H3 暂无可用账号，请稍后再试。",
			}})
			return
		}
		if err != nil {
			if failoverClientGone(c) {
				reqLog.Info("openai.images.account_select_aborted_client_disconnected", zap.Error(err))
				return
			}
			reqLog.Warn("openai.images.account_select_failed",
				zap.Error(err),
				zap.Int("excluded_account_count", len(failedAccountIDs)),
			)
			if len(failedAccountIDs) == 0 {
				cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, clientRequestModel, routingModel, service.PlatformOpenAI)
				if !cls.ModelNotFound {
					markOpsRoutingCapacityLimitedIfNoAvailable(c, err)
				}
				message := cls.Message
				if !cls.ModelNotFound {
					message = "No available compatible accounts"
				}
				h.handleStreamingAwareError(c, cls.Status, cls.ErrType, message, streamStarted)
				return
			}
			if lastFailoverErr != nil {
				h.handleFailoverExhausted(c, lastFailoverErr, streamStarted)
			} else {
				h.handleFailoverExhaustedSimple(c, 502, streamStarted)
			}
			return
		}
		if selection == nil || selection.Account == nil {
			cls := classifyNoAccountErrorFromGin(c, h.gatewayService, apiKey, clientRequestModel, routingModel, service.PlatformOpenAI)
			if !cls.ModelNotFound {
				markOpsRoutingCapacityLimited(c)
			}
			message := cls.Message
			if !cls.ModelNotFound {
				message = "No available compatible accounts"
			}
			h.handleStreamingAwareError(c, cls.Status, cls.ErrType, message, streamStarted)
			return
		}

		reqLog.Debug("openai.images.account_schedule_decision",
			zap.String("layer", scheduleDecision.Layer),
			zap.Bool("sticky_session_hit", scheduleDecision.StickySessionHit),
			zap.Int("candidate_count", scheduleDecision.CandidateCount),
			zap.Int("top_k", scheduleDecision.TopK),
			zap.Int64("latency_ms", scheduleDecision.LatencyMs),
			zap.Float64("load_skew", scheduleDecision.LoadSkew),
		)

		account := selection.Account
		sessionHash = ensureOpenAIPoolModeSessionHash(sessionHash, account)
		reqLog.Debug("openai.images.account_selected", zap.Int64("account_id", account.ID), zap.String("account_name", account.Name))
		setOpsSelectedAccount(c, account.ID, account.Platform)

		accountReleaseFunc, acquired := h.acquireResponsesAccountSlot(c, apiKey.GroupID, sessionHash, selection, parsed.Stream, &streamStarted, reqLog)
		if !acquired {
			return
		}

		service.SetOpsLatencyMs(c, service.OpsRoutingLatencyMsKey, time.Since(routingStart).Milliseconds())
		if !h.beginMediaQuotaDispatch(c) {
			if accountReleaseFunc != nil {
				accountReleaseFunc()
			}
			return
		}
		if !h3Image && !parsed.Stream && !jsonKeepaliveStarted {
			stopJSONKeepalive = service.StartOpenAIImagesJSONKeepalive(c, h.openAIImagesJSONKeepaliveInterval())
			jsonKeepaliveStarted = true
		}
		forwardStart := time.Now()
		writerSizeBeforeForward := service.OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c)
		result, err := func() (*service.OpenAIForwardResult, error) {
			defer func() {
				if accountReleaseFunc != nil {
					accountReleaseFunc()
				}
			}()
			return h.gatewayService.ForwardImages(requestCtx, c, account, body, parsed, channelMapping.MappedModel)
		}()
		forwardDurationMs := time.Since(forwardStart).Milliseconds()
		upstreamLatencyMs, _ := getContextInt64(c, service.OpsUpstreamLatencyMsKey)
		responseLatencyMs := forwardDurationMs
		if upstreamLatencyMs > 0 && forwardDurationMs > upstreamLatencyMs {
			responseLatencyMs = forwardDurationMs - upstreamLatencyMs
		}
		service.SetOpsLatencyMs(c, service.OpsResponseLatencyMsKey, responseLatencyMs)
		if result != nil && result.FirstTokenMs != nil {
			service.SetOpsLatencyMs(c, service.OpsTimeToFirstTokenMsKey, int64(*result.FirstTokenMs))
		}
		if err != nil {
			var h3Failure *service.MetasoImageFailure
			if errors.As(err, &h3Failure) {
				if h3Failure.Code == "image_receipt_unavailable" {
					c.Set(mediaQuotaManagedImageKey, true)
					if result != nil {
						writePendingMetasoImageReceipt(c, result, h3Failure.Message)
						return
					}
				} else {
					c.Set(mediaQuotaRejectedImageKey, true)
				}
				c.JSON(h3Failure.HTTPStatus, service.MetasoImageTaskResponse{Status: "failed", Error: h3Failure})
				return
			}
			if result != nil && result.ImageCount > 0 {
				reqLog.Warn("openai.images.forward_partial_error_with_image_result",
					zap.Int64("account_id", account.ID),
					zap.Int("image_count", result.ImageCount),
					zap.Error(err),
				)
			} else {
				var imageUpstreamErr *service.OpenAIImagesUpstreamError
				if errors.As(err, &imageUpstreamErr) {
					retryableServerError := service.IsOpenAIImagesRetryableUpstreamError(imageUpstreamErr)
					h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, account.GetMappedModel(requestModel), !retryableServerError, nil)
					logEvent := "openai.images.upstream_user_error"
					if retryableServerError {
						logEvent = "openai.images.upstream_server_error_after_flush"
					}
					reqLog.Warn(logEvent,
						zap.Int64("account_id", account.ID),
						zap.Int("status_code", imageUpstreamErr.StatusCode),
						zap.String("error_type", imageUpstreamErr.ErrorType),
						zap.String("error_code", imageUpstreamErr.Code),
						zap.Error(err),
					)
					return
				}
				var failoverErr *service.UpstreamFailoverError
				if errors.As(err, &failoverErr) {
					h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, account.GetMappedModel(requestModel), false, nil)
					if service.OpenAIImagesJSONKeepaliveAdjustedWrittenSize(c) != writerSizeBeforeForward {
						reqLog.Warn("openai.images.upstream_failover_skipped_after_flush",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
						)
						h.handleFailoverExhausted(c, failoverErr, true)
						return
					}
					if failoverClientGone(c) {
						reqLog.Info("openai.images.failover_aborted_client_disconnected",
							zap.Int64("account_id", account.ID),
							zap.Int("upstream_status", failoverErr.StatusCode),
						)
						return
					}
					if failoverErr.RetryableOnSameAccount {
						retryLimit := account.GetPoolModeRetryCount()
						if sameAccountRetryCount[account.ID] < retryLimit {
							sameAccountRetryCount[account.ID]++
							reqLog.Warn("openai.images.pool_mode_same_account_retry",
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
						h.handleFailoverExhausted(c, failoverErr, streamStarted)
						return
					}
					switchCount++
					if h.gatewayService.ShouldStopOpenAIOAuth429Failover(account, failoverErr.StatusCode, switchCount, &oauth429FailoverState) {
						h.handleFailoverExhausted(c, failoverErr, streamStarted)
						return
					}
					reqLog.Warn("openai.images.upstream_failover_switching",
						zap.Int64("account_id", account.ID),
						zap.Int("upstream_status", failoverErr.StatusCode),
						zap.Int("switch_count", switchCount),
						zap.Int("max_switches", maxAccountSwitches),
					)
					continue
				}
				h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, account.GetMappedModel(requestModel), false, nil)
				upstreamErrorAlreadyCommunicated := openAIForwardErrorAlreadyCommunicated(c, writerSizeBeforeForward, err)
				wroteFallback := false
				if !upstreamErrorAlreadyCommunicated {
					wroteFallback = h.ensureForwardErrorResponse(c, streamStarted)
				}
				fields := []zap.Field{
					zap.Int64("account_id", account.ID),
					zap.Bool("fallback_error_response_written", wroteFallback),
					zap.Bool("upstream_error_response_already_written", upstreamErrorAlreadyCommunicated),
					zap.Error(err),
				}
				if shouldLogOpenAIForwardFailureAsWarn(c, wroteFallback) {
					reqLog.Warn("openai.images.forward_failed", fields...)
					return
				}
				reqLog.Error("openai.images.forward_failed", fields...)
				return
			}
		}
		if result != nil {
			if taskID := strings.TrimSpace(result.ResponseID); taskID != "" && !result.MetasoImageTask {
				if err := h.gatewayService.BindOpenAIImageTaskAccount(requestCtx, apiKey.GroupID, taskID, subject.UserID, apiKey.ID, account.ID); err != nil {
					reqLog.Error("openai.images.bind_task_account_failed",
						zap.Int64("account_id", account.ID),
						zap.String("task_id", taskID),
						zap.Error(err),
					)
				}
			}
			// 排除 spark 影子:其 codex_* 仅由 QueryUsage(/wham/usage bengalfox)更新(外审第7轮 P1)。
			if account.Type == service.AccountTypeOAuth && !account.IsShadow() {
				h.gatewayService.UpdateCodexUsageSnapshotFromHeaders(c.Request.Context(), account.ID, result.ResponseHeaders)
			}
			h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, account.GetMappedModel(requestModel), true, result.FirstTokenMs)
		} else {
			h.gatewayService.ReportOpenAIAccountScheduleResult(account.ID, account.GetMappedModel(requestModel), true, nil)
		}

		if result != nil {
			c.Set("organization_media_image_count", result.ImageCount)
		}
		input := usageInput(account, result)
		if h3Image {
			h.writeMetasoImageReceipt(c, input, reqLog)
			return
		}
		h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
			if err := h.gatewayService.RecordUsage(ctx, input); err != nil {
				logger.L().With(
					zap.String("component", "handler.openai_gateway.images"),
					zap.Int64("user_id", subject.UserID),
					zap.Int64("api_key_id", apiKey.ID),
					zap.Any("group_id", apiKey.GroupID),
					zap.String("model", clientRequestModel),
					zap.Int64("account_id", account.ID),
				).Error("openai.images.record_usage_failed", zap.Error(err))
			}
		})

		reqLog.Debug("openai.images.request_completed",
			zap.Int64("account_id", account.ID),
			zap.Int("switch_count", switchCount),
		)
		return
	}
}

func (h *OpenAIGatewayHandler) writeMetasoImageReceipt(c *gin.Context, input *service.OpenAIRecordUsageInput, reqLog *zap.Logger) {
	c.Set(mediaQuotaManagedImageKey, true)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 20*time.Second)
	defer cancel()
	out, err := h.gatewayService.RecordMetasoImageUsage(ctx, input)
	if err != nil {
		reqLog.Error("h3_image.charge_failed", zap.String("task_id", input.Result.ResponseID), zap.Error(err))
		writePendingMetasoImageReceipt(c, input.Result, "图片任务等待记账，请使用原请求编号重试。")
		return
	}
	c.JSON(http.StatusOK, out)
}

func writePendingMetasoImageReceipt(c *gin.Context, result *service.OpenAIForwardResult, message string) {
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"id": result.ResponseID, "task_id": result.ResponseID,
		"request_id": result.ImageRecoveryRequestID, "status": "pending_billing",
		"error": gin.H{"type": "image_receipt_unavailable", "code": "image_receipt_unavailable", "message": message},
	})
}

// ImageGenerationTask proxies an asynchronous image task lookup through the
// same upstream account that accepted the creation request.
func (h *OpenAIGatewayHandler) ImageGenerationTask(c *gin.Context) {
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
	taskID := strings.TrimSpace(c.Param("task_id"))
	if taskID == "" {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "请提供图片任务编号。")
		return
	}

	setOpsEndpointContext(c, "/v1/images/generations/:task_id", int16(service.RequestTypeSync))
	out, accountID, err := h.gatewayService.LookupMetasoImageTask(c.Request.Context(), apiKey.GroupID, taskID, subject.UserID, apiKey.ID)
	if err != nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "image_status_unavailable", "图片任务暂时无法查询，请稍后重试。")
		return
	}
	if out != nil {
		c.Set(mediaQuotaManagedImageKey, true)
		setOpsSelectedAccount(c, accountID, effectiveAPIKeyPlatform(c, apiKey))
		c.JSON(http.StatusOK, out)
		return
	}
	account, err := h.gatewayService.ResolveOpenAIImageTaskAccount(c.Request.Context(), apiKey.GroupID, taskID, subject.UserID, apiKey.ID)
	if err != nil {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "未找到该图片任务。")
		return
	}
	setOpsSelectedAccount(c, account.ID, account.Platform)
	if account.IsMetasoImageAccount() {
		c.Set(mediaQuotaManagedImageKey, true)
	}
	body, err := h.gatewayService.ForwardOpenAIImageTask(c.Request.Context(), c, account, taskID)
	if err != nil {
		if !service.IsResponseCommitted(c) {
			if account.IsMetasoImageAccount() {
				h.errorResponse(c, http.StatusServiceUnavailable, "image_status_unavailable", "图片任务暂时无法查询，请稍后重试。")
				return
			}
			h.errorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream request failed")
		}
		return
	}
	// 任务终态失败时退回提交阶段已扣的积分。
	//
	// 图片走异步：上游返回任务 ID（pending）时网关就已全额扣费，而上游对失败任务不
	// 计费——不退的话用户会为一张没生成出来的图付钱。退款金额来自提交时记录的实际
	// 扣费额，取出即删，所以客户端反复轮询同一个失败任务也只会退一次。
	if !account.IsMetasoImageAccount() && service.OpenAIImageTaskFailed(body) {
		if credits, refunded := h.gatewayService.RefundOpenAIImageTaskCharge(
			c.Request.Context(), apiKey.GroupID, taskID, subject.UserID, apiKey.ID,
		); refunded {
			logger.L().With(
				zap.String("component", "handler.openai_gateway.images"),
				zap.Int64("user_id", subject.UserID),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Int64("account_id", account.ID),
			).Info("openai.images.task_failed_refunded",
				zap.String("task_id", taskID),
				zap.Float64("credits", credits),
			)
		} else {
			// 没找到可退的扣费记录。这里混了两种情况，当前无法区分：
			//   良性：客户端重复轮询同一个已退款的失败任务（取出即删，第二次就空）。
			//   真问题：记录已过 TTL 或 Redis 重启丢失 → 用户为失败任务付了钱且退不回。
			// 所以要盯的信号是「同一 task_id 首次出现」，而不是这条日志的原始条数。
			logger.L().With(
				zap.String("component", "handler.openai_gateway.images"),
				zap.Int64("user_id", subject.UserID),
				zap.Int64("api_key_id", apiKey.ID),
				zap.Int64("account_id", account.ID),
			).Warn("openai.images.task_failed_no_charge_record",
				zap.String("task_id", taskID),
			)
		}
	}
}

func (h *OpenAIGatewayHandler) MetasoMediaBalance(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("account_id"), 10, 64)
	if err != nil || id <= 0 {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "请输入有效的账号编号。")
		return
	}
	balance, err := h.gatewayService.MetasoMediaBalance(c.Request.Context(), id)
	if err != nil {
		var failure *service.MetasoImageFailure
		if errors.As(err, &failure) {
			h.errorResponse(c, failure.HTTPStatus, failure.Code, failure.Message)
		} else {
			h.errorResponse(c, http.StatusServiceUnavailable, "balance_unavailable", "MiniMax H3 余额暂时无法查询。")
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": balance})
}

func (h *OpenAIGatewayHandler) openAIImagesJSONKeepaliveInterval() time.Duration {
	if h.cfg == nil || h.cfg.Gateway.ImageNonstreamKeepaliveInterval <= 0 {
		return 0
	}
	return time.Duration(h.cfg.Gateway.ImageNonstreamKeepaliveInterval) * time.Second
}

func isMultipartImagesContentType(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/form-data")
}
