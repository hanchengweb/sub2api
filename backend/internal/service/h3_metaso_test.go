//go:build unit

package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func metasoH3TestAccount() *Account {
	a := compShareH3TestAccount()
	a.ID = 27
	a.Credentials["base_url"] = metasoH3BaseURL
	return a
}

func TestMetasoH3AccountIdentityIsExact(t *testing.T) {
	require.True(t, metasoH3TestAccount().IsMetasoH3Account())
	require.True(t, metasoH3TestAccount().IsH3VideoAccount())
	require.False(t, metasoH3TestAccount().IsCompShareH3Account())
	require.True(t, metasoH3TestAccount().SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityCompShareH3))
	require.True(t, compShareH3TestAccount().IsH3VideoAccount())
	require.False(t, compShareH3TestAccount().IsMetasoH3Account())
	a := metasoH3TestAccount()
	for _, base := range []string{"http://metaso.cn", "https://metaso.cn.evil.invalid", "https://user@metaso.cn", "https://metaso.cn:8443", "https://metaso.cn/api", "https://metaso.cn?x=1", "https://www.metaso.cn"} {
		a.Credentials["base_url"] = base
		require.False(t, a.IsMetasoH3Account(), base)
		require.False(t, a.IsH3VideoAccount(), base)
	}
}

func TestMetasoH3URLsAndContentLinkValidation(t *testing.T) {
	a := metasoH3TestAccount()
	create, err := buildCompShareH3URL(a, nil, GrokMediaEndpointVideosGenerations, "")
	require.NoError(t, err)
	require.Equal(t, "https://metaso.cn/api/minimax/v2/video_generation", create)
	query, err := buildCompShareH3URL(a, nil, GrokMediaEndpointVideoStatus, "task_1-a")
	require.NoError(t, err)
	require.Equal(t, "https://metaso.cn/api/minimax/v2/query/video_generation/task_1-a", query)
	_, err = buildCompShareH3URL(a, nil, GrokMediaEndpointVideoStatus, "../x")
	require.Error(t, err)
	// CompShare 地址保持原样。
	create, err = buildCompShareH3URL(compShareH3TestAccount(), nil, GrokMediaEndpointVideosGenerations, "")
	require.NoError(t, err)
	require.Equal(t, "https://cp.compshare.cn/minimax/v2/video_generation", create)

	ready := func(url string) []byte {
		return []byte(`{"task":{"status":"succeeded","content":{"url":"` + url + `"}}}`)
	}
	// 真实秘塔返回的结果链接在 files.metaso.cn 上（2026-12-09 冒烟观察），API 主机上的同形链接也接受。
	for _, good := range []string{
		"https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=1&signature=s",
		"https://metaso.cn/api/minimax/v2/video_generation/t1/content?expires=1&signature=s",
	} {
		got, err := h3ContentURL(a, ready(good))
		require.NoError(t, err)
		require.Equal(t, good, got)
	}
	good := "https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=1&signature=s"
	for _, bad := range []string{
		"http://metaso.cn/api/minimax/v2/video_generation/t1/content",
		"https://metaso.cn.evil.invalid/api/minimax/v2/video_generation/t1/content",
		"https://evil.metaso.cn.example.invalid/api/minimax/v2/video_generation/t1/content",
		"https://other.metaso.cn/api/minimax/v2/video_generation/t1/content",
		"https://cdn-files.compshare.cn/x.mp4",
		"https://metaso.cn/other/path",
		"https://user@metaso.cn/api/minimax/v2/video_generation/t1/content",
		"https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=1",
		"https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=abc&signature=s",
		"https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=0&signature=s",
		"https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=1&signature=s&signature=x",
		"https://files.metaso.cn/api/minimax/v2/video_generation/t1/content?expires=1&signature=s#other",
	} {
		_, err = h3ContentURL(a, ready(bad))
		require.Error(t, err, bad)
	}
	// 各家只认自己的结果域名。
	_, err = h3ContentURL(compShareH3TestAccount(), ready(good))
	require.Error(t, err)
	_, err = h3ContentURL(a, []byte(`{"task":{"status":"running"}}`))
	require.Error(t, err)
}

