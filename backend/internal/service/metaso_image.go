package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

const (
	MetasoImageModel     = "MiniMax-H3-Image"
	metasoImagePath      = "/api/minimax/v2/image_generation"
	metasoImageQueryPath = "/api/minimax/v2/query/image_generation/"
	metasoVideoQueryPath = "/api/minimax/v2/query/video_generation/"
	metasoBalancePath    = "/api/minimax/v2/credits/balance"
)

func IsMetasoImageModel(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), MetasoImageModel)
}

func (s *OpenAIGatewayService) MetasoImageSubmissionFailure() *MetasoImageFailure {
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
		return &MetasoImageFailure{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "image_billing_mode_unavailable",
			Message:    "简易模式暂不支持 MiniMax H3 图片生成，请使用标准模式。",
		}
	}
	return nil
}

func (a *Account) IsMetasoImageAccount() bool {
	return a != nil && (a.Platform == PlatformGrok || a.Platform == PlatformOpenAI) &&
		a.Type == AccountTypeAPIKey && isMetasoH3Base(a.GetCredential("base_url"))
}

func isMetasoH3Base(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "metaso.cn") &&
		(u.Port() == "" || u.Port() == "443") && u.User == nil &&
		strings.Trim(u.Path, "/") == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

type metasoImageRequest struct {
	Model        string                 `json:"model"`
	Prompt       string                 `json:"prompt"`
	Size         string                 `json:"size"`
	OutputFormat string                 `json:"output_format,omitempty"`
	Images       []metasoImageReference `json:"images,omitempty"`
}

type metasoImageReference struct {
	URL string `json:"image_url"`
}

var metasoImageSizes = map[string][2]string{
	"1:1":  {"1024x1024", "2048x2048"},
	"16:9": {"1376x768", "2720x1536"},
	"9:16": {"768x1376", "1536x2720"},
	"4:3":  {"1184x896", "2368x1760"},
	"3:4":  {"896x1184", "1760x2368"},
	"3:2":  {"1248x832", "2496x1664"},
	"2:3":  {"832x1248", "1664x2496"},
	"21:9": {"1568x672", "3136x1344"},
	"3:1":  {"1728x576", "3552x1184"},
	"1:3":  {"576x1728", "1184x3552"},
}

func metasoImageSize(size, resolution string) (string, string, error) {
	size = strings.ToLower(strings.TrimSpace(size))
	resolution = strings.ToLower(strings.TrimSpace(resolution))
	sizeError := errors.New("MiniMax H3 仅支持 1K 或 2K 图片，请调整尺寸或分辨率。")
	if resolution != "" && resolution != "1k" && resolution != "2k" {
		return "", "", sizeError
	}
	if size == "" || size == "auto" {
		size = "1:1"
	}
	if presets, ok := metasoImageSizes[size]; ok {
		if resolution == "2k" {
			return presets[1], "2K", nil
		}
		return presets[0], "1K", nil
	}
	widthText, heightText, ok := strings.Cut(size, "x")
	w, widthErr := strconv.ParseUint(widthText, 10, 16)
	h, heightErr := strconv.ParseUint(heightText, 10, 16)
	pixels := w * h
	if !ok || widthErr != nil || heightErr != nil || pixels < 655360 ||
		pixels > 16777216 || w > h*3 || h > w*3 {
		return "", "", sizeError
	}
	// The largest documented 2K preset is 3,552 px on its long edge.
	// Bound custom sizes by both the 2K preset area and that edge.
	if w > 3552 || h > 3552 || pixels > 3136*1344 {
		return "", "", sizeError
	}
	tier := "1K"
	if pixels > 1184*896 || w > 1728 || h > 1728 {
		tier = "2K"
	}
	if resolution != "" && !strings.EqualFold(resolution, tier) {
		return "", "", sizeError
	}
	return fmt.Sprintf("%dx%d", w, h), tier, nil
}

