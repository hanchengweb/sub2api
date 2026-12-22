package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const CompShareH3Model = "MiniMax-H3"
const compShareH3BaseURL = "https://cp.compshare.cn"
const CompShareH3ContextKey = "compshare_h3_snapshot"

// IsCompShareH3Model 判断模型名是否属于 H3：旧名 MiniMax-H3，或固定上游的线路名（见 h3_lines.go）。
func IsCompShareH3Model(model string) bool {
	model = strings.TrimSpace(model)
	return model == CompShareH3Model || IsH3LineModel(model)
}

// The endpoint and API-key account jointly select this protocol; model labels alone do not.
func (a *Account) IsCompShareH3Account() bool {
	if a == nil || a.Platform != PlatformGrok || a.Type != AccountTypeAPIKey {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(a.GetCredential("base_url")))
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "cp.compshare.cn") &&
		(u.Port() == "" || u.Port() == "443") && u.User == nil && strings.Trim(u.Path, "/") == "" && u.RawQuery == "" && u.Fragment == ""
}

func buildCompShareH3URL(a *Account, cfg *config.Config, endpoint GrokMediaEndpoint, id string) (string, error) {
	if !a.IsH3VideoAccount() {
		return "", errors.New("H3 video account required")
	}
	base := h3BaseURL(a)
	if _, err := grokOperatorPolicyValidator(cfg)(base); err != nil {
		return "", err
	}
	// 秘塔的 V2 接口比 CompShare 多一层 /api 前缀，其余路径与字段同构。
	prefix := ""
	if a.IsMetasoH3Account() {
		prefix = "/api"
	}
	switch endpoint {
	case GrokMediaEndpointVideosGenerations:
		return base + prefix + "/minimax/v2/video_generation", nil
	case GrokMediaEndpointVideoStatus:
		if !arkVideoTaskID.MatchString(id) {
			return "", errors.New("invalid H3 task ID")
		}
		return base + prefix + "/minimax/v2/query/video_generation/" + id, nil
	default:
		return "", errors.New("H3 supports generation and task lookup only")
	}
}

