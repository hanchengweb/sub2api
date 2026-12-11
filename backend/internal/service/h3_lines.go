package service

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// H3 线路：同一个 MiniMax-H3 视频模型在两家上游各有一个内部线路名。用户只会看到 MiniMax-H3。
//
//	MiniMax-H3            用户可见的名字；运营配置为「自动」时按账号 priority 顺序用，明确没建单才换另一家。
//	MiniMax-H3-CompShare  内部线路名：只走优云（CompShare）账号。
//	MiniMax-H3-Metaso     内部线路名：只走秘塔（Metaso）账号。
//
// 走哪条线路由运营在 CRM 配置（settings 的 h3_line_policy，见 h3_line_policy.go），不由请求里的名字决定：
// 请求体里三个名字中的任何一个到达网关，都会在入口被改写成运营当前的线路（已装的旧版桌面端可能直接提交线路名）。
// 线路名只在网关内部和回执里出现：发给两家上游的请求体、价格快照、结算金额与旧名完全相同（规范名 MiniMax-H3）。
// 选了某条线路，就只会落到这家上游的账号，不会悄悄换到另一家。线路名只对管理员可见。
const (
	H3LineCompShareModel = "MiniMax-H3-CompShare"
	H3LineMetasoModel    = "MiniMax-H3-Metaso"

	// 选中的线路没有可用账号（停接、被暂停、没配）时的错误码与文案；此时没有预留，没扣积分。
	// 文案不含线路名与厂商名；错误码保持不变，已装的客户端可能按码处理。
	H3LineUnavailableCode    = "h3_line_unavailable"
	H3LineUnavailableMessage = "视频生成暂时不可用，未扣积分，请稍后再试。"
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

// PublicModel 是用户可见的模型名，恒为 MiniMax-H3：线路由运营在 CRM 配置，不是用户的选择，也不该出现在用量里。
// 实际服务的线路记在回执的 Line 字段，管理员通过用量的映射链看到（见 handler/compshare_h3.go）。
//
// 调用方（逐个核对过）：用量记录的 Model（handler/compshare_h3.go）、结算时的用量记录（compshare_h3.go）、
// 回执的请求体摘要里的模型（repository/compshare_h3_repo.go:31，仓库侧读取时同时认旧回执里存的线路名）。
func (s *CompShareH3Snapshot) PublicModel() string { return CompShareH3Model }

// PublicH3ModelName 把 H3 线路名换成用户可见的 MiniMax-H3，其他模型名原样返回。
// 线路名只在上线前的用量记录里作为模型名出现过；用户侧的用量展示统一走它。
func PublicH3ModelName(model string) string {
	if IsH3LineModel(model) {
		return CompShareH3Model
	}
	return model
}

// ActualLineModel 是这笔回执实际走的线路名（MiniMax-H3-CompShare / -Metaso），只给管理员面使用。
// 旧名路径（自动）没有 Line，按提交的上游反推。
func (s *CompShareH3Snapshot) ActualLineModel() string {
	if s == nil {
		return ""
	}
	if s.Line != "" {
		return s.Line
	}
	if s.Vendor == h3VendorMetaso {
		return H3LineMetasoModel
	}
	return H3LineCompShareModel
}

// h3PayloadHash 是回执重放核对用的载荷哈希，与线路无关：线路是运营当前的配置，用户重试同一个幂等键时
// 运营可能刚好切了线，哈希里带线路就会把一次正常重试当成「载荷冲突」。它与改动前旧名的哈希逐字节相同。
func h3PayloadHash(canonical []byte) string { return HashUsageRequestPayload(canonical) }

// h3PayloadHashes 返回重放核对接受的全部哈希：新格式，加上改动前线路请求写进回执的两种带线路名的格式。
// 这样上线前已经产生的线路回执，切线之后重试仍能识别为重放。第一个是新回执使用的哈希。
func h3PayloadHashes(canonical []byte) []string {
	hashes := []string{h3PayloadHash(canonical)}
	for _, line := range H3LineModels() {
		withLine, err := sjson.SetBytes(canonical, "h3_line", line)
		if err != nil {
			withLine = append(append([]byte(nil), canonical...), []byte("|"+line)...)
		}
		hashes = append(hashes, HashUsageRequestPayload(withLine))
	}
	return hashes
}

// h3HashAccepted 判断回执里存的哈希是否在接受集合里。
func h3HashAccepted(stored string, accepted []string) bool {
	for _, hash := range accepted {
		if stored == hash {
			return true
		}
	}
	return false
}

// H3BodyForLine 把请求体里的模型名改写成目标线路名（line 为空串表示旧名 MiniMax-H3），其余字节不动。
// 只在网关入口调用一次；之后的规范化、回执、发给上游的请求体都以规范名 MiniMax-H3 为准。
func H3BodyForLine(body []byte, line string) []byte {
	target := line
	if target == "" {
		target = CompShareH3Model
	}
	if gjson.GetBytes(body, "model").String() == target {
		return body
	}
	rewritten, err := sjson.SetBytes(body, "model", target)
	if err != nil {
		return body
	}
	return rewritten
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
