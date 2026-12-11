package service

import "context"

// H3VideoCapabilities 是 GET /v1/capabilities/video?model=MiniMax-H3 的响应：当前线路下视频参数的合法范围。
// 客户端据此只给用户合法的选项。响应里不出现线路名与厂商名，策略细节只有版本号。
type H3VideoCapabilities struct {
	Model                     string          `json:"model"`
	PolicyVersion             int             `json:"policy_version"`
	Resolutions               []string        `json:"resolutions"`
	DefaultResolution         string          `json:"default_resolution"`
	Duration                  H3DurationRange `json:"duration"`
	MaxReferenceImages        *int            `json:"max_reference_images"`
	ReferenceAudio            bool            `json:"reference_audio"`
	AdaptiveRatioWithoutImage bool            `json:"adaptive_ratio_without_image"`
}

// H3VideoCapabilities 按当前策略生成能力对象。「自动」时是两条线路规格的并集：旧名路径遇到一家不接的请求会落到另一家。
// 读的是策略的进程内缓存，切线后最迟一个缓存周期（3 秒）内返回新规格。
func (s *SettingService) H3VideoCapabilities(ctx context.Context) H3VideoCapabilities {
	policy := s.H3LinePolicy(ctx)
	spec := H3SpecForLine(policy.LineModel())
	return H3VideoCapabilities{
		Model:                     CompShareH3Model,
		PolicyVersion:             policy.Version,
		Resolutions:               spec.Resolutions,
		DefaultResolution:         H3DefaultResolution,
		Duration:                  spec.Duration,
		MaxReferenceImages:        spec.MaxReferenceImages,
		ReferenceAudio:            spec.ReferenceAudio,
		AdaptiveRatioWithoutImage: spec.AdaptiveRatioWithoutImage,
	}
}
