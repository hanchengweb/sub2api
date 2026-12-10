package service

// H3 账号被临时下线时写进 TempUnschedulableReason 的原因。
// 余额不足沿用既有的 "grok payment required"（秘塔 402 与 CompShare 积分不足语义相同）。
const (
	h3ParkReasonPayment   = "grok payment required"
	h3ParkReasonSpaceFull = "grok h3 storage full"
	h3ParkReasonAccount   = "grok h3 account restricted"
)

// 这些原因下线的 H3 账号只是不再接新单：对方仍然可达、凭据有效，
// 已有任务的状态查询、结算恢复和结果下载必须继续走原账号，否则已付费的任务会查不到。
// 凭据失效（401）、访问被拒（403）不在此列：上游本身也读不了。
func h3ParkReasonAllowsReads(reason string) bool {
	switch reason {
	case h3ParkReasonPayment, h3ParkReasonSpaceFull, h3ParkReasonAccount:
		return true
	}
	return false
}