// NormalizeCompShareH3Request accepts the playground contract and the native content contract.
// All paid optional features stay closed until their prices are configured.
func NormalizeCompShareH3Request(body []byte) ([]byte, error) {
	var in map[string]json.RawMessage
	if json.Unmarshal(body, &in) != nil || in == nil {
		return nil, errors.New("H3 requires a JSON object")
	}
	allowed := map[string]bool{"model": true, "prompt": true, "content": true, "resolution": true, "duration": true, "ratio": true, "aspect_ratio": true, "image": true, "reference_images": true, "n": true, "video_generation_mode": true, "use_context_ir": true, "skill_id": true, "mute_audio": true, "aigc_watermark": true, "watermark": true, "callback_url": false, "callback_token": false}
	for k := range in {
		if !allowed[k] {
			return nil, fmt.Errorf("unsupported H3 parameter: %s", k)
		}
	}
	// 线路名只在入口出现；规范化后的请求（回执、发给上游的请求体）一律写规范名 MiniMax-H3。
	if requested := gjson.GetBytes(body, "model").String(); requested != CompShareH3Model && !IsH3LineModel(requested) {
		return nil, errors.New("unsupported video model")
	}
	if raw, ok := in["use_context_ir"]; ok && string(raw) != "false" {
		return nil, errors.New("H3 prompt optimization is not priced")
	}
	if _, ok := in["skill_id"]; ok {
		return nil, errors.New("H3 Skills are not priced")
	}
	if raw, ok := in["n"]; ok && string(raw) != "1" {
		return nil, errors.New("H3 supports one video per request")
	}
	// 清晰度、时长越界返回带原因的类型化错误：文案保持原样，网关入口据此按当前线路的规格生成给用户的说明。
	duration := 5
	if raw, ok := in["duration"]; ok {
		const durationMessage = "H3 duration must be an integer from 4 to 30"
		if string(raw) == "null" || json.Unmarshal(raw, &duration) != nil {
			return nil, errors.New(durationMessage)
		}
		if duration < h3MinDurationSeconds || duration > h3CompShareMaxDurationSeconds {
			return nil, &h3ParamError{reason: h3ViolationDuration, message: durationMessage}
		}
	}
	res := H3DefaultResolution
	if raw, ok := in["resolution"]; ok {
		if json.Unmarshal(raw, &res) != nil {
			return nil, errors.New("invalid H3 resolution")
		}
		res = strings.ToUpper(strings.TrimSpace(res))
	}
	if !h3ResolutionListed(h3CompShareResolutions, res) {
		return nil, &h3ParamError{reason: h3ViolationResolution, message: "H3 resolution must be 480P, 768P, 1080P, 2K or 4K"}
	}
	ratio := "16:9"
	if raw, ok := in["aspect_ratio"]; ok {
		if json.Unmarshal(raw, &ratio) != nil {
			return nil, errors.New("invalid H3 aspect ratio")
		}
	}
	if raw, ok := in["ratio"]; ok {
		if json.Unmarshal(raw, &ratio) != nil {
			return nil, errors.New("invalid H3 ratio")
		}
		if a, ok := in["aspect_ratio"]; ok && string(a) != string(raw) {
			return nil, errors.New("conflicting H3 ratios")
		}
	}
	switch ratio {
	case "adaptive", "21:9", "16:9", "4:3", "1:1", "3:4", "9:16":
	default:
		return nil, errors.New("unsupported H3 ratio")
	}
	var content []map[string]any
	if raw, ok := in["content"]; ok {
		for _, key := range []string{"prompt", "image", "reference_images"} {
			if _, exists := in[key]; exists {
				return nil, errors.New("use native H3 content or prompt/image fields, not both")
			}
		}
		if json.Unmarshal(raw, &content) != nil || len(content) == 0 {
			return nil, errors.New("invalid H3 content")
		}
	} else {
		var prompt string
		if json.Unmarshal(in["prompt"], &prompt) != nil || strings.TrimSpace(prompt) == "" {
			return nil, errors.New("H3 prompt is required")
		}
		content = append(content, map[string]any{"type": "text", "text": prompt})
		if raw, ok := in["image"]; ok {
			image := grokMediaJSONImageURL(gjson.ParseBytes(raw))
			if image == "" {
				_ = json.Unmarshal(raw, &image)
			}
			if image == "" {
				return nil, errors.New("invalid H3 image")
			}
			content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}, "role": "first_frame"})
		}
		for _, image := range gjson.GetBytes(body, "reference_images").Array() {
			imageURL := grokMediaJSONImageURL(image)
			if imageURL == "" && image.Type == gjson.String {
				imageURL = image.String()
			}
			if imageURL == "" {
				return nil, errors.New("invalid H3 reference image")
			}
			content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": imageURL}, "role": "reference_image"})
		}
	}
	hasText := false
	for _, item := range content {
		typ, _ := item["type"].(string)
		for key := range item {
			if key != "type" && key != "text" && key != "image_url" && key != "audio_url" && key != "role" {
				return nil, errors.New("unsupported H3 content field")
			}
		}
		switch typ {
		case "text":
			txt, _ := item["text"].(string)
			hasText = hasText || strings.TrimSpace(txt) != ""
		case "image_url", "audio_url":
			asset, ok := item[typ].(map[string]any)
			if !ok {
				return nil, errors.New("invalid H3 media URL")
			}
			raw, _ := asset["url"].(string)
			u, err := url.Parse(raw)
			if len(asset) != 1 || err != nil || (u.Scheme != "https" && !(typ == "image_url" && strings.HasPrefix(raw, "data:image/"))) || u.User != nil || (u.Scheme == "https" && (u.Hostname() == "" || (u.Port() != "" && u.Port() != "443"))) {
				return nil, errors.New("invalid H3 media URL")
			}
			role, _ := item["role"].(string)
			if typ == "audio_url" && role != "reference_audio" {
				return nil, errors.New("invalid H3 audio role")
			}
			if typ == "image_url" && role != "" && role != "first_frame" && role != "last_frame" && role != "reference_image" {
				return nil, errors.New("invalid H3 image role")
			}
		default:
			return nil, errors.New("H3 video references are not priced or content type is unsupported")
		}
	}
	if !hasText {
		return nil, errors.New("H3 text prompt is required")
	}
	out := map[string]any{"model": CompShareH3Model, "content": content, "resolution": res, "duration": duration, "ratio": ratio, "use_context_ir": false}
	for _, key := range []string{"mute_audio", "aigc_watermark"} {
		if raw, ok := in[key]; ok {
			if string(raw) != "true" && string(raw) != "false" {
				return nil, fmt.Errorf("invalid H3 %s", key)
			}
			out[key] = json.RawMessage(raw)
		}
	}
	if raw, ok := in["watermark"]; ok {
		if string(raw) != "true" && string(raw) != "false" {
			return nil, errors.New("invalid H3 watermark")
		}
		out["aigc_watermark"] = json.RawMessage(raw)
	}
	return json.Marshal(out)
}

