package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type h3CapabilityStub struct{ caps service.H3VideoCapabilities }

func (s h3CapabilityStub) H3VideoCapabilities(context.Context) service.H3VideoCapabilities {
	return s.caps
}

func newH3CapabilityRouter(caps service.H3VideoCapabilities) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/v1/capabilities/video", h3VideoCapabilitiesHandler(h3CapabilityStub{caps}))
	return router
}

func getH3Capabilities(router *gin.Engine, query string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/capabilities/video"+query, nil))
	return recorder
}

func TestH3VideoCapabilitiesAnswersOnlyForTheH3Model(t *testing.T) {
	maxImages := 5
	router := newH3CapabilityRouter(service.H3VideoCapabilities{Model: service.CompShareH3Model, PolicyVersion: 3, Resolutions: []string{"480P", "768P"},
		DefaultResolution: "768P", Duration: service.H3DurationRange{Min: 4, Max: 15}, MaxReferenceImages: &maxImages})

	// 三个名字都能查（旧安装包可能还在用线路名），返回里永远是 MiniMax-H3。
	for _, model := range []string{service.CompShareH3Model, service.H3LineCompShareModel, service.H3LineMetasoModel} {
		recorder := getH3Capabilities(router, "?model="+model)
		require.Equal(t, http.StatusOK, recorder.Code, model)
		require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"), "the answer changes whenever an operator switches the line")
		var got map[string]any
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &got))
		require.Equal(t, "MiniMax-H3", got["model"])
		require.EqualValues(t, 3, got["policy_version"])
		require.Equal(t, []any{"480P", "768P"}, got["resolutions"])
		require.Equal(t, "768P", got["default_resolution"])
		require.EqualValues(t, 5, got["max_reference_images"])
		require.Equal(t, map[string]any{"min": float64(4), "max": float64(15)}, got["duration"])
		for _, word := range []string{"优云", "秘塔", "CompShare", "Metaso", "compshare", "metaso"} {
			require.False(t, strings.Contains(recorder.Body.String(), word), "%q in %s", word, recorder.Body.String())
		}
	}

	// 别的模型、没写模型：404 model_not_found，不泄露别的信息。
	for _, query := range []string{"", "?model=", "?model=kling-v3", "?model=gpt-5.5", "?model=MiniMax-H3-Other"} {
		recorder := getH3Capabilities(router, query)
		require.Equal(t, http.StatusNotFound, recorder.Code, query)
		require.Equal(t, "model_not_found", mustJSONString(t, recorder.Body.Bytes(), "error", "code"), query)
	}
}

func mustJSONString(t *testing.T, body []byte, path ...string) string {
	t.Helper()
	var node any
	require.NoError(t, json.Unmarshal(body, &node))
	for _, key := range path {
		object, ok := node.(map[string]any)
		require.True(t, ok, "%s is not an object", key)
		node = object[key]
	}
	text, _ := node.(string)
	return text
}
