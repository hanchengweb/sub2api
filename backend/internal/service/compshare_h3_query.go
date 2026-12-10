package service

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// H3 任务一旦有了任务号，状态查询与下载遇到上游的短暂故障（挂起、断线、5xx、2xx 里的业务错误码、
// 读不懂的正文）时，既不是任务失败也不是结算依据：
//   - 状态查询在 h3StatusQueryTimeout 内主动结束上游调用，回 200 + running，编号与请求一致；
//   - 从提交起算超过 h3PendingReviewAfter 仍没拿到可信结果，回 200 + unknown + 明确的待核说明，
//     积分保持冻结、不自动退，上游恢复后再查照常出片并结算一次；
//   - 下载接口同样把这类故障回成可重试的 503，不落终态。
//
// 没有任务号的行（提交结果不明）走原来的拦重提分支，不经过这里。
var (
	// h3StatusQueryTimeout 是已绑定任务号的单次上游查询的最长耗时。客户端每次查询自己有约 15 秒的超时，
	// 网关必须先于它结束，客户端才会拿到「处理中」而不是超时。
	h3StatusQueryTimeout = 8 * time.Second
	// h3PendingReviewAfter 是从提交起算、上游仍查不到结果就转人工核对的时限。
	h3PendingReviewAfter = 30 * time.Minute
)

// ErrH3QueryUnresolved 表示这次上游查询没有拿到可信结果，响应已经写好（处理中或待核），任务状态没有任何改动。
// handler 把它当作一次失败的上游调用记账（调度分、日志），但不会再覆盖已写出的响应。
var ErrH3QueryUnresolved = errors.New("H3 query unresolved; task state is unchanged")

// h3QueryFailureReason 把传输层错误区分成「超时」与「断线/其他」，只用于证据与日志。
func h3QueryFailureReason(err error, deadline context.Context) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), deadline != nil && errors.Is(deadline.Err(), context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return "query_timeout"
	default:
		return "transport_error"
	}
}

// h3TransientHTTPStatus：这些 HTTP 状态说明上游暂时不可用或在限流，不是任务本身的结论。
func h3TransientHTTPStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// h3SnapshotFromContext 取 handler 放进请求上下文的回执快照，没有就返回 nil。
func h3SnapshotFromContext(c *gin.Context) *CompShareH3Snapshot {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(CompShareH3ContextKey)
	if !ok {
		return nil
	}
	snap, _ := raw.(*CompShareH3Snapshot)
	return snap
}

// h3QueryPendingReview 判断这笔任务是否已超过人工核对时限；不知道提交时间（零值）时一律按未超时处理。
func h3QueryPendingReview(snap *CompShareH3Snapshot) (bool, time.Duration) {
	if snap == nil || snap.CreatedAt.IsZero() {
		return false, 0
	}
	age := time.Since(snap.CreatedAt)
	return age > h3PendingReviewAfter, age
}

// answerH3QueryUnresolved 写出「处理中」或「待核」响应，并返回 ErrH3QueryUnresolved。
// 不写结算、不改预留、不退款；requestedID 是客户端查询用的那个编号，原样回到 id 与 request_id。
func (s *OpenAIGatewayService) answerH3QueryUnresolved(c *gin.Context, a *Account, snap *CompShareH3Snapshot, requestedID, reason string, cause error) error {
	if c.Writer.Written() {
		// 响应已经写出（别处先写了）：不再追加第二段 JSON，只把失败交回调用方记账。
		return errors.Join(ErrH3QueryUnresolved, cause)
	}
	pending, age := h3QueryPendingReview(snap)
	body := gin.H{
		"id":           requestedID,
		"request_id":   requestedID,
		"task_id":      snap.TaskID,
		"billing_mode": snap.BillingMode(),
	}
	if pending {
		body["status"] = "unknown"
		body["pending_review"] = true
		body["error"] = gin.H{
			"code":    "h3_pending_review",
			"message": "任务编号已保留，上游暂时无法返回结果，已转人工核对；请勿重复提交。上游恢复后会照常出片，积分不会因超时自动退回。",
		}
		var accountID int64
		if a != nil {
			accountID = a.ID
		}
		// 可检索的固定事件名：运维按它列出待核任务；任务号和请求号都在里面，方便人工去上游核对。
		slog.Warn("h3.pending_review",
			"vendor", h3Vendor(a), "account_id", accountID,
			"gateway_request_id", snap.RequestID, "task_id", snap.TaskID,
			"age_seconds", int64(age/time.Second), "reason", reason)
	} else {
		body["status"] = "running"
		body["task"] = gin.H{"id": snap.TaskID, "status": "running", "resolution": snap.Resolution}
	}
	c.JSON(http.StatusOK, body)
	if cause == nil {
		return ErrH3QueryUnresolved
	}
	return errors.Join(ErrH3QueryUnresolved, cause)
}

// answerH3ContentUnavailable 把下载前的状态核对遇到的短暂故障回成可重试的 503，不落终态、不结算。
func answerH3ContentUnavailable(c *gin.Context, cause error) error {
	if c.Writer.Written() {
		return errors.Join(ErrH3QueryUnresolved, cause)
	}
	c.Header("Retry-After", "5")
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
		"type":    "video_status_temporarily_unavailable",
		"message": "Video is temporarily unavailable; retry the download of the original task",
	}})
	if cause == nil {
		return ErrH3QueryUnresolved
	}
	return errors.Join(ErrH3QueryUnresolved, cause)
}