func buildMetasoImageBody(body []byte) ([]byte, string, error) {
	in := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || !in.IsObject() {
		return nil, "", errors.New("MiniMax H3 需要 JSON 图片生成请求。")
	}
	prompt := in.Get("prompt")
	if prompt.Type != gjson.String || strings.TrimSpace(prompt.Str) == "" || utf8.RuneCountInString(prompt.Str) > 2000 {
		return nil, "", errors.New("请输入 1 至 2000 个字符的图片描述。")
	}
	size, tier, err := metasoImageSize(in.Get("size").String(), in.Get("resolution").String())
	if err != nil {
		return nil, "", err
	}
	format := strings.ToLower(strings.TrimSpace(in.Get("output_format").String()))
	switch format {
	case "jpg":
		format = "jpeg"
	case "", "jpeg", "png", "webp":
	default:
		return nil, "", errors.New("请选择 JPEG、PNG 或 WebP 图片格式。")
	}
	out := metasoImageRequest{Model: MetasoImageModel, Prompt: prompt.Str, Size: size, OutputFormat: format}
	for _, name := range []string{"image_urls", "reference_images"} {
		refs := in.Get(name)
		if !refs.Exists() || refs.Type == gjson.Null {
			continue
		}
		if !refs.IsArray() {
			return nil, "", errors.New("参考图必须使用图片地址数组。")
		}
		for _, ref := range refs.Array() {
			if ref.IsObject() {
				ref = ref.Get("image_url")
			}
			if ref.Type != gjson.String || strings.TrimSpace(ref.Str) == "" {
				return nil, "", errors.New("请提供有效的参考图地址。")
			}
			if len(out.Images) == 3 {
				return nil, "", errors.New("MiniMax H3 每次最多支持 3 张参考图。")
			}
			out.Images = append(out.Images, metasoImageReference{URL: strings.TrimSpace(ref.Str)})
		}
	}
	data, err := json.Marshal(out)
	return data, tier, err
}

func metasoImageIdempotencyKey(user *User, apiKeyID, accountID int64, clientID string) string {
	if clientID == "" {
		return uuid.NewString()
	}
	scope, _ := json.Marshal([]any{"windhub/minimax-h3-image", user.OrganizationID, user.ID, apiKeyID, accountID, clientID})
	return uuid.NewSHA1(uuid.NameSpaceURL, scope).String()
}

func metasoImageClientID(c *gin.Context) string {
	if id := strings.TrimSpace(c.GetHeader("X-Client-Request-ID")); id != "" {
		return id
	}
	return strings.TrimSpace(c.GetHeader("Idempotency-Key"))
}

func MetasoImageSession(key *APIKey, c *gin.Context) string {
	return metasoImageSession(key, metasoImageClientID(c))
}

func metasoImageSession(key *APIKey, id string) string {
	if id != "" && key.User != nil {
		return OpenAIImageTaskSessionHash(id, key.UserID, key.ID) + ":submit"
	}
	return ""
}

func (s *OpenAIGatewayService) LockMetasoImageSubmission(ctx context.Context, session string) (func(), error) {
	if session == "" {
		return func() {}, nil
	}
	store := s.metasoMediaStore()
	if store == nil {
		return nil, errors.New("H3 image receipt store unavailable")
	}
	lockKey, token := "image-submit:"+session, uuid.NewString()
	locked, err := store.LockMetasoMedia(ctx, lockKey, token, 90*time.Second)
	if err != nil || !locked {
		return nil, errors.New("H3 image submission is temporarily locked")
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = store.UnlockMetasoMedia(ctx, lockKey, token)
	}, nil
}

func (s *OpenAIGatewayService) RecoverMetasoImageSubmission(c *gin.Context, ctx context.Context, key *APIKey, parsed *OpenAIImagesRequest, session, taskHint string) (*Account, *OpenAIForwardResult, error) {
	if session == "" && taskHint == "" {
		return nil, nil, nil
	}
	store := s.metasoMediaStore()
	if store == nil {
		return nil, nil, errors.New("H3 image receipt store unavailable")
	}
	task, err := store.GetMetasoImageSubmission(ctx, session)
	taskKey := OpenAIImageTaskSessionHash(taskHint, key.UserID, key.ID)
	if err == nil && task == nil && taskKey != "" {
		task, err = store.GetMetasoMediaTask(ctx, taskKey)
	}
	fromDatabase := false
	if repo := s.metasoImageReceipts(); repo != nil && task == nil {
		durable, durableErr := repo.GetMetasoImageReceipt(ctx, taskKey, session)
		if durableErr != nil {
			return nil, nil, durableErr
		}
		if durable != nil {
			task, err = durable, nil
			fromDatabase = true
		}
	}
	if err != nil || task == nil {
		return nil, nil, err
	}
	if task.Video || task.UserID != key.UserID || task.APIKeyID != key.ID || task.GroupID != derefGroupID(key.GroupID) ||
		(task.PayloadHash != "" && task.PayloadHash != HashUsageRequestPayload(parsed.metasoBody)) || (taskHint != "" && taskHint != task.TaskID) {
		return nil, nil, metasoImageFailure(http.StatusConflict, nil)
	}
	if fromDatabase {
		if err := s.syncMetasoImageReceipt(ctx, task); err != nil {
			return nil, nil, err
		}
	}
	account, err := s.accountRepo.GetByID(ctx, task.AccountID)
	if err != nil || account == nil {
		return nil, nil, errors.New("H3 image receipt account unavailable")
	}
	return account, &OpenAIForwardResult{RequestID: task.RequestID, ResponseID: task.TaskID, Model: MetasoImageModel,
		UpstreamModel: MetasoImageModel, ImageCount: 1, ImageSize: task.ImageTier,
		MetasoImageTask: true, ImageRecoveryRequestID: metasoImageClientID(c)}, nil
}

