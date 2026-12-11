package service

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// H3 各线路能接的请求范围。数值只在这里写一份：请求规范化、提交前的线路校验、
// 能力接口（GET /v1/capabilities/video）、管理接口（GET /api/v1/admin/h3-line）都读它。
const (
	h3MinDurationSeconds          = 4
	h3CompShareMaxDurationSeconds = 30
	h3MetasoMaxDurationSeconds    = 15
	h3MetasoMaxReferenceImages    = 5

	// H3DefaultResolution 是请求没写清晰度时的默认值（也是能力接口给客户端的默认选项）。
	H3DefaultResolution = "768P"

	// H3SpecUnsupportedCode 是「参数超出当前线路能力」的错误码；错误类型仍是 invalid_request_error。
	H3SpecUnsupportedCode = "h3_spec_unsupported"
)

var (
	h3CompShareResolutions = []string{"480P", "768P", "1080P", "2K", "4K"}
	h3MetasoResolutions    = []string{"480P", "768P", "1080P", "2K"}
)

// H3DurationRange 是时长范围（秒，含两端）。
type H3DurationRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// H3LineSpec 描述一条线路（或「自动」下两条线路的并集）能接的请求。
type H3LineSpec struct {
	Resolutions []string        `json:"resolutions"`
	Duration    H3DurationRange `json:"duration"`
	// MaxReferenceImages 为 nil 表示没有这条限制。
	MaxReferenceImages        *int `json:"max_reference_images"`
	ReferenceAudio            bool `json:"reference_audio"`
	AdaptiveRatioWithoutImage bool `json:"adaptive_ratio_without_image"`
}

func compShareH3Spec() H3LineSpec {
	return H3LineSpec{
		Resolutions:               append([]string(nil), h3CompShareResolutions...),
		Duration:                  H3DurationRange{Min: h3MinDurationSeconds, Max: h3CompShareMaxDurationSeconds},
		ReferenceAudio:            true,
		AdaptiveRatioWithoutImage: true,
	}
}

func metasoH3Spec() H3LineSpec {
	images := h3MetasoMaxReferenceImages
	return H3LineSpec{
		Resolutions: append([]string(nil), h3MetasoResolutions...),
		Duration:    H3DurationRange{Min: h3MinDurationSeconds, Max: h3MetasoMaxDurationSeconds},
		// 秘塔的单价表按「≤5 张免费参考图、无参考音频、纯文字不能自适应画幅」计价。
		MaxReferenceImages:        &images,
		ReferenceAudio:            false,
		AdaptiveRatioWithoutImage: false,
	}
}

// unionH3Spec 是两条线路规格的并集：任何一条线路能接的请求，并集都接。
func unionH3Spec(a, b H3LineSpec) H3LineSpec {
	out := H3LineSpec{
		Duration:                  H3DurationRange{Min: min(a.Duration.Min, b.Duration.Min), Max: max(a.Duration.Max, b.Duration.Max)},
		ReferenceAudio:            a.ReferenceAudio || b.ReferenceAudio,
		AdaptiveRatioWithoutImage: a.AdaptiveRatioWithoutImage || b.AdaptiveRatioWithoutImage,
	}
	seen := map[string]bool{}
	for _, list := range [][]string{a.Resolutions, b.Resolutions} {
		for _, res := range list {
			if !seen[res] {
				seen[res] = true
				out.Resolutions = append(out.Resolutions, res)
			}
		}
	}
	if a.MaxReferenceImages != nil && b.MaxReferenceImages != nil {
		n := max(*a.MaxReferenceImages, *b.MaxReferenceImages)
		out.MaxReferenceImages = &n
	}
	return out
}

// H3SpecForLine 返回线路规格；line 是线路的模型名。空串（自动）与未知名字返回两条线路的并集。
func H3SpecForLine(line string) H3LineSpec {
	switch strings.TrimSpace(line) {
	case H3LineCompShareModel:
		return compShareH3Spec()
	case H3LineMetasoModel:
		return metasoH3Spec()
	}
	return unionH3Spec(compShareH3Spec(), metasoH3Spec())
}

func h3ResolutionListed(list []string, resolution string) bool {
	for _, res := range list {
		if res == resolution {
			return true
		}
	}
	return false
}

