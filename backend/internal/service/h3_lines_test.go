//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 旧名的规范化请求、载荷哈希、请求号链是线上现有回执重放的依据，必须逐字节不变。
// 下面的值是在加线路名之前，用 origin/main a27ca962e 的代码算出来的，不是新代码算的。
func TestH3LegacyNameCanonicalRequestHashAndRequestIDAreByteIdentical(t *testing.T) {
	for _, tc := range []struct {
		name, body, canonical, hash string
	}{
		{"text 768p", `{"model":"MiniMax-H3","prompt":"waves at dawn","resolution":"768p","duration":4,"ratio":"16:9"}`,
			`{"content":[{"text":"waves at dawn","type":"text"}],"duration":4,"model":"MiniMax-H3","ratio":"16:9","resolution":"768P","use_context_ir":false}`,
			"526a7c32eb2ccf9d7aefda5493c7fa401dc9854e7a7377f923f4405d1bbea905"},
		{"first frame image", `{"model":"MiniMax-H3","prompt":"waves","resolution":"480p","duration":5,"ratio":"adaptive","image":"https://files.example.invalid/ref.jpg"}`,
			`{"content":[{"text":"waves","type":"text"},{"image_url":{"url":"https://files.example.invalid/ref.jpg"},"role":"first_frame","type":"image_url"}],"duration":5,"model":"MiniMax-H3","ratio":"adaptive","resolution":"480P","use_context_ir":false}`,
			"779f207baa829f2fa02bfdf99afe2500b0f649e088bfb50d6347f78a2968dace"},
		{"4K muted", `{"model":"MiniMax-H3","prompt":"p","resolution":"4K","duration":30,"aspect_ratio":"9:16","mute_audio":true}`,
			`{"content":[{"text":"p","type":"text"}],"duration":30,"model":"MiniMax-H3","mute_audio":true,"ratio":"9:16","resolution":"4K","use_context_ir":false}`,
			"9408751d4a2ba4cd842570c7efc9112533c87d2894939f800664a6fb2097a9e9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canonical, err := NormalizeCompShareH3Request([]byte(tc.body))
			require.NoError(t, err)
			require.Equal(t, tc.canonical, string(canonical))
			require.Equal(t, tc.hash, HashUsageRequestPayload(canonical))
			require.Equal(t, tc.hash, h3PayloadHash(canonical, ""), "the legacy name hashes exactly as before")
			require.Equal(t, "", H3LineOfBody([]byte(tc.body)))
		})
	}
	require.Equal(t, "csh3-4dbb554339cf7b3e487022ccd76c42772ceca917cd9db2a49bba1d1c", h3AttemptRequestID(903, 905, "job-1", 0))
	require.Equal(t, "csh3-0efb26d8383be5ee3b2b5b872ec0914340d103b1308aadfc8ba119b2", h3AttemptRequestID(903, 905, "job-1", 2))

	// 旧名回执的快照 JSON 里没有 line 字段：库里存的内容与以前相同。
	raw, err := json.Marshal(compShareH3TestSnapshot())
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"line"`)
	require.Equal(t, CompShareH3Model, compShareH3TestSnapshot().PublicModel())
}

func TestH3LineNamesAreExactAndMapToTheirVendor(t *testing.T) {
	require.Equal(t, h3VendorCompShare, H3LineVendor("MiniMax-H3-CompShare"))
	require.Equal(t, h3VendorMetaso, H3LineVendor(" MiniMax-H3-Metaso "))
	for _, name := range []string{"MiniMax-H3", "minimax-h3-metaso", "MiniMax-H3-Lite", "MiniMax-H3-Metaso2", "", "grok-video-1.5"} {
		require.Empty(t, H3LineVendor(name), name)
		require.False(t, IsH3LineModel(name), name)
	}
	for _, name := range []string{"MiniMax-H3", "MiniMax-H3-CompShare", "MiniMax-H3-Metaso"} {
		require.True(t, IsCompShareH3Model(name), name)
	}
	require.False(t, IsCompShareH3Model("MiniMax-H3-Other"))
}

// 线路名只在入口出现：规范化后发给上游的请求与旧名逐字节相同；哈希里带线路名，所以换线路重放是冲突。
func TestH3LineNormalizesToTheCanonicalRequestButHashesDifferently(t *testing.T) {
	legacy := `{"model":"MiniMax-H3","prompt":"waves","resolution":"768p","duration":4,"ratio":"16:9"}`
	lineBody := func(line string) string {
		return `{"model":"` + line + `","prompt":"waves","resolution":"768p","duration":4,"ratio":"16:9"}`
	}
	base, err := NormalizeCompShareH3Request([]byte(legacy))
	require.NoError(t, err)
	hashes := map[string]string{"": h3PayloadHash(base, "")}
	for _, line := range H3LineModels() {
		got, err := NormalizeCompShareH3Request([]byte(lineBody(line)))
		require.NoError(t, err)
		require.Equal(t, string(base), string(got), line)
		require.Equal(t, line, H3LineOfBody([]byte(lineBody(line))))
		hashes[line] = h3PayloadHash(got, line)
	}
	require.Len(t, map[string]struct{}{hashes[""]: {}, hashes[H3LineCompShareModel]: {}, hashes[H3LineMetasoModel]: {}}, 3, "legacy, CompShare line and Metaso line never share a payload hash")
	_, err = NormalizeCompShareH3Request([]byte(lineBody("MiniMax-H3-Other")))
	require.Error(t, err)
}

func TestH3LineValidationRejectsOnlyWhatThatLineCannotDo(t *testing.T) {
	// 旧名与非 H3 模型：流程不变，这里什么都不拦（包括秘塔接不了的 4K）。
	for _, body := range []string{
		`{"model":"MiniMax-H3","prompt":"x","resolution":"4k","duration":30}`,
		`{"model":"grok-video-1.5","prompt":"x"}`,
	} {
		line, err := ValidateH3LineRequest([]byte(body))
		require.NoError(t, err)
		require.Empty(t, line)
	}
	for _, tc := range []struct {
		name, body, wantLine, wantText string
	}{
		{"CompShare 4K 30s ok", `{"model":"MiniMax-H3-CompShare","prompt":"x","resolution":"4k","duration":30}`, H3LineCompShareModel, ""},
		{"Metaso 2K 15s ok", `{"model":"MiniMax-H3-Metaso","prompt":"x","resolution":"2k","duration":15}`, H3LineMetasoModel, ""},
		{"Metaso 4K", `{"model":"MiniMax-H3-Metaso","prompt":"x","resolution":"4k","duration":4}`, H3LineMetasoModel, "不支持这个清晰度"},
		{"Metaso 16s", `{"model":"MiniMax-H3-Metaso","prompt":"x","duration":16}`, H3LineMetasoModel, "4 到 15 秒"},
		{"CompShare 31s", `{"model":"MiniMax-H3-CompShare","prompt":"x","duration":31}`, H3LineCompShareModel, "优云线路不接受"},
		{"CompShare unknown extra field", `{"model":"MiniMax-H3-CompShare","prompt":"x","skill_id":"s"}`, H3LineCompShareModel, "优云线路不接受"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line, err := ValidateH3LineRequest([]byte(tc.body))
			require.Equal(t, tc.wantLine, line)
			if tc.wantText == "" {
				require.NoError(t, err)
				return
			}
			var lineErr *H3LineRequestError
			require.ErrorAs(t, err, &lineErr)
			require.Contains(t, err.Error(), tc.wantText)
			require.Contains(t, err.Error(), "未扣积分")
		})
	}
}

// 一条线路的规格违规，原因字符串与旧名「秘塔接不了」的错误文案共用一份，旧名的错误文案不变。
func TestMetasoEligibilityKeepsTheLegacyErrorTexts(t *testing.T) {
	for body, want := range map[string]string{
		`{"model":"MiniMax-H3","prompt":"x","resolution":"4k"}`:  "resolution",
		`{"model":"MiniMax-H3","prompt":"x","duration":20}`:      "duration over 15s",
		`{"model":"MiniMax-H3","prompt":"x","ratio":"adaptive"}`: "adaptive ratio needs an image",
		`{"model":"MiniMax-H3","prompt":"x","reference_images":["https://a.b/1","https://a.b/2","https://a.b/3","https://a.b/4","https://a.b/5","https://a.b/6"]}`: "image count",
	} {
		canonical, err := NormalizeCompShareH3Request([]byte(body))
		require.NoError(t, err)
		err = metasoH3Eligible(canonical)
		require.ErrorIs(t, err, ErrH3VendorIneligible)
		require.EqualError(t, err, ErrH3VendorIneligible.Error()+": "+want)
	}
}

// 回落价格：线路名没配价读 MiniMax-H3 那一行；自己配了就用自己的；别的名字不沾光。
func TestGroupPriceFallsBackToTheCanonicalRowForH3Lines(t *testing.T) {
	prices := map[string]float64{"480p": 5.9, "768p": 11.79, "1080p": 22.4, "2k": 23.58, "4k": 25.93}
	g := &Group{VideoModelPrices: map[string]map[string]float64{CompShareH3Model: prices}}
	for _, model := range []string{CompShareH3Model, H3LineCompShareModel, H3LineMetasoModel} {
		for res, want := range prices {
			got := g.GetVideoModelPrice(model, res)
			require.NotNil(t, got, model+" "+res)
			require.InDelta(t, want, *got, 1e-9, model+" "+res)
		}
		cfg := g.VideoModelPricesFor(model)
		require.NotNil(t, cfg, model)
		require.InDelta(t, 11.79, *cfg.Price768P, 1e-9)
		require.InDelta(t, 23.58, *cfg.Price2K, 1e-9)
	}
	require.Nil(t, g.GetVideoModelPrice("MiniMax-H3-Other", "768p"), "only the two lines inherit")
	require.Nil(t, g.GetVideoModelPrice("kling-v3", "768p"))

	own := &Group{VideoModelPrices: map[string]map[string]float64{
		CompShareH3Model:   prices,
		H3LineMetasoModel:  {"768p": 9.99, "480p": 4.0, "1080p": 19, "2k": 20, "4k": 30},
		"unrelated-video":  {"720p": 1},
		"MiniMax-H3-Empty": {},
	}}
	require.InDelta(t, 9.99, *own.GetVideoModelPrice(H3LineMetasoModel, "768p"), 1e-9, "a line's own row wins")
	require.InDelta(t, 11.79, *own.GetVideoModelPrice(H3LineCompShareModel, "768p"), 1e-9, "the other line still inherits")
	require.InDelta(t, 11.79, *own.GetVideoModelPrice(CompShareH3Model, "768p"), 1e-9, "the legacy name is untouched")

	var nilGroup *Group
	require.Nil(t, nilGroup.GetVideoModelPrice(H3LineMetasoModel, "768p"))
	require.Nil(t, (&Group{}).VideoModelPricesFor(H3LineMetasoModel))
}

func TestMetasoLineKeepsFifteenSecondsAndCompShareKeepsThirty(t *testing.T) {
	for model, want := range map[string][2]int{CompShareH3Model: {4, 30}, H3LineCompShareModel: {4, 30}, H3LineMetasoModel: {4, 15}} {
		rule, ok := MediaQuotaVideoRule(model)
		require.True(t, ok, model)
		require.Equal(t, want[0], rule.MinSeconds, model)
		require.Equal(t, want[1], rule.MaxSeconds, model)
		require.Equal(t, 5, rule.DefaultSeconds, model)
	}
	_, err := MediaQuotaVideoUnits(H3LineMetasoModel, 16)
	require.Error(t, err)
	units, err := MediaQuotaVideoUnits(H3LineMetasoModel, 15)
	require.NoError(t, err)
	require.Equal(t, int64(15), units)
	units, err = MediaQuotaVideoUnits(H3LineCompShareModel, 30)
	require.NoError(t, err)
	require.Equal(t, int64(30), units)
}

func TestExpandH3LineModelsIsANoOpWithoutTheLegacyName(t *testing.T) {
	require.Equal(t, []string{"kling-v3"}, ExpandH3LineModels([]string{"kling-v3"}))
	require.Nil(t, ExpandH3LineModels(nil))
	require.Equal(t, []string{"a", "MiniMax-H3", "MiniMax-H3-CompShare", "MiniMax-H3-Metaso", "b"}, ExpandH3LineModels([]string{"a", "MiniMax-H3", "b"}))
	// 后台自己写了线路名：不重复，保持各自位置。
	require.Equal(t, []string{"MiniMax-H3-Metaso", "MiniMax-H3", "MiniMax-H3-CompShare"}, ExpandH3LineModels([]string{"MiniMax-H3-Metaso", "MiniMax-H3"}))
}

// 组合分组：分组里有 MiniMax-H3 的路由，线路名就沿用它，不需要另配路由行；没有就不匹配。
func TestCompositeResolverReusesTheH3RouteForLineNames(t *testing.T) {
	route := func(id int64, group int64, model, upstream string, enabled bool) CompositeModelRoute {
		return CompositeModelRoute{ID: id, GroupID: group, PublicModel: model, MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformGrok, UpstreamModel: upstream, Endpoint: CompositeRouteEndpointAny, Priority: 1, Enabled: enabled}
	}
	resolver := NewCompositeRouteResolver(compositeRouteRepoStub{routes: []CompositeModelRoute{
		route(1, 4, CompShareH3Model, CompShareH3Model, true),
		route(2, 6, CompShareH3Model, CompShareH3Model, false), // 分组 6 的 H3 路由被停用
		route(3, 8, CompShareH3Model, CompShareH3Model, true),
		route(4, 8, H3LineMetasoModel, H3LineMetasoModel, true), // 分组 8 给秘塔线路单独配了路由行
	}})
	ctx := context.Background()

	for _, line := range H3LineModels() {
		d, err := resolver.Resolve(ctx, 4, line, CompositeRouteEndpointAny)
		require.NoError(t, err)
		require.True(t, d.Matched, line)
		require.Equal(t, CompositeRouteSourceExplicit, d.Source)
		require.Equal(t, PlatformGrok, d.TargetPlatform)
		require.Equal(t, line, d.UpstreamModel, "the body keeps the line name so the gateway pins the vendor")
		require.Equal(t, line, d.PublicModel)
	}
	// 旧名不变。
	d, err := resolver.Resolve(ctx, 4, CompShareH3Model, CompositeRouteEndpointAny)
	require.NoError(t, err)
	require.True(t, d.Matched)
	require.Equal(t, CompShareH3Model, d.UpstreamModel)

	// 没授权 MiniMax-H3 的分组（没有路由行或被停用），线路名也不匹配。
	for _, group := range []int64{6, 99} {
		d, err := resolver.Resolve(ctx, group, H3LineMetasoModel, CompositeRouteEndpointAny)
		require.NoError(t, err)
		require.False(t, d.Matched, group)
	}
	// 自己配了路由行的，用自己的那一行。
	d, err = resolver.Resolve(ctx, 8, H3LineMetasoModel, CompositeRouteEndpointAny)
	require.NoError(t, err)
	require.True(t, d.Matched)
	require.Equal(t, int64(4), d.Route.ID)
	// 别的名字不沾光。
	d, err = resolver.Resolve(ctx, 4, "MiniMax-H3-Other", CompositeRouteEndpointAny)
	require.NoError(t, err)
	require.False(t, d.Matched)
}

func h3LineTestAccount(vendor string, models ...string) *Account {
	a := compShareH3TestAccount()
	if vendor == h3VendorMetaso {
		a.Credentials["base_url"] = metasoH3BaseURL
	}
	mapping := map[string]any{}
	for _, m := range models {
		mapping[m] = CompShareH3Model
	}
	a.Credentials["model_mapping"] = mapping
	return a
}

// 线路账号判断：上游是这家，且账号映射里有线路名；映射里没有（停接占位名）就不服务。
func TestH3AccountServesLineNeedsTheRightVendorAndTheLineInTheMapping(t *testing.T) {
	require.True(t, H3AccountServesLine(h3LineTestAccount(h3VendorCompShare, CompShareH3Model, H3LineCompShareModel), H3LineCompShareModel))
	require.True(t, H3AccountServesLine(h3LineTestAccount(h3VendorMetaso, CompShareH3Model, H3LineMetasoModel), H3LineMetasoModel))
	// 另一家的账号，即使映射里有这条线路名，也不服务。
	require.False(t, H3AccountServesLine(h3LineTestAccount(h3VendorCompShare, CompShareH3Model, H3LineMetasoModel), H3LineMetasoModel))
	require.False(t, H3AccountServesLine(h3LineTestAccount(h3VendorMetaso, CompShareH3Model, H3LineCompShareModel), H3LineCompShareModel))
	// 停接：映射换成占位名。
	require.False(t, H3AccountServesLine(h3LineTestAccount(h3VendorMetaso, "MiniMax-H3-paused"), H3LineMetasoModel))
	// 只有旧名没有线路名：线路不服务，旧名仍服务。
	legacyOnly := h3LineTestAccount(h3VendorMetaso, CompShareH3Model)
	require.False(t, H3AccountServesLine(legacyOnly, H3LineMetasoModel))
	require.True(t, legacyOnly.IsModelSupported(CompShareH3Model))
	// 非 H3 账号与空账号。
	require.False(t, H3AccountServesLine(nil, H3LineMetasoModel))
	require.False(t, H3AccountServesLine(&Account{Platform: PlatformGrok, Type: AccountTypeAPIKey}, H3LineMetasoModel))
}

func h3LineTestKey() *APIKey {
	gid := int64(4)
	prices := map[string]float64{"480p": 5.9, "768p": 11.79, "1080p": 22.4, "2k": 23.58, "4k": 25.93}
	return &APIKey{ID: 905, UserID: 903, GroupID: &gid, User: &User{ID: 903},
		Group: &Group{ID: 4, Platform: PlatformGrok, RateMultiplier: 1, VideoModelPrices: map[string]map[string]float64{CompShareH3Model: prices}}}
}

func TestPrepareH3LineRefusesAnAccountOfTheOtherVendorBeforeReserving(t *testing.T) {
	repo := &compShareH3RepoStub{snap: compShareH3TestSnapshot()}
	repo.snap.RequestID = "csh3-someone-else"
	svc := &OpenAIGatewayService{usageBillingRepo: repo}
	key := h3LineTestKey()
	body := []byte(`{"model":"MiniMax-H3-Metaso","prompt":"waves","resolution":"768p","duration":4,"ratio":"16:9"}`)

	// 优云账号（映射里甚至带着秘塔线路名）：拒绝，不预留。
	_, err := svc.PrepareCompShareH3(context.Background(), key, h3LineTestAccount(h3VendorCompShare, CompShareH3Model, H3LineMetasoModel), body, "k1")
	require.ErrorIs(t, err, ErrH3LineUnavailable)
	// 秘塔账号但已停接：拒绝。
	_, err = svc.PrepareCompShareH3(context.Background(), key, h3LineTestAccount(h3VendorMetaso, "MiniMax-H3-paused"), body, "k1")
	require.ErrorIs(t, err, ErrH3LineUnavailable)
	// 秘塔账号在服务：预留成功，快照带线路名、规范请求、规范名的价格。
	snap, err := svc.PrepareCompShareH3(context.Background(), key, h3LineTestAccount(h3VendorMetaso, CompShareH3Model, H3LineMetasoModel), body, "k1")
	require.NoError(t, err)
	require.Equal(t, H3LineMetasoModel, snap.Line)
	require.Equal(t, h3VendorMetaso, snap.Vendor)
	require.Equal(t, H3LineMetasoModel, snap.PublicModel())
	require.Equal(t, "MiniMax-H3", gjson.GetBytes(snap.Request, "model").String())
	require.InDelta(t, 11.79*4, snap.Credits, 1e-9)
}

func TestAdjustForLineTurnsUnavailableClassesIntoOneSentence(t *testing.T) {
	for _, tc := range []struct {
		in         H3SubmissionFailoverError
		wantStatus int
		wantCode   string
		wantText   string
	}{
		{H3SubmissionFailoverError{Status: 503, Code: "h3_upstream_unavailable", Message: h3MsgUnavailable}, 503, H3LineUnavailableCode, H3LineUnavailableMessage},
		{H3SubmissionFailoverError{Status: 429, Code: "h3_upstream_busy", Message: h3MsgBusy}, 429, H3LineUnavailableCode, H3LineUnavailableMessage},
		{H3SubmissionFailoverError{Status: 401, Code: "compshare_submission_rejected", Message: "CompShare rejected the request; the reserved credits were released"}, 503, H3LineUnavailableCode, H3LineUnavailableMessage},
		{H3SubmissionFailoverError{Status: 403, Code: "compshare_submission_rejected", Message: "CompShare rejected the request; the reserved credits were released"}, 503, H3LineUnavailableCode, H3LineUnavailableMessage},
		{H3SubmissionFailoverError{Status: 422, Code: "compshare_submission_rejected", Message: "CompShare rejected the request; the reserved credits were released"}, 422, "h3_content_rejected", h3MsgContent},
		{H3SubmissionFailoverError{Status: 400, Code: "compshare_submission_rejected", Message: "CompShare rejected the request; the reserved credits were released"}, 400, "h3_request_rejected", h3MsgParams},
	} {
		e := tc.in
		e.adjustForLine(H3LineCompShareModel)
		require.Equal(t, tc.wantStatus, e.Status)
		require.Equal(t, tc.wantCode, e.Code)
		require.Equal(t, tc.wantText, e.Message)
		untouched := tc.in
		untouched.adjustForLine("")
		require.Equal(t, tc.in, untouched, "legacy names keep their existing responses")
	}
}
