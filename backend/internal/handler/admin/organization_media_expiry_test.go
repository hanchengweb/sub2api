package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type mediaExpiryStub struct {
	service.OrganizationMediaQuotaRepository
	err error
}

func (s mediaExpiryStub) Expiries(_ context.Context, issuer, environment string) ([]service.MediaQuotaExpiry, error) {
	return []service.MediaQuotaExpiry{{OrganizationID: issuer + "-" + environment, Kind: "audio", ExpiresAt: time.Date(2027, 1, 6, 9, 57, 0, 0, time.UTC)}}, s.err
}

func TestOrganizationMediaExpiries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	get := func(repo service.OrganizationMediaQuotaRepository, path string) *httptest.ResponseRecorder {
		h := NewAdminAPIKeyHandler(nil, nil)
		h.SetMediaQuotaRepository(repo)
		router := gin.New()
		router.GET("/organization-media-expiry/:issuer/:environment", h.OrganizationMediaExpiries)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder
	}

	ok := get(mediaExpiryStub{}, "/organization-media-expiry/issuer-a/test")
	require.Equal(t, http.StatusOK, ok.Code)
	require.JSONEq(t, `{"code":0,"message":"success","data":{"organization_issuer":"issuer-a","organization_environment":"test","items":[{"organization_id":"issuer-a-test","kind":"audio","expires_at":"2027-01-06T09:57:00Z"}]}}`, ok.Body.String())

	require.GreaterOrEqual(t, get(mediaExpiryStub{}, "/organization-media-expiry/issuer-a/staging").Code, 400)
	require.Equal(t, http.StatusServiceUnavailable, get(mediaExpiryStub{err: errors.New("down")}, "/organization-media-expiry/issuer-a/test").Code)
	require.Equal(t, http.StatusServiceUnavailable, get(nil, "/organization-media-expiry/issuer-a/test").Code)
}