func TestMetasoH3RequestTranslation(t *testing.T) {
	canonical, err := NormalizeCompShareH3Request([]byte(`{"model":"MiniMax-H3","prompt":"waves","resolution":"1080p","duration":6,"ratio":"9:16","image":"https://img.example.invalid/a.png","mute_audio":true,"watermark":true}`))
	require.NoError(t, err)
	body, err := buildMetasoH3Body(canonical)
	require.NoError(t, err)
	require.Equal(t, "1080p", gjson.GetBytes(body, "resolution").String())
	require.Equal(t, int64(6), gjson.GetBytes(body, "duration").Int())
	require.Equal(t, "9:16", gjson.GetBytes(body, "ratio").String())
	require.Equal(t, "MiniMax-H3", gjson.GetBytes(body, "model").String())
	require.False(t, gjson.GetBytes(body, "generate_audio").Bool())
	require.True(t, gjson.GetBytes(body, "aigc_watermark").Bool())
	for _, key := range []string{"fast_mode", "context_ir_enabled", "generate_tail_frame"} {
		require.True(t, gjson.GetBytes(body, key).Exists(), key+" must be explicit so the vendor console cannot add a charge")
		require.False(t, gjson.GetBytes(body, key).Bool(), key)
	}
	require.False(t, gjson.GetBytes(body, "use_context_ir").Exists(), "CompShare-only field must not leak to Metaso")
	require.Equal(t, "first_frame", gjson.GetBytes(body, "content.1.role").String())

	for res, want := range map[string]string{"480p": "480p", "768p": "768P", "1080p": "1080p", "2k": "2K"} {
		c, err := NormalizeCompShareH3Request([]byte(`{"model":"MiniMax-H3","prompt":"x","resolution":"` + res + `"}`))
		require.NoError(t, err)
		b, err := buildMetasoH3Body(c)
		require.NoError(t, err, res)
		require.Equal(t, want, gjson.GetBytes(b, "resolution").String(), res)
	}
}

func TestMetasoH3EligibilityOnlyAcceptsWhatItsPriceTableCovers(t *testing.T) {
	norm := func(body string) []byte {
		c, err := NormalizeCompShareH3Request([]byte(body))
		require.NoError(t, err)
		return c
	}
	require.NoError(t, metasoH3Eligible(norm(`{"model":"MiniMax-H3","prompt":"x","duration":15}`)))
	require.NoError(t, metasoH3Eligible(norm(`{"model":"MiniMax-H3","prompt":"x","ratio":"adaptive","image":"https://i.example.invalid/a.png"}`)))
	for name, body := range map[string]string{
		"4k":               `{"model":"MiniMax-H3","prompt":"x","resolution":"4k"}`,
		"16 seconds":       `{"model":"MiniMax-H3","prompt":"x","duration":16}`,
		"text adaptive":    `{"model":"MiniMax-H3","prompt":"x","ratio":"adaptive"}`,
		"reference audio":  `{"model":"MiniMax-H3","content":[{"type":"text","text":"x"},{"type":"audio_url","audio_url":{"url":"https://a.example.invalid/a.mp3"},"role":"reference_audio"}]}`,
		"six images":       `{"model":"MiniMax-H3","prompt":"x","reference_images":["https://i.example.invalid/1.png","https://i.example.invalid/2.png","https://i.example.invalid/3.png","https://i.example.invalid/4.png","https://i.example.invalid/5.png","https://i.example.invalid/6.png"]}`,
		"two first frames": `{"model":"MiniMax-H3","content":[{"type":"text","text":"x"},{"type":"image_url","image_url":{"url":"https://i.example.invalid/1.png"},"role":"first_frame"},{"type":"image_url","image_url":{"url":"https://i.example.invalid/2.png"},"role":"first_frame"}]}`,
	} {
		err := metasoH3Eligible(norm(body))
		require.ErrorIs(t, err, ErrH3VendorIneligible, name)
	}
}

