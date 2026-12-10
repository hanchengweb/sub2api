package service

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// H3 线路：同一个 MiniMax-H3 视频模型在两家上游各开一个对外名字。
//
//	MiniMax-H3            旧名，行为不变：按账号 priority 顺序用，明确没建单才换另一家。
//	MiniMax-H3-CompShare  只走优云（CompShare）账号。
//	MiniMax-H3-Metaso     只走秘塔（Metaso）账号。
//
// 线路名只在网关入口和回执里出现：发给两家上游的请求体、价格快照、结算金额与旧名完全相同
// （规范名 MiniMax-H3）。选了某条线路，就只会落到这家上游的账号，不会悄悄换到另一家。
const (
	H3LineCompShareModel = "MiniMax-H3-CompShare"
	H3LineMetasoModel    = "MiniMax-H3-Metaso"

	// 选中的线路没有可用账号（停接、被暂停、没配）时的错误码与文案；此时没有预留，没扣积分。
	H3LineUnavailableCode    = "h3_line_unavailable"
	H3LineUnavailableMessage = "这条线路暂时不可用，未扣积分，请稍后再试，或改选另一条线路。"
)

// 线路请求选中的账号不属于这条线路（上游不对，或账号映射里没有该线路名，即已停接）。
var ErrH3LineUnavailable = errors.New("H3 line is not served by this account")

// H3LineVendor 返回线路名固定的上游；旧名与其他模型名返回空串。线路名按字面精确匹配。
func H3LineVendor(model string) string {
	switch strings.TrimSpace(model) {
	case H3LineCompShareModel:
		return h3VendorCompShare
	case H3LineMetasoModel:
		return h3VendorMetaso
	}
	return ""
}

func IsH3LineModel(model string) bool { return H3LineVendor(model) != "" }

// H3LineModels 返回全部线路名，顺序固定。
func H3LineModels() []string { return []string{H3LineCompShareModel, H3LineMetasoModel} }