type metasoImageQuotaKey struct{}

func WithMetasoImageQuotaRequest(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, metasoImageQuotaKey{}, requestID)
}

type MetasoImageFailure struct {
	HTTPStatus int    `json:"-"`
	Code       string `json:"code"`
	Message    string `json:"message"`
}

func (e *MetasoImageFailure) Error() string { return e.Message }

func metasoImageFailure(status int, body []byte) *MetasoImageFailure {
	data := gjson.ParseBytes(body)
	sub := data.Get("error")
	code := strings.ToLower(firstNonEmpty(sub.Get("code").String(), data.Get("code").String(),
		data.Get("base_resp.status_code").String(), data.Get("RetCode").String()))
	typ := sub.Get("type").String()
	message := sub.Get("message").String() + " " + data.Get("task.error_message").String()
	if status >= 200 && status < 300 {
		status = int(sub.Get("http_code").Int())
	}
	switch {
	case status == 402 || code == "image_trial_exhausted" || typ == "insufficient_balance_error":
		return &MetasoImageFailure{402, "insufficient_balance", "MiniMax H3 可用额度不足，请联系管理员。"}
	case status == 429 || code == "image_concurrency_limit" || typ == "rate_limit_error":
		return &MetasoImageFailure{429, "rate_limit_error", "MiniMax H3 排队已满，请稍后再试。"}
	case status == 422 || code == "1026" || strings.Contains(message, "1026") || strings.Contains(message, "内容安全审核"):
		return &MetasoImageFailure{422, "content_rejected", "图片生成未通过内容审核，请调整描述或参考图后重试。"}
	case status == 409:
		return &MetasoImageFailure{409, "request_conflict", "该请求编号已用于其他图片参数，请使用新的请求编号。"}
	case status == 400:
		return &MetasoImageFailure{400, "invalid_request_error", "MiniMax H3 无法处理这些图片参数，请检查尺寸和参考图。"}
	default:
		return &MetasoImageFailure{502, "image_generation_failed", "MiniMax H3 暂时无法完成图片生成，请稍后再试。"}
	}
}

func metasoImageBusinessError(status int, body []byte) bool {
	data := gjson.ParseBytes(body)
	code := data.Get("code")
	return status < 200 || status >= 300 || data.Get("type").String() == "error" ||
		(data.Get("error").Exists() && data.Get("error").Type != gjson.Null) ||
		(code.String() != "" && code.String() != "0") ||
		data.Get("base_resp.status_code").Int() != 0 || data.Get("RetCode").Int() != 0
}

type MetasoImageTaskResponse struct {
	ID     string              `json:"id,omitempty"`
	TaskID string              `json:"task_id,omitempty"`
	Status string              `json:"status"`
	Data   []metasoImageResult `json:"data,omitempty"`
	Error  *MetasoImageFailure `json:"error,omitempty"`
}