type CompShareH3Snapshot struct {
	RequestID           string               `json:"request_id"`
	MediaQuotaRequestID string               `json:"media_quota_request_id,omitempty"`
	TaskID              string               `json:"task_id"`
	UserID              int64                `json:"user_id"`
	APIKeyID            int64                `json:"api_key_id"`
	GroupID             int64                `json:"group_id"`
	AccountID           int64                `json:"account_id"`
	PayloadHash         string               `json:"payload_hash"`
	Request             json.RawMessage      `json:"request"`
	Resolution          string               `json:"resolution"`
	Duration            int                  `json:"duration"`
	Prices              map[string]float64   `json:"prices"`
	Multiplier          float64              `json:"multiplier"`
	BaseCost            float64              `json:"base_cost"`
	Credits             float64              `json:"credits"`
	Billing             *UsageBillingCommand `json:"billing,omitempty"`
	// Vendor 记录这笔预留提交给了哪家上游；历史行为空，等同 compshare。
	Vendor string `json:"vendor,omitempty"`
	// Line 是这一单实际走的线路名（MiniMax-H3-CompShare / MiniMax-H3-Metaso），由运营策略或管理员测试头决定；自动（旧名路径）与历史回执为空。
	// 它决定重放核对的载荷哈希、用量记录里的模型名、额度预留里的模型名与失败时的文案。
	Line           string `json:"line,omitempty"`
	Dispatched     bool   `json:"-"`
	Settled        bool   `json:"-"`
	TerminalStatus string `json:"-"`
	// CreatedAt 是预留（提交）时间，只在读回执时由库填充；零值表示不知道，按「未超时」处理。
	CreatedAt time.Time `json:"-"`
	// Verify 只在重放校验时置位：用同一幂等键向原上游再确认一次，不重新预留、不重新认领。
	Verify bool `json:"-"`
}

// 已发出提交但没拿到任务号、也没结算：只有秘塔支持用同一幂等键向原上游核实，CompShare 保持原样等待人工处理。
func (s *CompShareH3Snapshot) NeedsSubmissionVerification() bool {
	return s != nil && s.Vendor == h3VendorMetaso && s.Dispatched && !s.Settled && s.TaskID == ""
}

// The receipt freezes whether this task uses organization seconds. Old receipts
// have no marker and keep their original balance-only accounting on every replay.
func (s *CompShareH3Snapshot) BillingMode() string {
	if s != nil && s.MediaQuotaRequestID != "" {
		return "organization_quota"
	}
	return "balance"
}

type CompShareH3Repository interface {
	GetCompShareH3(context.Context, string, int64, int64) (*CompShareH3Snapshot, error)
	ClaimCompShareH3(context.Context, string) (bool, error)
	BindCompShareH3(context.Context, string, string) error
	SettleCompShareH3(context.Context, string, int64, int64, string, string, float64) (float64, error)
}

// h3WalkAttempts 沿同一幂等键的预留链往后找：被整笔释放并转给别家的（submission_failover）跳过，
// 第一条仍有效的就是这个键当前的回执；没有有效回执时返回下一次预留应使用的序号。
// acceptedHashes 是重放核对接受的载荷哈希集合（新格式，加上线路名并进哈希的旧格式）；为空表示不核对。
func h3WalkAttempts(ctx context.Context, repo CompShareH3Repository, userID, keyID int64, id string, acceptedHashes []string) (live *CompShareH3Snapshot, next int, err error) {
	for attempt := 0; attempt < h3MaxSubmissionAttempts; attempt++ {
		snap, err := repo.GetCompShareH3(ctx, h3AttemptRequestID(userID, keyID, id, attempt), userID, keyID)
		if err != nil {
			return nil, 0, err
		}
		if snap == nil {
			return nil, attempt, nil
		}
		if len(acceptedHashes) > 0 && !h3HashAccepted(snap.PayloadHash, acceptedHashes) {
			return nil, 0, ErrUsageBillingRequestConflict
		}
		if snap.Settled && snap.TerminalStatus == h3SubmissionFailoverStatus {
			continue
		}
		return snap, attempt, nil
	}
	return nil, h3MaxSubmissionAttempts, nil
}