func TestH3SubmissionClassificationStopsQuotaAndUnknownOutcomes(t *testing.T) {
	metaso, compshare := metasoH3TestAccount(), compShareH3TestAccount()
	for status, want := range map[int]h3SubmissionOutcome{400: h3SubmissionFailover, 401: h3SubmissionFailover, 402: h3SubmissionReject, 403: h3SubmissionFailover, 429: h3SubmissionReject, 422: h3SubmissionReject, 404: h3SubmissionUnknown, 409: h3SubmissionUnknown, 500: h3SubmissionUnknown, 503: h3SubmissionUnknown, 302: h3SubmissionUnknown} {
		require.Equal(t, want, h3ClassifySubmission(metaso, status), "metaso %d", status)
	}
	for status, want := range map[int]h3SubmissionOutcome{400: h3SubmissionReject, 422: h3SubmissionReject, 401: h3SubmissionFailover, 403: h3SubmissionFailover, 429: h3SubmissionReject, 402: h3SubmissionReject, 500: h3SubmissionUnknown, 502: h3SubmissionUnknown, 504: h3SubmissionUnknown, 302: h3SubmissionUnknown} {
		require.Equal(t, want, h3ClassifySubmission(compshare, status), "compshare %d", status)
	}
	// 优云的拒绝保留原来的 HTTP 状态；错误码与文案不再带上游名字，也不再是英文。
	status, code, message := h3SubmissionRejection(compshare, 429)
	require.Equal(t, 429, status)
	require.Equal(t, "h3_upstream_busy", code)
	require.Equal(t, h3MsgBusy, message)
	for _, word := range []string{"CompShare", "Metaso", "优云", "秘塔"} {
		require.NotContains(t, message, word)
		require.NotContains(t, code, word)
	}
	status, code, message = h3SubmissionRejection(metaso, 402)
	require.Equal(t, 503, status)
	require.Equal(t, "h3_upstream_unavailable", code)
	require.NotContains(t, message, "402")
}

func TestH3PreSendTransportErrorsAreOnlyConnectionSetupFailures(t *testing.T) {
	require.True(t, isH3PreSendTransportError(&net.OpError{Op: "dial", Err: errors.New("refused")}))
	require.True(t, isH3PreSendTransportError(&net.OpError{Op: "proxyconnect", Err: errors.New("refused")}))
	require.True(t, isH3PreSendTransportError(&net.DNSError{Err: "no such host", Name: "metaso.cn"}))
	require.True(t, isH3PreSendTransportError(errors.Join(errors.New("wrapped"), &net.OpError{Op: "dial", Err: errors.New("x")})))
	require.False(t, isH3PreSendTransportError(&net.OpError{Op: "read", Err: errors.New("timeout")}))
	require.False(t, isH3PreSendTransportError(&net.OpError{Op: "write", Err: errors.New("reset")}))
	require.False(t, isH3PreSendTransportError(errors.New("context deadline exceeded")))
}

func TestH3AttemptRequestIDsKeepOriginalChainAndStayDistinct(t *testing.T) {
	first := h3AttemptRequestID(3, 4, "idem", 0)
	require.Contains(t, first, "csh3-")
	require.Len(t, first, len("csh3-")+56)
	require.NotEqual(t, first, h3AttemptRequestID(3, 4, "idem", 1))
	require.NotEqual(t, h3AttemptRequestID(3, 4, "idem", 1), h3AttemptRequestID(3, 4, "idem", 2))
	require.NotEqual(t, first, h3AttemptRequestID(3, 5, "idem", 0))
	// 第 0 次必须与历史哈希一致，保证存量回执在升级后仍能按幂等键找到。
	digest := sha256.Sum256([]byte("3:4:idem"))
	require.Equal(t, "csh3-"+hex.EncodeToString(digest[:])[:56], first)
}

func TestH3SettlementIsIdenticalForBothVendorsAndFailoverReleasesEverything(t *testing.T) {
	build := func(vendor string) *CompShareH3Snapshot {
		snap := compShareH3TestSnapshot()
		snap.Resolution, snap.Duration, snap.Vendor = "768p", 4, vendor
		snap.Prices = map[string]float64{"480p": 5.9, "768p": 11.79, "1080p": 22.4, "2k": 23.58, "4k": 25.93}
		snap.Multiplier, snap.BaseCost = 1, 11.79*4
		snap.Credits = snap.BaseCost
		return snap
	}
	compshare, metaso := build(""), build(h3VendorMetaso)
	for _, seconds := range []float64{4, 3, 1} {
		a, err := CompShareH3SettlementAmount(compshare, "succeeded", "768P", seconds)
		require.NoError(t, err)
		b, err := CompShareH3SettlementAmount(metaso, "succeeded", "768P", seconds)
		require.NoError(t, err)
		require.Equal(t, a, b)
	}
	for _, status := range []string{"failed", "cancelled", "blocked", "submission_rejected", h3SubmissionFailoverStatus} {
		amount, err := CompShareH3SettlementAmount(metaso, status, "", 0)
		require.NoError(t, err)
		require.Zero(t, amount, status)
	}
	require.True(t, metaso.Settled == false)
	metaso.Dispatched = true
	require.True(t, metaso.NeedsSubmissionVerification())
	require.False(t, compshare.NeedsSubmissionVerification(), "CompShare keeps its original unknown-receipt behavior")
	metaso.TaskID = "t"
	require.False(t, metaso.NeedsSubmissionVerification())
}
