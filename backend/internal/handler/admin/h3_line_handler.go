package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// H3LineHandler 是 /api/v1/admin/h3-line：运营在 CRM 选 MiniMax-H3 走哪条线路，网关是这个值唯一的所有者。
//
// 响应沿用管理接口的统一外壳：成功是 {"code":0,"message":"success","data":{...}}；
// 失败是 {"code":<HTTP 状态>,"message":"<固定错误码>","reason":"<大写错误码>"}，错误码在 message 里，
// 冲突类错误另带当前完整状态在 data 里。CRM 要求「状态码 + 错误码」同时对上才认。
type H3LineHandler struct {
	service *service.H3LineAdminService
}

func NewH3LineHandler(svc *service.H3LineAdminService) *H3LineHandler {
	return &H3LineHandler{service: svc}
}

const (
	h3LineScope = "admin.h3_line.put"

	// 管理接口幂等键的长度范围（与 CRM 其他写接口一致）。幂等协调器只接受 128 个字符以内，更长的先取摘要。
	h3LineIdempotencyKeyMin = 8
	h3LineIdempotencyKeyMax = 180

	h3LineErrIdempotencyMismatch   = "idempotency_payload_mismatch"
	h3LineErrIdempotencyInProgress = "idempotency_in_progress"
	h3LineErrIdempotencyKey        = "idempotency_key_invalid"
	h3LineErrInternal              = "h3_line_internal_error"
)

// Get 返回当前线路、各线路的服务状态与能力规格。
func (h *H3LineHandler) Get(c *gin.Context) {
	state, err := h.service.State(c.Request.Context())
	if err != nil {
		h.writeError(c, err)
		return
	}
	response.Success(c, state)
}