// h3SpecViolation 返回请求违反规格的第一条原因，没有返回空串。canonical 是已规范化的请求。
// 检查顺序与原先的秘塔校验一致：清晰度、时长、参考音频、参考图、自适应画幅。
func h3SpecViolation(canonical []byte, spec H3LineSpec) string {
	if !h3ResolutionListed(spec.Resolutions, gjson.GetBytes(canonical, "resolution").String()) {
		return h3ViolationResolution
	}
	if duration := int(gjson.GetBytes(canonical, "duration").Int()); duration < spec.Duration.Min || duration > spec.Duration.Max {
		return h3ViolationDuration
	}
	images, first, last := 0, 0, 0
	for _, item := range gjson.GetBytes(canonical, "content").Array() {
		switch item.Get("type").String() {
		case "audio_url":
			if !spec.ReferenceAudio {
				return h3ViolationAudio
			}
		case "image_url":
			images++
			switch item.Get("role").String() {
			case "", "first_frame":
				first++
			case "last_frame":
				last++
			}
		}
	}
	if spec.MaxReferenceImages != nil && (images > *spec.MaxReferenceImages || first > 1 || last > 1) {
		return h3ViolationImages
	}
	if images == 0 && !spec.AdaptiveRatioWithoutImage && gjson.GetBytes(canonical, "ratio").String() == "adaptive" {
		return h3ViolationAdaptive
	}
	return ""
}

// H3SpecError 是请求超出当前线路能力：提交前拒绝，没有预留、没扣积分。文案是给用户看的，不含线路名与厂商名。
type H3SpecError struct {
	Reason  string
	Message string
}

func (e *H3SpecError) Error() string { return e.Message }

// h3ParamError 是请求规范化时发现的清晰度、时长越界；文案保持原样，供校验时换成按线路规格生成的说明。
type h3ParamError struct {
	reason  string
	message string
}

func (e *h3ParamError) Error() string { return e.message }

func h3JoinChoices(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], "、") + " 或 " + items[len(items)-1]
}

// h3SpecMessage 按规格生成用户文案：数值取自规格，不在文案里写死线路。
func h3SpecMessage(reason string, spec H3LineSpec) string {
	switch reason {
	case h3ViolationResolution:
		top := ""
		if n := len(spec.Resolutions); n > 0 {
			top = spec.Resolutions[n-1]
		}
		return fmt.Sprintf("当前视频清晰度最高支持 %s，请改选 %s 后重试。未扣积分。", top, h3JoinChoices(spec.Resolutions))
	case h3ViolationDuration:
		return fmt.Sprintf("当前视频时长为 %d 到 %d 秒，请调整时长后重试。未扣积分。", spec.Duration.Min, spec.Duration.Max)
	case h3ViolationAudio:
		return "当前视频暂不支持参考音频，请去掉音频后重试。未扣积分。"
	case h3ViolationImages:
		limit := h3MetasoMaxReferenceImages
		if spec.MaxReferenceImages != nil {
			limit = *spec.MaxReferenceImages
		}
		return fmt.Sprintf("当前最多支持 %d 张参考图，其中首帧、尾帧各最多 1 张。未扣积分。", limit)
	case h3ViolationAdaptive:
		return "只有文字、没有参考图时，请指定画幅，或提供参考图。未扣积分。"
	}
	return "当前视频参数暂不支持，请调整后重试。未扣积分。"
}

// ValidateH3Request 在选账号与预留之前核对 H3 请求的规格。line 是有效线路的模型名，空串表示「自动」。
// 规格超出返回 *H3SpecError；请求本身不合法（缺提示词、多余字段等）返回规范化的原错误。
func ValidateH3Request(body []byte, line string) error {
	spec := H3SpecForLine(line)
	canonical, err := NormalizeCompShareH3Request(body)
	if err != nil {
		if param, ok := err.(*h3ParamError); ok {
			return &H3SpecError{Reason: param.reason, Message: h3SpecMessage(param.reason, spec)}
		}
		return err
	}
	if reason := h3SpecViolation(canonical, spec); reason != "" {
		return &H3SpecError{Reason: reason, Message: h3SpecMessage(reason, spec)}
	}
	return nil
}