// FindCompShareH3Receipt 按幂等键找到当前有效的回执（没有则返回 nil），供 handler 在选账号前决定是否重放。
// 请求体无法规范化时返回 nil：由后续的预留流程给出原来的参数错误。
func (s *OpenAIGatewayService) FindCompShareH3Receipt(ctx context.Context, key *APIKey, body []byte, id string) (*CompShareH3Snapshot, error) {
	repo, ok := s.usageBillingRepo.(CompShareH3Repository)
	if !ok || key == nil || strings.TrimSpace(id) == "" || len(id) > 128 {
		return nil, nil
	}
	canonical, err := NormalizeCompShareH3Request(body)
	if err != nil {
		return nil, nil
	}
	live, _, err := h3WalkAttempts(ctx, repo, key.UserID, key.ID, id, h3PayloadHashes(canonical))
	return live, err
}

func (s *OpenAIGatewayService) PrepareCompShareH3(ctx context.Context, key *APIKey, a *Account, body []byte, id string) (*CompShareH3Snapshot, error) {
	repo, ok := s.usageBillingRepo.(CompShareH3Repository)
	if !ok {
		return nil, errors.New("H3 durable billing unavailable")
	}
	if key == nil || key.User == nil || key.Group == nil || key.GroupID == nil || a == nil || !a.IsH3VideoAccount() || a.GetMappedModel(CompShareH3Model) != CompShareH3Model || strings.TrimSpace(a.GetCredential("api_key")) == "" {
		return nil, errors.New("H3 requires a configured upstream API-key route")
	}
	if _, err := buildCompShareH3URL(a, s.cfg, GrokMediaEndpointVideosGenerations, ""); err != nil {
		return nil, err
	}
	canonical, err := NormalizeCompShareH3Request(body)
	if err != nil {
		return nil, err
	}
	if len(id) > 128 {
		return nil, errors.New("H3 idempotency key exceeds 128 characters")
	}
	if id == "" {
		id = generateRequestID()
	}
	// 请求体里的模型名已在网关入口改写成运营当前的线路（auto 时是 MiniMax-H3）；回执记下实际线路。
	// 新回执的哈希与线路无关；查已有回执时同时接受改动前带线路名的哈希。
	line := H3LineOfBody(body)
	hash := h3PayloadHash(canonical)
	snap, attempt, err := h3WalkAttempts(ctx, repo, key.UserID, key.ID, id, h3PayloadHashes(canonical))
	if err != nil {
		return nil, err
	}
	if snap != nil {
		return snap, nil
	}
	if attempt >= h3MaxSubmissionAttempts {
		return nil, errors.New("H3 submission attempts exhausted for this idempotency key")
	}
	// 新建预留之前才判断这家上游能不能接这个请求；已有回执的重放按原上游处理，不再重判。
	// 线路请求再多一道：账号必须是这条线路的上游，且账号映射里有线路名（没有就是停接）。
	if line != "" && !H3AccountServesLine(a, line) {
		return nil, ErrH3LineUnavailable
	}
	if a.IsMetasoH3Account() {
		if err := metasoH3Eligible(canonical); err != nil {
			return nil, err
		}
	}
	requestID := h3AttemptRequestID(key.UserID, key.ID, id, attempt)
	prices := map[string]float64{}
	for _, res := range []string{"480p", "768p", "1080p", "2k", "4k"} {
		p := key.Group.GetVideoModelPrice(CompShareH3Model, res)
		if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p <= 0 {
			return nil, errors.New("H3 requires configured model prices for all five resolutions")
		}
		prices[res] = *p
	}
	base := s.ResolveUserGroupRateMultiplier(ctx, key.UserID, *key.GroupID, key.Group.RateMultiplier)
	mult := resolveVideoRateMultiplier(key, base)
	if math.IsNaN(mult) || math.IsInf(mult, 0) || mult <= 0 {
		return nil, errors.New("H3 requires a positive video rate multiplier")
	}
	res := strings.ToLower(gjson.GetBytes(canonical, "resolution").String())
	duration := int(gjson.GetBytes(canonical, "duration").Int())
	cost := prices[res] * float64(duration)
	vendor := ""
	if a.IsMetasoH3Account() {
		vendor = h3VendorMetaso
	}
	return &CompShareH3Snapshot{RequestID: requestID, UserID: key.UserID, APIKeyID: key.ID, GroupID: *key.GroupID, AccountID: a.ID, PayloadHash: hash, Request: canonical, Resolution: res, Duration: duration, Prices: prices, Multiplier: mult, BaseCost: cost, Credits: cost * mult, Vendor: vendor, Line: line}, nil
}