type metasoImageResult struct {
	URL           string `json:"url"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

func newMetasoImageTaskResponse(id, state string) MetasoImageTaskResponse {
	return MetasoImageTaskResponse{ID: id, TaskID: id, Status: state}
}

func metasoImageFailed(id string, failure *MetasoImageFailure) MetasoImageTaskResponse {
	out := newMetasoImageTaskResponse(id, "failed")
	out.Error = failure
	return out
}

func marshalMetasoImageTask(result MetasoImageTaskResponse) []byte {
	body, _ := json.Marshal(result)
	return body
}

func normalizeMetasoImageQuery(taskID string, status int, body []byte) (MetasoImageTaskResponse, bool) {
	data := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || metasoImageBusinessError(status, body) ||
		data.Get("task.id").String() != taskID {
		return newMetasoImageTaskResponse(taskID, "running"), false
	}
	switch data.Get("task.status").String() {
	case "queued", "running":
		return newMetasoImageTaskResponse(taskID, "running"), false
	case "succeeded":
		rawURL := data.Get("task.content.url").String()
		if !validMetasoImageURL(rawURL) {
			return newMetasoImageTaskResponse(taskID, "running"), false
		}
		out := newMetasoImageTaskResponse(taskID, "completed")
		out.Data = []metasoImageResult{{URL: rawURL, RevisedPrompt: data.Get("task.enhanced_prompt").String()}}
		return out, true
	case "failed", "cancelled", "blocked":
		return metasoImageFailed(taskID, metasoImageFailure(status, body)), true
	default:
		return newMetasoImageTaskResponse(taskID, "running"), false
	}
}

func validMetasoImageURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && validMetasoSignedURL(u)
}

func validMetasoSignedURL(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || u.Fragment != "" ||
		(u.Port() != "" && u.Port() != "443") || !metasoH3ContentHosts[strings.ToLower(u.Hostname())] {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["signature"]) != 1 || len(query["expires"]) != 1 {
		return false
	}
	expires, err := strconv.ParseUint(query.Get("expires"), 10, 63)
	return err == nil && expires > 0 && strings.TrimSpace(query.Get("signature")) != ""
}

func (s *OpenAIGatewayService) metasoMediaRequest(ctx context.Context, a *Account, method, path, requestID string, body []byte) (int, []byte, error) {
	if !a.IsMetasoImageAccount() {
		return 0, nil, errors.New("MiniMax H3 账号不可用。")
	}
	ctx, cancel := context.WithTimeout(WithHTTPUpstreamRedirectsDisabled(ctx), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, metasoH3BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	token := strings.TrimSpace(a.GetCredential("api_key"))
	if token == "" {
		return 0, nil, errors.New("MiniMax H3 账号不可用。")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if requestID != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", requestID)
	}
	proxy := ""
	if a.Proxy != nil && a.ProxyID != nil {
		proxy = a.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxy, a.ID, a.Concurrency)
	if err != nil {
		return 0, nil, errors.New("MiniMax H3 连接暂时不可用。")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := ReadUpstreamResponseBody(resp.Body, s.cfg, nil, nil)
	return resp.StatusCode, raw, err
}

func (s *OpenAIGatewayService) metasoImageAccounts(ctx context.Context, groupID *int64, platform string, pinned int64) (map[int64]struct{}, error) {
	accounts, err := s.listSchedulableAccounts(ctx, groupID, platform)
	if err != nil {
		return nil, err
	}
	excluded := make(map[int64]struct{})
	for i := range accounts {
		a := &accounts[i]
		mapped, matched := a.ResolveMappedModel(MetasoImageModel)
		if !a.IsMetasoImageAccount() || !matched || !IsMetasoImageModel(mapped) || (pinned > 0 && a.ID != pinned) {
			excluded[a.ID] = struct{}{}
		}
	}
	return excluded, nil
}

func (s *OpenAIGatewayService) SelectMetasoImageAccount(ctx context.Context, groupID *int64, sessionHash, model, platform string) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	store := s.metasoMediaStore()
	var pinned int64
	if sessionHash != "" {
		if store == nil {
			return nil, OpenAIAccountScheduleDecision{}, ErrNoAvailableAccounts
		}
		var err error
		pinned, err = store.PinMetasoImageAccount(ctx, derefGroupID(groupID), sessionHash, 0, metasoMediaRetention)
		if err != nil {
			return nil, OpenAIAccountScheduleDecision{}, err
		}
	}
	excluded, err := s.metasoImageAccounts(ctx, groupID, platform, pinned)
	if err != nil {
		return nil, OpenAIAccountScheduleDecision{}, err
	}
	selection, decision, err := s.selectAccountWithScheduler(ctx, groupID, "", sessionHash, model, excluded,
		OpenAIUpstreamTransportHTTPSSE, "", "", false, platform, false, false)
	if err != nil || selection == nil || selection.Account == nil || sessionHash == "" {
		return selection, decision, err
	}
	accountID, pinErr := store.PinMetasoImageAccount(ctx, derefGroupID(groupID), sessionHash, selection.Account.ID, metasoMediaRetention)
	if pinErr == nil && accountID == selection.Account.ID {
		return selection, decision, nil
	}
	if selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
	// Reusing a client request ID on a new upstream account can create a second
	// paid task. An unavailable pinned account must fail before dispatch.
	return nil, decision, ErrNoAvailableAccounts
}

func (s *OpenAIGatewayService) forwardMetasoImage(ctx context.Context, c *gin.Context, account *Account, key *APIKey, parsed *OpenAIImagesRequest, body []byte) (*OpenAIForwardResult, error) {
	if failure := s.MetasoImageSubmissionFailure(); failure != nil {
		return nil, failure
	}
	start := time.Now()
	translated, tier := parsed.metasoBody, parsed.metasoTier
	if translated == nil {
		var err error
		translated, tier, err = buildMetasoImageBody(body)
		if err != nil {
			return nil, &MetasoImageFailure{400, "invalid_request_error", err.Error()}
		}
	}
	clientID := metasoImageClientID(c)
	idempotencyID := metasoImageIdempotencyKey(key.User, key.ID, account.ID, clientID)
	recoveryID := clientID
	if recoveryID == "" {
		recoveryID = idempotencyID
	}
	quotaRequestID, _ := ctx.Value(metasoImageQuotaKey{}).(string)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	lease, err := s.acquireMetasoMedia(ctx, account)
	if err != nil {
		return nil, err
	}
	SetActualOpenAIUpstreamEndpoint(c, metasoImagePath)
	status, raw, requestErr := s.metasoMediaRequest(ctx, account, http.MethodPost, metasoImagePath, idempotencyID, translated)
	if requestErr != nil || metasoImageBusinessError(status, raw) {
		if status >= 400 && status < 500 || (requestErr == nil && status >= 200 && status < 300) {
			s.releaseMetasoMedia(ctx, lease)
		} else {
			slog.Warn("h3_image_submission_unconfirmed", "request_id", idempotencyID, "account_id", account.ID, "http_status", status)
		}
		return nil, metasoImageFailure(status, raw)
	}
	taskID := gjson.GetBytes(raw, "task_id").String()
	if len(taskID) > 128 || !arkVideoTaskID.MatchString(taskID) {
		return nil, metasoImageFailure(0, nil)
	}
	task := MetasoMediaTask{
		Key:    OpenAIImageTaskSessionHash(taskID, key.UserID, key.ID),
		TaskID: taskID, AccountID: account.ID, UserID: key.UserID, APIKeyID: key.ID,
		GroupID: derefGroupID(key.GroupID), Lease: lease, CreatedAt: time.Now(),
		QuotaRequestID: quotaRequestID,
		SubmissionKey:  metasoImageSession(key, recoveryID), RequestID: idempotencyID,
		PayloadHash: HashUsageRequestPayload(translated), ImageTier: tier, BillingPending: true,
	}
	// Persist acceptance before pushing it to Redis. A missing Redis write can
	// be recovered by the original request or the database reconciliation scan.
	result := &OpenAIForwardResult{RequestID: idempotencyID, ResponseID: taskID, Model: MetasoImageModel,
		UpstreamModel: MetasoImageModel, ImageCount: 1, ImageSize: tier, Duration: time.Since(start), MetasoImageTask: true,
		ImageRecoveryRequestID: recoveryID}
	if err := s.registerMetasoImageReceipt(ctx, &task); err != nil {
		return result, &MetasoImageFailure{503, "image_receipt_unavailable", "图片任务回执暂时不可用，请使用原请求编号重试。"}
	}
	return result, nil
}

func (s *OpenAIGatewayService) registerMetasoImageReceipt(ctx context.Context, task *MetasoMediaTask) error {
	repo := s.metasoImageReceipts()
	if repo == nil {
		return s.trackMetasoMedia(ctx, task)
	}
	stored, err := repo.SaveMetasoImageReceipt(ctx, task, metasoMediaRetention)
	if err != nil {
		// Preserve the running task in Redis during a database outage as well.
		// Its next poll or billing retry can backfill the durable receipt.
		_ = s.trackMetasoMedia(ctx, task)
		return err
	}
	if stored.Lease != task.Lease {
		s.releaseMetasoMedia(ctx, task.Lease)
	}
	return s.syncMetasoImageReceipt(ctx, stored)
}
