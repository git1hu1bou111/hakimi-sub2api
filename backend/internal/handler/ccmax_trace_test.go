package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type traceTestStore struct{ settings service.CCMAXTraceSettings }

func (s *traceTestStore) GetCCMAXTraceSettings(context.Context) (service.CCMAXTraceSettings, error) {
	return s.settings, nil
}
func (s *traceTestStore) SetCCMAXTraceSettings(_ context.Context, v service.CCMAXTraceSettings) error {
	s.settings = v
	return nil
}

func TestCCMAXVisibilityAndSettings(t *testing.T) {
	store := &traceTestStore{settings: service.CCMAXTraceSettings{Visibility: "admin"}}
	req := func(method, role, mode, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(method, "/ccmax-trace/"+mode, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 1})
		c.Set(string(middleware.ContextKeyUserRole), role)
		(&UsageHandler{}).CCMAXTrace(store, mode)(c)
		return w
	}
	visible := func(role string) bool {
		var data struct{ Data struct{ Visible bool } }
		w := req("GET", role, "access", "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		return data.Data.Visible
	}
	if visible("admin") || req("GET", "admin", "recent", "").Code != 403 {
		t.Fatal("disabled gate bypassed")
	}
	if w := req("PUT", "admin", "settings", `{"enabled":true,"visibility":"admin"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if !visible("admin") || visible("user") || req("GET", "user", "accounts", "").Code != 403 {
		t.Fatal("admin-only gate failed")
	}
	if w := req("PUT", "admin", "settings", `{"enabled":true,"visibility":"all"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if !visible("user") {
		t.Fatal("all users scope not applied")
	}
	if w := req("PUT", "admin", "settings", `{"enabled":true,"visibility":"public"}`); w.Code != 400 {
		t.Fatal(w.Body.String())
	}
}

func TestCCMAXFiltersExactSecondAndZero(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/?time=2026-12-10T16:28:18&model=Opus&input=0&write_min=12&write_max=12&read_max=10", nil)
	f, ok := parseTraceFilters(c)
	if !ok {
		t.Fatal("valid filters rejected")
	}
	row := traceRecord{Model: "claude-opus-5", Write: 12, Read: 10}
	if !f.match(row, traceTime("2026-12-10T08:28:18.999Z")) {
		t.Fatal("inclusive, timezone-aware match rejected")
	}
	row.Input = 1
	if f.match(row, traceTime("2026-12-10 16:28:18")) {
		t.Fatal("zero input interpreted as unset")
	}
	row.Input = 0
	if f.match(row, traceTime("2026-12-10 16:28:19")) {
		t.Fatal("another second matched")
	}
	c, _ = gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/?read_min=2&read_max=1", nil)
	if _, ok := parseTraceFilters(c); ok {
		t.Fatal("inverted range accepted")
	}
}

func TestCCMAXSecretAndPagination(t *testing.T) {
	s := traceSource{host: "configured.example.test", user: "privateUser", password: "privatePassword"}
	for _, v := range []string{"configured.example.test", "prefix-PRIVATEuser", "privatePassword", "not a valid identifier"} {
		if got := s.clean(v); got != "" {
			t.Fatalf("unexpected passthrough: %q", got)
		}
	}
	if got := s.clean("client:123-456"); got != "client:123-456" {
		t.Fatal("valid ID removed")
	}
	if got := tracePage([]int{1, 2, 3}, 2, 2); len(got) != 1 || got[0] != 3 {
		t.Fatal(got)
	}
	if got := tracePage([]int{1, 2, 3}, int(^uint(0)>>1), 2); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestCCMAXAuthRejectsAnonymousAndNonAdminSettings(t *testing.T) {
	for _, tc := range []struct {
		role   string
		status int
	}{{"", 401}, {"user", 403}} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/ccmax-trace/settings", nil)
		if tc.role != "" {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 12})
			c.Set(string(middleware.ContextKeyUserRole), tc.role)
		}
		(&UsageHandler{}).CCMAXTrace(nil, "settings")(c)
		if w.Code != tc.status {
			t.Fatalf("role %q: got %d, want %d", tc.role, w.Code, tc.status)
		}
	}
}
