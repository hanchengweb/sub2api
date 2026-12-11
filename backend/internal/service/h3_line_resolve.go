package service

import (
	"context"
	"strings"
)

// H3LineResolution 是网关入口对一次 H3 提交解析出的线路。
type H3LineResolution struct {
	// Line 是有效线路名（MiniMax-H3-CompShare / MiniMax-H3-Metaso）；空串表示旧名路径（按账号优先级，明确没建单才换另一家）。
	Line string
	// Source 说明线路从哪来：receipt（同一幂等键已有回执，沿用原线路）、test_header（管理员单线路测试）、policy（运营配置）。
	Source string
	// Receipt 是同一幂等键当前有效的回执（没有为 nil）；ReceiptErr 是查回执的错误（含载荷冲突）。
	// handler 之后不必再查一遍。
	Receipt    *CompShareH3Snapshot
	ReceiptErr error
}

// ResolveH3Line 决定这次提交走哪条线路。顺序：
//
//  1. 同一个幂等键已有回执：沿用回执的线路（空串 = 旧名路径）。重放与继续提交都不受当前策略影响，
//     切线前后的同一个键只算一次、只扣一次。
//  2. 管理端单线路测试：请求头 X-H3-Line-Test 是 compshare / metaso，且密钥所有者是管理员，按头指定的线路，
//     不看策略；非管理员带了这个头直接忽略（不报错、不泄露）。
//  3. 运营策略：compshare / metaso 指定线路；auto（或没配、读不出）走旧名路径。
//
// 请求里写的是三个名字里的哪一个都不影响结果：线路只由这里决定。
func (s *OpenAIGatewayService) ResolveH3Line(ctx context.Context, key *APIKey, body []byte, idempotencyID, testHeader string) H3LineResolution {
	var resolution H3LineResolution
	resolution.Receipt, resolution.ReceiptErr = s.FindCompShareH3Receipt(ctx, key, body, idempotencyID)
	if resolution.ReceiptErr == nil && resolution.Receipt != nil {
		resolution.Line = resolution.Receipt.Line
		resolution.Source = "receipt"
		return resolution
	}
	if key != nil && key.User != nil && key.User.IsAdmin() {
		if line := h3PolicyLineModel(strings.ToLower(strings.TrimSpace(testHeader))); line != "" {
			resolution.Line = line
			resolution.Source = "test_header"
			return resolution
		}
	}
	resolution.Source = "policy"
	if s != nil && s.settingService != nil {
		resolution.Line = s.settingService.H3LinePolicy(ctx).LineModel()
	}
	return resolution
}

// H3LinePolicy 返回当前策略（没有设置服务时按 auto）。
func (s *OpenAIGatewayService) H3LinePolicy(ctx context.Context) H3LinePolicy {
	if s == nil || s.settingService == nil {
		return H3LinePolicy{Line: H3PolicyAuto}
	}
	return s.settingService.H3LinePolicy(ctx)
}
