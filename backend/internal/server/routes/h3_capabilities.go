package routes

import (
	"context"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// h3CapabilityReader 是能力接口需要的设置服务能力。
type h3CapabilityReader interface {
	H3VideoCapabilities(ctx context.Context) service.H3VideoCapabilities
}

// h3VideoCapabilitiesHandler 处理 GET /v1/capabilities/video?model=MiniMax-H3：任何有效的 API key
// （个人密钥与组织服务密钥）都可以查询当前视频参数的合法范围。
//
// model 必须是 MiniMax-H3 的三个名字之一，否则 404 model_not_found（不泄露别的模型信息）；
// 返回里永远是 MiniMax-H3，不出现线路名与厂商名。响应随运营切线变化，所以不缓存。
func h3VideoCapabilitiesHandler(reader h3CapabilityReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if !service.IsCompShareH3Model(strings.TrimSpace(c.Query("model"))) {
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"type": "not_found_error", "code": "model_not_found", "message": "model not found"}})
			return
		}
		c.JSON(http.StatusOK, reader.H3VideoCapabilities(c.Request.Context()))
	}
}