type h3LineWriteBody struct {
	Line            *string `json:"line"`
	ExpectedVersion *int    `json:"expected_version"`
	Operator        *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"operator"`
	Reason string `json:"reason"`
}

// h3LineStoredResult 是幂等记录里保存的内容：状态码加上完整响应体。同一个幂等键重放时原样写回，
// 所以即使之后线路又被改过，重放拿到的仍是当时那份结果（包括当时的冲突）。
type h3LineStoredResult struct {
	Status int               `json:"status"`
	Body   response.Response `json:"body"`
}

// Put 切换线路。需要幂等键（X-Idempotency-Key 或 Idempotency-Key，8 到 180 个字符）。
func (h *H3LineHandler) Put(c *gin.Context) {
	key, ok := h3LineIdempotencyKey(c)
	if !ok {
		h.writeCode(c, http.StatusBadRequest, h3LineErrIdempotencyKey, nil)
		return
	}
	var body h3LineWriteBody
	if err := c.ShouldBindJSON(&body); err != nil || body.Line == nil || body.ExpectedVersion == nil {
		h.writeCode(c, http.StatusBadRequest, service.H3LineErrInvalid, nil)
		return
	}
	req := service.H3LineSwitchRequest{Line: *body.Line, ExpectedVersion: *body.ExpectedVersion, Reason: strings.TrimSpace(body.Reason)}
	if body.Operator != nil {
		req.OperatorID, req.OperatorName = body.Operator.ID, body.Operator.Name
	}
	// 同一个键 + 同一个请求内容才算重放；内容不同返回 409 idempotency_payload_mismatch。
	payload := map[string]any{"line": strings.ToLower(strings.TrimSpace(req.Line)), "expected_version": req.ExpectedVersion,
		"operator_id": strings.TrimSpace(req.OperatorID), "operator_name": strings.TrimSpace(req.OperatorName), "reason": req.Reason}
	c.Request.Header.Set("Idempotency-Key", key)

	result, err := executeAdminIdempotent(c, h3LineScope, payload, service.DefaultWriteIdempotencyTTL(), func(ctx context.Context) (any, error) {
		return h.switchOutcome(ctx, req)
	})
	if err != nil {
		h.writeError(c, err)
		return
	}
	if result.Replayed {
		c.Header("X-Idempotency-Replayed", "true")
	}
	stored, decoded := decodeH3LineStored(result.Data)
	if !decoded {
		h.writeCode(c, http.StatusInternalServerError, h3LineErrInternal, nil)
		return
	}
	c.JSON(stored.Status, stored.Body)
}

// switchOutcome 执行切换，并把业务结果（包括 409 一类确定的拒绝）整体作为一次「已完成」的结果返回：
// 同一个键重放得到同样的响应，不会因为失败而进入重试退避。只有内部错误（读写库失败）才作为错误返回，允许重试。
func (h *H3LineHandler) switchOutcome(ctx context.Context, req service.H3LineSwitchRequest) (any, error) {
	state, err := h.service.Switch(ctx, req)
	if err == nil {
		return h3LineStoredResult{Status: http.StatusOK, Body: response.Response{Code: 0, Message: "success", Data: state}}, nil
	}
	var lineErr *service.H3LineError
	if errors.As(err, &lineErr) {
		return h3LineStoredResult{Status: lineErr.Status, Body: errorBody(lineErr.Status, lineErr.Code, lineErr.State)}, nil
	}
	return nil, err
}

func errorBody(status int, code string, state *service.H3LineState) response.Response {
	body := response.Response{Code: status, Message: code, Reason: strings.ToUpper(code)}
	if state != nil {
		body.Data = state
	}
	return body
}

// decodeH3LineStored 取出结果：新执行得到的是 h3LineStoredResult；重放读出来的是 JSON 解码后的通用结构。
func decodeH3LineStored(data any) (h3LineStoredResult, bool) {
	if typed, ok := data.(h3LineStoredResult); ok {
		return typed, true
	}
	generic, ok := data.(map[string]any)
	if !ok {
		return h3LineStoredResult{}, false
	}
	status, ok := generic["status"].(float64)
	body, bodyOK := generic["body"].(map[string]any)
	if !ok || !bodyOK {
		return h3LineStoredResult{}, false
	}
	result := h3LineStoredResult{Status: int(status)}
	if code, ok := body["code"].(float64); ok {
		result.Body.Code = int(code)
	}
	result.Body.Message, _ = body["message"].(string)
	result.Body.Reason, _ = body["reason"].(string)
	result.Body.Data = body["data"]
	return result, true
}

func (h *H3LineHandler) writeCode(c *gin.Context, status int, code string, state *service.H3LineState) {
	c.JSON(status, errorBody(status, code, state))
}

// writeError 写出未被幂等记录吸收的错误：幂等协调器的拒绝，以及内部错误。
func (h *H3LineHandler) writeError(c *gin.Context, err error) {
	var lineErr *service.H3LineError
	if errors.As(err, &lineErr) {
		h.writeCode(c, lineErr.Status, lineErr.Code, lineErr.State)
		return
	}
	switch infraerrors.Reason(err) {
	case service.ErrIdempotencyKeyConflict.Reason:
		h.writeCode(c, http.StatusConflict, h3LineErrIdempotencyMismatch, nil)
		return
	case service.ErrIdempotencyInProgress.Reason, service.ErrIdempotencyRetryBackoff.Reason:
		if retryAfter := service.RetryAfterSecondsFromError(err); retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.writeCode(c, http.StatusConflict, h3LineErrIdempotencyInProgress, nil)
		return
	case service.ErrIdempotencyKeyInvalid.Reason, service.ErrIdempotencyKeyRequired.Reason:
		h.writeCode(c, http.StatusBadRequest, h3LineErrIdempotencyKey, nil)
		return
	case service.ErrIdempotencyStoreUnavail.Reason:
		h.writeCode(c, http.StatusServiceUnavailable, "idempotency_store_unavailable", nil)
		return
	}
	logger.FromContext(c.Request.Context()).Error("h3_line.admin_failed", zap.Error(err))
	h.writeCode(c, http.StatusInternalServerError, h3LineErrInternal, nil)
}

// h3LineIdempotencyKey 取幂等键：X-Idempotency-Key 优先，其次 Idempotency-Key（CRM 两个都发，值相同）。
// 长度 8 到 180、可见 ASCII；超过协调器上限的取摘要，保证不同的长键仍然不同。
func h3LineIdempotencyKey(c *gin.Context) (string, bool) {
	key := strings.TrimSpace(c.GetHeader("X-Idempotency-Key"))
	if key == "" {
		key = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	}
	if len(key) < h3LineIdempotencyKeyMin || len(key) > h3LineIdempotencyKeyMax {
		return "", false
	}
	for _, r := range key {
		if r < 33 || r > 126 {
			return "", false
		}
	}
	if len(key) > 128 {
		sum := sha256.Sum256([]byte(key))
		return "h3l-" + hex.EncodeToString(sum[:]), true
	}
	return key, true
}
