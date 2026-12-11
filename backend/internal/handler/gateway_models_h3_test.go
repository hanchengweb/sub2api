package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// H3 线路名只给管理员的密钥看；其他人的模型列表里只有 MiniMax-H3。
func h3ModelsFor(t *testing.T, key *service.APIKey, accounts []service.Account) []string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	groupID := int64(31)
	h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{groupID: accounts}})
	key.Group.ID = groupID
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set(string(middleware2.ContextKeyAPIKey), key)
	h.Models(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got gatewayModelsResponseForTest
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	return modelIDsForTest(got.Data)
}

func h3GrokAccount(id int64, models ...string) service.Account {
	mapping := map[string]any{}
	for _, model := range models {
		mapping[model] = service.CompShareH3Model
	}
	return service.Account{ID: id, Platform: service.PlatformGrok, Credentials: map[string]any{"model_mapping": mapping}}
}

func TestGatewayModelsHideH3LineNamesFromOrdinaryKeys(t *testing.T) {
	accounts := []service.Account{
		h3GrokAccount(1, service.CompShareH3Model, service.H3LineCompShareModel),
		h3GrokAccount(2, service.CompShareH3Model, service.H3LineMetasoModel),
		h3GrokAccount(3, "kling-v3"),
	}
	for _, platform := range []string{service.PlatformGrok, service.PlatformComposite} {
		t.Run(platform, func(t *testing.T) {
			ordinary := &service.APIKey{User: &service.User{Role: service.RoleUser}, Group: &service.Group{Platform: platform}}
			ids := h3ModelsFor(t, ordinary, accounts)
			require.Contains(t, ids, service.CompShareH3Model)
			require.Contains(t, ids, "kling-v3")
			require.NotContains(t, ids, service.H3LineCompShareModel)
			require.NotContains(t, ids, service.H3LineMetasoModel)

			admin := &service.APIKey{User: &service.User{Role: service.RoleAdmin}, Group: &service.Group{Platform: platform}}
			adminIDs := h3ModelsFor(t, admin, accounts)
			require.Contains(t, adminIDs, service.CompShareH3Model)
			require.Contains(t, adminIDs, service.H3LineCompShareModel, "admin keys still see the lines so they can be picked for a test")
			require.Contains(t, adminIDs, service.H3LineMetasoModel)

			noUser := &service.APIKey{Group: &service.Group{Platform: platform}}
			require.NotContains(t, h3ModelsFor(t, noUser, accounts), service.H3LineMetasoModel, "a key with no loaded owner is treated as ordinary")
		})
	}
}

func TestGatewayModelsHideH3LineNamesWithACustomList(t *testing.T) {
	accounts := []service.Account{
		h3GrokAccount(1, service.CompShareH3Model, service.H3LineCompShareModel, service.H3LineMetasoModel),
	}
	key := func(role string) *service.APIKey {
		return &service.APIKey{User: &service.User{Role: role}, Group: &service.Group{Platform: service.PlatformGrok,
			ModelsListConfig: service.GroupModelsListConfig{Enabled: true, Models: []string{service.CompShareH3Model}}}}
	}

	require.Equal(t, []string{service.CompShareH3Model}, h3ModelsFor(t, key(service.RoleUser), accounts))
	require.Equal(t, []string{service.CompShareH3Model, service.H3LineCompShareModel, service.H3LineMetasoModel}, h3ModelsFor(t, key(service.RoleAdmin), accounts))
}

func TestWithoutH3LineModels(t *testing.T) {
	require.Equal(t, []string{"a", "MiniMax-H3", "b"}, withoutH3LineModels([]string{"a", "MiniMax-H3", "MiniMax-H3-Metaso", "b", "MiniMax-H3-CompShare"}, true))
	require.Equal(t, []string{"a", "MiniMax-H3", "b"}, withoutH3LineModels([]string{"a", "MiniMax-H3-Metaso", "b", "MiniMax-H3-CompShare"}, true), "a list that only has the line names still offers MiniMax-H3, once")
	require.Equal(t, []string{"a", "b"}, withoutH3LineModels([]string{"a", "b"}, true), "no lines: untouched")
	require.Equal(t, []string{"a", "MiniMax-H3-Metaso"}, withoutH3LineModels([]string{"a", "MiniMax-H3-Metaso"}, false), "visible: untouched")
	require.Nil(t, withoutH3LineModels(nil, true))
}