// ExpandH3LineModels 把分组模型列表里的 MiniMax-H3 展开成「旧名 + 两条线路」：
// 分组（连同它的组织、密钥）授权了 MiniMax-H3，就等于授权了它的两条线路，后台不用再逐个加名字。
// 不含 MiniMax-H3 的列表原样返回；列表里自己写了线路名的，按写的顺序保留，不重复。
func ExpandH3LineModels(models []string) []string {
	has := false
	for _, m := range models {
		if strings.TrimSpace(m) == CompShareH3Model {
			has = true
			break
		}
	}
	if !has {
		return models
	}
	seen := make(map[string]struct{}, len(models)+2)
	out := make([]string, 0, len(models)+2)
	add := func(m string) {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	for _, m := range models {
		add(m)
		if strings.TrimSpace(m) == CompShareH3Model {
			for _, line := range H3LineModels() {
				add(line)
			}
		}
	}
	return out
}

// H3LineOfBody 取请求体里的线路名；旧名或非 H3 返回空串。
func H3LineOfBody(body []byte) string {
	model := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if IsH3LineModel(model) {
		return model
	}
	return ""
}

// PublicModel 是用户请求时用的模型名：线路回执是线路名，旧回执（没有该字段）是规范名。
func (s *CompShareH3Snapshot) PublicModel() string {
	if s != nil && s.Line != "" {
		return s.Line
	}
	return CompShareH3Model
}

// h3PayloadHash 是回执重放核对用的载荷哈希。旧名的计算与此前逐字节相同；
// 线路请求把线路名并进去，同一个幂等键换线路重放会得到「载荷冲突」，不会静默落到另一条线路。
func h3PayloadHash(canonical []byte, line string) string {
	if line == "" {
		return HashUsageRequestPayload(canonical)
	}
	withLine, err := sjson.SetBytes(canonical, "h3_line", line)
	if err != nil {
		return HashUsageRequestPayload(append(append([]byte(nil), canonical...), []byte("|"+line)...))
	}
	return HashUsageRequestPayload(withLine)
}

// H3LineRequestError 是线路请求在提交前就被拒绝的原因：规格不被这条线路支持。
// 此时没有预留，没扣积分；文案是给用户看的。
type H3LineRequestError struct {
	Line    string
	Message string
}

func (e *H3LineRequestError) Error() string { return e.Message }

// ValidateH3LineRequest 在选账号与预留之前核对线路请求的规格。
// 旧名与非 H3 模型返回 (空串, nil)，流程完全不变。
func ValidateH3LineRequest(body []byte) (string, error) {
	line := H3LineOfBody(body)
	if line == "" {
		return "", nil
	}
	canonical, err := NormalizeCompShareH3Request(body)
	if err != nil {
		return line, &H3LineRequestError{Line: line, Message: h3LineLabel(line) + "不接受这个请求：" + err.Error() + "。未扣积分。"}
	}
	if line == H3LineMetasoModel {
		if reason := metasoH3Violation(canonical); reason != "" {
			return line, &H3LineRequestError{Line: line, Message: metasoH3LineMessage(reason)}
		}
	}
	return line, nil
}

func h3LineLabel(line string) string {
	if line == H3LineMetasoModel {
		return "秘塔线路"
	}
	return "优云线路"
}

// metasoH3LineMessage 给秘塔线路的规格拒绝写一句人话，并点明限制。
func metasoH3LineMessage(reason string) string {
	switch reason {
	case h3ViolationResolution:
		return "秘塔线路不支持这个清晰度，可选 480P、768P、1080P、2K（4K 请改选优云线路）。未扣积分。"
	case h3ViolationDuration:
		return "秘塔线路的视频时长为 4 到 15 秒，超过 15 秒请缩短时长，或改选优云线路（最长 30 秒）。未扣积分。"
	case h3ViolationAudio:
		return "秘塔线路不支持参考音频，请去掉音频，或改选优云线路。未扣积分。"
	case h3ViolationImages:
		return "秘塔线路最多 5 张参考图，其中首帧、尾帧各最多 1 张。未扣积分。"
	case h3ViolationAdaptive:
		return "秘塔线路在只有文字、没有参考图时不支持自适应画幅，请指定画幅，或提供参考图。未扣积分。"
	}
	return "秘塔线路不支持这个请求。未扣积分。"
}

// adjustForLine 把上游拒绝转成线路请求该看到的样子：
// 「线路不可用」一类（上游余额、凭据、限流、5xx、连不上）统一成同一句话；
// 内容审核与参数类保留各自的意思，但去掉厂商名与英文。回执已整笔释放，净结果都是未扣积分。
func (e *H3SubmissionFailoverError) adjustForLine(line string) {
	if e == nil || line == "" {
		return
	}
	switch e.Status {
	case http.StatusBadRequest:
		e.Code, e.Message = "h3_request_rejected", h3MsgParams
	case http.StatusUnprocessableEntity:
		e.Code, e.Message = "h3_content_rejected", h3MsgContent
	case http.StatusTooManyRequests:
		e.Code, e.Message = H3LineUnavailableCode, H3LineUnavailableMessage
	default:
		e.Status, e.Code, e.Message = http.StatusServiceUnavailable, H3LineUnavailableCode, H3LineUnavailableMessage
	}
}

// H3AccountServesLine 判断账号能不能服务这条线路：上游是这家，并且账号映射里有这个线路名。
// 映射里没有线路名就是停接（把映射换成占位名即可，不需要别的开关）。
func H3AccountServesLine(a *Account, line string) bool {
	if a == nil || !a.IsH3VideoAccount() {
		return false
	}
	return h3Vendor(a) == H3LineVendor(line) && a.IsModelSupported(line)
}

// H3LineCandidates 只在线路范围内决定：还有几个账号可用，以及按严格优先级应暂时排除的低优先级账号。
// 另一家的账号、映射里没有线路名的账号永远在 excluded 里，线路请求不会选到它们。
func (s *OpenAIGatewayService) H3LineCandidates(ctx context.Context, groupID *int64, failed map[int64]struct{}, line string) (excluded map[int64]struct{}, lower map[int64]struct{}, available int) {
	excluded = map[int64]struct{}{}
	lower = map[int64]struct{}{}
	if s == nil || line == "" {
		return excluded, lower, 0
	}
	accounts, err := s.listSchedulableAccounts(ctx, groupID, PlatformGrok)
	if err != nil {
		return excluded, lower, 0
	}
	best, found := 0, false
	for i := range accounts {
		a := &accounts[i]
		if !a.IsH3VideoAccount() {
			continue
		}
		if !H3AccountServesLine(a, line) {
			excluded[a.ID] = struct{}{}
			continue
		}
		if _, skip := failed[a.ID]; skip {
			continue
		}
		available++
		if !found || a.Priority < best {
			best, found = a.Priority, true
		}
	}
	for i := range accounts {
		a := &accounts[i]
		if H3AccountServesLine(a, line) && found && a.Priority > best {
			lower[a.ID] = struct{}{}
		}
	}
	return excluded, lower, available
}
