//go:build unit

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type balanceRegisterTestUsers struct {
	service.UserRepository
	users map[int64]*service.User
}

func (balanceRegisterTestUsers) GetUserAvatar(context.Context, int64) (*service.UserAvatar, error) {
	return nil, nil
}

func (repo balanceRegisterTestUsers) GetFirstAdmin(context.Context) (*service.User, error) {
	return repo.users[1], nil
}

func (repo balanceRegisterTestUsers) GetByID(_ context.Context, id int64) (*service.User, error) {
	user, found := repo.users[id]
	if !found {
		return nil, service.ErrUserNotFound
	}
	return user, nil
}

func TestBalanceRegisterAdminAccess(t *testing.T) {
	admin := &service.User{ID: 1, Role: service.RoleAdmin, Status: service.StatusActive}
	customer := &service.User{ID: 2, Role: service.RoleUser, Status: service.StatusActive}
	users := service.NewUserService(balanceRegisterTestUsers{users: map[int64]*service.User{1: admin, 2: customer}}, nil, nil, nil)
	cfg := &config.Config{JWT: config.JWTConfig{Secret: "balance-register-test-only", ExpireHour: 1}}
	auth := service.NewAuthService(nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil)
	const globalAdminKey = "balance-register-global-admin-test-key"
	settings := service.NewSettingService(&channelMonitorRouteSettingRepoStub{values: map[string]string{service.SettingKeyAdminAPIKey: globalAdminKey}}, nil)
	settings.SetScopedAdminKeyRepository(&scopedRouteKeys{})
	delegatedKey, _, err := settings.CreateScopedAdminKey(context.Background(), service.ScopedAdminKeyInput{
		Name: "balance register test", Enabled: true, ConfirmFullAccess: true, Policy: adminaccess.Policy{FullAccess: true},
	}, admin.ID)
	require.NoError(t, err)
	router := gin.New()
	next := func(c *gin.Context) { c.Next() }
	RegisterAdminRoutes(router.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{
		Account: &adminhandler.AccountHandler{}, BalanceRegister: &adminhandler.BalanceRegisterHandler{},
	}}, middleware.NewAdminAuthMiddleware(auth, users, settings, nil), middleware.AuditLogMiddleware(next), middleware.StepUpAuthMiddleware(next), nil, nil)

	adminJWT, err := auth.GenerateToken(context.Background(), admin)
	require.NoError(t, err)
	customerJWT, err := auth.GenerateToken(context.Background(), customer)
	require.NoError(t, err)
	// Invalid filters or IDs ensure the administrator reaches handler validation without touching a real account.
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "?filter=invalid"},
		{http.MethodGet, "/candidates?search=" + strings.Repeat("x", 101)},
		{http.MethodPut, "/settings"},
		{http.MethodPut, "/0"}, {http.MethodDelete, "/0"},
		{http.MethodPut, "/0/check"}, {http.MethodPut, "/0/restore"},
	} {
		for _, actor := range []struct {
			token  string
			status int
		}{
			{"", http.StatusUnauthorized}, {customerJWT, http.StatusForbidden}, {adminJWT, http.StatusBadRequest},
		} {
			req := httptest.NewRequest(endpoint.method, "/api/v1/admin/balance-register"+endpoint.path, nil)
			if actor.token != "" {
				req.Header.Set("Authorization", "Bearer "+actor.token)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, actor.status, response.Code, "%s %s", endpoint.method, endpoint.path)
			if actor.status == http.StatusBadRequest {
				require.Contains(t, response.Header().Get("Cache-Control"), "no-store")
				if endpoint.path == "/settings" {
					require.Contains(t, response.Body.String(), "daily spending threshold")
				}
			}
		}
		for _, key := range []string{globalAdminKey, delegatedKey} {
			req := httptest.NewRequest(endpoint.method, "/api/v1/admin/balance-register"+endpoint.path, nil)
			req.Header.Set("X-API-Key", key)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			require.Equal(t, http.StatusForbidden, response.Code)
			require.Contains(t, response.Body.String(), "Signed-in administrator required")
		}
	}
}