func (s *OpenAIGatewayService) ClaimCompShareH3(ctx context.Context, snap *CompShareH3Snapshot) (bool, error) {
	repo, ok := s.usageBillingRepo.(CompShareH3Repository)
	if !ok {
		return false, errors.New("H3 billing unavailable")
	}
	claimed, err := repo.ClaimCompShareH3(ctx, snap.RequestID)
	if errors.Is(err, ErrMediaQuotaExceeded) {
		// Expiry was verified before the dispatch claim. No supplier request was
		// sent, so release both reservations instead of leaving an unknown task.
		if releaseErr := s.settleCompShareH3(ctx, snap, "submission_rejected", "", 0); releaseErr != nil {
			return false, fmt.Errorf("H3 undispatched reservation release failed: %w", releaseErr)
		}
	}
	return claimed, err
}

func (s *OpenAIGatewayService) GetCompShareH3(ctx context.Context, id string, userID, keyID int64) (*CompShareH3Snapshot, error) {
	if s == nil {
		return nil, nil
	}
	repo, ok := s.usageBillingRepo.(CompShareH3Repository)
	if !ok {
		return nil, nil
	}
	return repo.GetCompShareH3(ctx, id, userID, keyID)
}

func compShareH3ContentURL(body []byte) (string, error) {
	if gjson.GetBytes(body, "task.status").String() != "succeeded" {
		return "", errors.New("H3 video is not ready")
	}
	raw := gjson.GetBytes(body, "task.content.url").String()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") || (u.Hostname() != "compshare-files.cn-wlcb.ufileos.com" && u.Hostname() != "cdn-files.compshare.cn") {
		return "", errors.New("CompShare returned an unsupported video content URL")
	}
	return u.String(), nil
}

func CompShareH3SettlementAmount(snap *CompShareH3Snapshot, status, res string, seconds float64) (float64, error) {
	switch status {
	case "failed", "cancelled", "blocked", "submission_rejected", h3SubmissionFailoverStatus:
		return 0, nil
	case "succeeded":
	default:
		return 0, errors.New("H3 task is not terminal")
	}
	res = strings.ToLower(res)
	price, ok := snap.Prices[res]
	if !ok || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || seconds > float64(snap.Duration) {
		return 0, errors.New("H3 terminal usage requires review")
	}
	// Never settle an unexplained upgrade or a different native tier.
	if res != snap.Resolution && !(res == "768p" && (snap.Resolution == "1080p" || snap.Resolution == "2k" || snap.Resolution == "4k")) {
		return 0, errors.New("H3 delivered resolution requires review")
	}
	amount := price * seconds * snap.Multiplier
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 || amount > snap.Credits+0.0000001 {
		return 0, errors.New("H3 terminal cost exceeds reservation")
	}
	return amount, nil
}

func (s *OpenAIGatewayService) settleCompShareH3(ctx context.Context, snap *CompShareH3Snapshot, status, res string, seconds float64) error {
	repo, ok := s.usageBillingRepo.(CompShareH3Repository)
	if !ok {
		return errors.New("H3 billing unavailable")
	}
	refund, err := repo.SettleCompShareH3(ctx, snap.RequestID, snap.UserID, snap.APIKeyID, status, res, seconds)
	if err == nil {
		// 结算已提交；缓存清理尽力而为，失败只会让缓存多活到自然过期，不影响账本。
		_ = s.invalidateAfterCompShareH3Settle(ctx, snap, refund)
	}
	return err
}

// rejectH3Submission 处理「上游明确没有建单」的提交：整笔释放预留与额度。
// 还有别的 H3 账号可接力时，预留以 submission_failover 结算并返回故障转移错误，由 handler 换账号重新预留，不写响应；
// 否则按原行为以 submission_rejected 结算并立即把拒绝回给用户。
func (s *OpenAIGatewayService) rejectH3Submission(ctx context.Context, c *gin.Context, a *Account, snap *CompShareH3Snapshot, status int, outcome h3SubmissionOutcome) error {
	failover := outcome == h3SubmissionFailover && c.GetBool(H3FailoverAllowedKey)
	settled := "submission_rejected"
	if failover {
		settled = h3SubmissionFailoverStatus
	}
	if err := s.settleCompShareH3(ctx, snap, settled, "", 0); err != nil {
		return err
	}
	httpStatus, code, message := h3SubmissionRejection(a, status)
	rejection := &H3SubmissionFailoverError{RequestID: snap.RequestID, AccountID: a.ID, Vendor: h3Vendor(a), Status: httpStatus, Code: code, Message: message}
	rejection.adjustForLine(snap.Line)
	if failover {
		return rejection
	}
	rejection.WriteResponse(c)
	if status == 0 {
		return fmt.Errorf("%s connection failed before submission", rejection.Vendor)
	}
	if a.IsMetasoH3Account() {
		return fmt.Errorf("Metaso HTTP %d", status)
	}
	return fmt.Errorf("CompShare HTTP %d", status)
}

func (s *OpenAIGatewayService) forwardCompShareH3(ctx context.Context, c *gin.Context, a *Account, endpoint GrokMediaEndpoint, id string, body []byte, contentType string) (forwardResult *OpenAIForwardResult, forwardErr error) {
	start := time.Now()
	repo, ok := s.usageBillingRepo.(CompShareH3Repository)
	if !ok {
		return nil, errors.New("H3 durable billing unavailable")
	}
	requestedID := id
	var snap *CompShareH3Snapshot
	if endpoint == GrokMediaEndpointVideosGenerations {
		raw, _ := c.Get(CompShareH3ContextKey)
		snap, _ = raw.(*CompShareH3Snapshot)
		if snap == nil {
			return nil, errors.New("H3 billing reservation required")
		}
		body = snap.Request
	} else {
		raw, _ := c.Get(CompShareH3ContextKey)
		snap, _ = raw.(*CompShareH3Snapshot)
		if snap == nil {
			return nil, errors.New("H3 owner snapshot required")
		}
		if snap.TaskID == "" {
			if snap.Settled {
				c.JSON(200, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "failed", "billing_mode": snap.BillingMode()})
				return &OpenAIForwardResult{}, nil
			}
			c.JSON(202, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "unknown", "message": "Submission receipt is unknown; query this original request only"})
			return &OpenAIForwardResult{}, nil
		}
		id = snap.TaskID
	}
	defer func() {
		var failover *H3SubmissionFailoverError
		if forwardErr != nil && !errors.As(forwardErr, &failover) && c.Writer.Size() < 0 {
			c.JSON(502, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "unknown", "error": gin.H{"code": "h3_submission_unknown", "message": "Query this original request only; do not resubmit"}})
		}
	}()
	token, _, err := s.getRequestCredential(ctx, c, a)
	if err != nil {
		return nil, err
	}
	if endpoint == GrokMediaEndpointVideoContent {
		return s.forwardGrokMediaVideoContent(ctx, c, a, token, id, start)
	}
	target, err := buildCompShareH3URL(a, s.cfg, endpoint, id)
	if err != nil {
		return nil, err
	}
	if endpoint == GrokMediaEndpointVideosGenerations && a.IsMetasoH3Account() {
		if body, err = buildMetasoH3Body(snap.Request); err != nil {
			return nil, err
		}
	}
	SetActualOpenAIUpstreamEndpoint(c, strings.TrimPrefix(target, h3BaseURL(a)))
	upstreamCtx, release := detachUpstreamContext(ctx)
	defer release()
	ctx = upstreamCtx
	// 已绑任务号的状态查询：上游挂起时由网关先于客户端的超时结束这次调用，回「处理中」而不是让客户端等到超时。
	// 截止时间只约束这一次上游请求（含读正文），不带进后面的结算与账号处理。
	isStatusQuery := endpoint == GrokMediaEndpointVideoStatus
	reqCtx := upstreamCtx
	if isStatusQuery {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(upstreamCtx, h3StatusQueryTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(reqCtx), endpoint.httpMethod(), target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if endpoint == GrokMediaEndpointVideosGenerations {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", snap.RequestID)
	}
	proxy := ""
	if a.Proxy != nil && a.ProxyID != nil {
		proxy = a.Proxy.URL()
	}
	var lease MetasoMediaLease
	if endpoint == GrokMediaEndpointVideosGenerations && a.IsMetasoH3Account() {
		lease, err = s.acquireMetasoMedia(ctx, a)
		if err != nil {
			if snap.Verify {
				return nil, err
			}
			if settleErr := s.settleCompShareH3(ctx, snap, "submission_rejected", "", 0); settleErr != nil {
				return nil, settleErr
			}
			var failure *MetasoImageFailure
			if errors.As(err, &failure) {
				c.JSON(failure.HTTPStatus, gin.H{"status": "failed", "error": failure})
			}
			return nil, err
		}
	}
	resp, err := s.httpUpstream.Do(req, proxy, a.ID, a.Concurrency)
	if err != nil {
		if isStatusQuery {
			reason := h3QueryFailureReason(err, reqCtx)
			s.recordH3UpstreamEvidence(c, a, snap, endpoint, 0, nil, []byte(err.Error()), reason)
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, reason, err)
		}
		// 秘塔：连接建立前就失败，请求一个字节都没发出，上游不可能建单，可以放心换另一家。
		// CompShare 的行为保持原样（一律当作结果未知）。
		if endpoint == GrokMediaEndpointVideosGenerations && !snap.Verify && a.IsMetasoH3Account() && isH3PreSendTransportError(err) {
			s.releaseMetasoMedia(ctx, lease)
			s.tempUnscheduleGrok(ctx, a, 2*time.Minute, "grok upstream temporary error")
			setOpsUpstreamError(c, 0, "Metaso connection failed before the request was sent", "")
			s.recordH3UpstreamEvidence(c, a, snap, endpoint, 0, nil, []byte(err.Error()), "connection_failed_before_send")
			return nil, s.rejectH3Submission(ctx, c, a, snap, 0, h3SubmissionFailover)
		}
		s.recordH3UpstreamEvidence(c, a, snap, endpoint, 0, nil, []byte(err.Error()), "transport_error")
		c.JSON(502, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "unknown", "error": gin.H{"code": "h3_submission_unknown", "message": "Continue querying the original request; do not resubmit"}})
		return nil, err
	}
	defer resp.Body.Close()
	// 状态查询读到超限正文时不在这里写 502，由下面统一回「处理中」，避免一次响应写两段 JSON。
	onTooLarge := TooLargeWriter(openAITooLargeError)
	if isStatusQuery {
		onTooLarge = nil
	}
	raw, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, onTooLarge)
	if err != nil {
		if isStatusQuery {
			reason := h3QueryFailureReason(err, reqCtx)
			s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, nil, reason)
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, reason, err)
		}
		return nil, err
	}
	if resp.StatusCode >= 300 {
		outcome := h3SubmissionUnknown
		if endpoint == GrokMediaEndpointVideosGenerations && !snap.Verify {
			outcome = h3ClassifySubmission(a, resp.StatusCode)
		}
		evidenceReason := "http_error_unknown_outcome"
		if outcome != h3SubmissionUnknown {
			if lease.ID != "" {
				s.releaseMetasoMedia(ctx, lease)
			}
			evidenceReason = "http_error_no_task"
		}
		s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, raw, evidenceReason)
		if a.IsMetasoH3Account() {
			// 复用网关现有的账号异常机制：401/402/403/5xx 会临时下线账号并写入运维错误日志，
			// 余额不足（402）因此会在后台账号列表与 ops 错误里可见。429 只是并发占满，不下线账号。
			// 运维错误记录里的上游状态、错误码与脱敏原文已由 recordH3UpstreamEvidence 写入。
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
				s.handleGrokAccountUpstreamError(ctx, a, resp.StatusCode, resp.Header, raw)
			default:
				if resp.StatusCode >= 500 {
					s.handleGrokAccountUpstreamError(ctx, a, resp.StatusCode, resp.Header, raw)
				}
			}
		}
		if outcome != h3SubmissionUnknown {
			return nil, s.rejectH3Submission(ctx, c, a, snap, resp.StatusCode, outcome)
		}
		if isStatusQuery {
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, evidenceReason, fmt.Errorf("H3 query HTTP %d", resp.StatusCode))
		}
		c.JSON(502, gin.H{"id": snap.RequestID, "request_id": snap.RequestID, "status": "unknown", "error": gin.H{"code": "h3_submission_unknown", "message": "Continue querying the original request; do not resubmit"}})
		if a.IsMetasoH3Account() {
			return nil, fmt.Errorf("Metaso HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("CompShare HTTP %d", resp.StatusCode)
	}
	if !gjson.ValidBytes(raw) {
		s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, raw, "invalid_json")
		if isStatusQuery {
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, "invalid_json", errors.New("invalid CompShare response"))
		}
		return nil, errors.New("invalid CompShare response")
	}
	// HTTP 2xx 但正文是业务错误：提交时判定为明确没建单（需要「错误码非零且没有任何任务号」同时成立）；
	// 查询时只留证据，绝不据此判任务失败或退款。重放校验（Verify）里结果仍按不明处理。
	if biz := h3ParseBusinessError(a, resp.StatusCode, raw); biz != nil {
		if endpoint == GrokMediaEndpointVideosGenerations && !snap.Verify {
			if lease.ID != "" {
				s.releaseMetasoMedia(ctx, lease)
			}
			return nil, s.rejectH3BusinessError(ctx, c, a, snap, resp, raw, biz)
		}
		s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, raw, "business_error_outcome_unknown")
		if isStatusQuery {
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, "business_error_outcome_unknown", errors.New("H3 upstream returned a business error; task state is unchanged"))
		}
		return nil, errors.New("H3 upstream returned a business error; task state is unchanged")
	}
	taskID := gjson.GetBytes(raw, "task.id").String()
	if taskID == "" {
		taskID = gjson.GetBytes(raw, "task_id").String()
	}
	if !arkVideoTaskID.MatchString(taskID) || (endpoint != GrokMediaEndpointVideosGenerations && taskID != snap.TaskID) {
		s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, raw, "task_receipt_mismatch")
		if isStatusQuery {
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, "task_receipt_mismatch", errors.New("CompShare task receipt mismatch"))
		}
		return nil, errors.New("CompShare task receipt mismatch")
	}
	if endpoint == GrokMediaEndpointVideosGenerations {
		if lease.ID != "" {
			if err := s.trackMetasoMedia(ctx, &MetasoMediaTask{Key: "video:" + snap.RequestID,
				TaskID: taskID, AccountID: a.ID, UserID: snap.UserID, APIKeyID: snap.APIKeyID,
				GroupID: snap.GroupID, Lease: lease, CreatedAt: time.Now(), Video: true}); err != nil {
				return nil, err
			}
		}
		if err := repo.BindCompShareH3(ctx, snap.RequestID, taskID); err != nil {
			return nil, err
		}
		snap.TaskID = taskID
	}
	status := h3NormalizeStatus(a, gjson.GetBytes(raw, "task.status").String())
	if status == "" {
		status = "queued"
	}
	if status == "succeeded" {
		if _, err := h3ContentURL(a, raw); err != nil {
			s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, raw, "unsupported_content_url")
			if isStatusQuery {
				return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, "unsupported_content_url", err)
			}
			return nil, err
		}
	}
	resolution := gjson.GetBytes(raw, "task.resolution").String()
	outputSeconds := gjson.GetBytes(raw, "task.usage.output_seconds")
	seconds := outputSeconds.Float()
	if status == "succeeded" && outputSeconds.Type != gjson.Number {
		s.recordH3UpstreamEvidence(c, a, snap, endpoint, resp.StatusCode, resp.Header, raw, "missing_output_seconds")
		if isStatusQuery {
			return nil, s.answerH3QueryUnresolved(c, a, snap, requestedID, "missing_output_seconds", errors.New("H3 terminal usage requires a numeric output_seconds receipt"))
		}
		return nil, errors.New("H3 terminal usage requires a numeric output_seconds receipt")
	}
	switch status {
	case "succeeded", "failed", "cancelled", "blocked":
		if err := s.settleCompShareH3(ctx, snap, status, resolution, seconds); err != nil {
			return nil, err
		}
	}
	task := map[string]any{"id": taskID, "status": status, "resolution": resolution, "usage": map[string]any{"output_seconds": seconds}}
	data := map[string]any{"id": taskID, "request_id": taskID, "status": status, "task": task}
	if status == "failed" || status == "blocked" || status == "cancelled" {
		data["error"] = map[string]string{"code": "h3_task_failed", "message": "H3 task did not complete; reserved credits were released"}
	}
	if status == "blocked" {
		data["status"] = "failed"
	}
	data["billing_mode"] = snap.BillingMode()
	if status == "succeeded" {
		proxyURL := grokMediaContentProxyURL(c, taskID)
		data["url"] = proxyURL
		data["video"] = map[string]any{"url": proxyURL, "duration": seconds}
		data["resolution"] = strings.ToLower(resolution)
		if task, ok := data["task"].(map[string]any); ok {
			task["content"] = map[string]any{"url": proxyURL}
		}
	}
	out, _ := json.Marshal(data)
	writeGrokMediaResponse(c, resp, out, s.responseHeaderFilter)
	return &OpenAIForwardResult{RequestID: snap.RequestID, ResponseID: taskID, Model: snap.PublicModel(), UpstreamModel: CompShareH3Model, CompShareH3: snap, Duration: time.Since(start)}, nil
}
