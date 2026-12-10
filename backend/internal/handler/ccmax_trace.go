package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type traceRecord struct {
	ID      string `json:"request_id"`
	Account int64  `json:"account_no"`
	Model   string `json:"model"`
	At      string `json:"req_time"`
	Input   int64  `json:"input"`
	Output  int64  `json:"output"`
	Read    int64  `json:"cache_read"`
	Write   int64  `json:"cache_create"`
}
type traceAccount struct {
	No           int64    `json:"no"`
	Status       string   `json:"status"`
	Conc         int      `json:"conc"`
	Sess         int      `json:"sess"`
	SessMax      int      `json:"sess_max"`
	FiveHour     *float64 `json:"usage_5h"`
	Week         *float64 `json:"usage_7d"`
	Fable        *float64 `json:"fable_usage"`
	Enabled      *bool    `json:"enabled,omitempty"`
	Platform     string   `json:"platform,omitempty"`
	Type         string   `json:"type,omitempty"`
	Plan         string   `json:"plan,omitempty"`
	CreatedAt    string   `json:"created_at,omitempty"`
	Reset5hAt    string   `json:"reset_5h_at,omitempty"`
	Reset7dAt    string   `json:"reset_7d_at,omitempty"`
	ResetFableAt string   `json:"reset_fable_at,omitempty"`
}

// The pool may return account labels, hints and other source strings. Only
// allowlisted display metadata may be retained in the index or returned to UI.
func sanitizeTraceAccount(a traceAccount) traceAccount {
	switch a.Status {
	case "active", "off", "paused", "failed":
	default:
		a.Status = "unknown"
	}
	switch strings.ToLower(strings.TrimSpace(a.Plan)) {
	case "claude ultra", "ultra":
		a.Plan = "Claude Ultra"
	case "claude ultra 20x", "ultra_20x", "ultra20x", "ultra 20x":
		a.Plan = "Claude Ultra 20x"
	case "claude max", "max":
		a.Plan = "Claude Max"
	case "claude max 5x", "max_5x", "max5x", "max 5x":
		a.Plan = "Claude Max 5x"
	case "claude max 20x", "max_20x", "max20x", "max 20x":
		a.Plan = "Claude Max 20x"
	case "claude pro", "pro":
		a.Plan = "Claude Pro"
	case "claude team", "team":
		a.Plan = "Claude Team"
	case "claude enterprise", "enterprise":
		a.Plan = "Claude Enterprise"
	case "claude free", "free":
		a.Plan = "Claude Free"
	default:
		a.Plan = ""
	}
	switch a.Platform {
	case "anthropic", "openai", "gemini", "grok":
	default:
		a.Platform = ""
	}
	if a.Platform == "" && a.Plan != "" {
		a.Platform = "anthropic"
	}
	if a.Platform != "anthropic" {
		a.Plan = ""
	}
	switch a.Type {
	case "oauth", "apikey", "setup-token", "bedrock", "service_account":
	default:
		a.Type = ""
	}
	for _, value := range []*string{&a.CreatedAt, &a.Reset5hAt, &a.Reset7dAt, &a.ResetFableAt} {
		if at := traceTime(*value); !at.IsZero() {
			*value = at.UTC().Format(time.RFC3339)
		} else {
			*value = ""
		}
	}
	return a
}

type tracePayload struct {
	Results  []traceRecord  `json:"results"`
	Accounts []traceAccount `json:"accounts"`
	More     bool           `json:"has_more"`
	Total    int            `json:"total"`
	Error    string         `json:"error"`
}
type traceSource struct {
	origin, user, password, host string
	client                       *http.Client
}

var traceIdentifier = regexp.MustCompile(`^[A-Za-z0-9:_./-]{1,160}$`)
var errTraceSource = errors.New("trace source unavailable")

func newTraceSource() (*traceSource, error) {
	endpoint, err := url.Parse(os.Getenv("CCMAX_TRACE_ORIGIN"))
	user, password := os.Getenv("CCMAX_TRACE_USERNAME"), os.Getenv("CCMAX_TRACE_PASSWORD")
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") || user == "" || password == "" {
		return nil, errTraceSource
	}
	jar, _ := cookiejar.New(nil)
	return &traceSource{strings.TrimRight(endpoint.String(), "/"), user, password, endpoint.Hostname(), &http.Client{Jar: jar, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (s *traceSource) call(ctx context.Context, method, path string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, s.origin+"/api/portal/"+path, body)
	if err != nil {
		return errTraceSource
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.client.Do(req)
	if err != nil {
		return errTraceSource
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errTraceSource
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out); err != nil {
		return errTraceSource
	}
	return nil
}

func (s *traceSource) clean(value string) string {
	if !traceIdentifier.MatchString(value) {
		return ""
	}
	for _, secret := range []string{s.host, s.user, s.password} {
		if secret != "" && strings.Contains(strings.ToLower(value), strings.ToLower(secret)) {
			return ""
		}
	}
	return value
}

type traceSettingsStore interface {
	GetCCMAXTraceSettings(context.Context) (service.CCMAXTraceSettings, error)
	SetCCMAXTraceSettings(context.Context, service.CCMAXTraceSettings) error
}

func (h *UsageHandler) CCMAXTrace(settings traceSettingsStore, mode string) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		role, _ := middleware.GetUserRoleFromContext(c)
		admin := role == "admin"
		subject, ok := middleware.GetAuthSubjectFromContext(c)
		if !ok {
			response.Error(c, 401, "请先登录")
			return
		}
		if mode == "settings" {
			if !admin {
				response.Error(c, 403, "仅管理员可修改设置")
				return
			}
			if c.Request.Method == http.MethodPut {
				var v service.CCMAXTraceSettings
				c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2048)
				if c.ShouldBindJSON(&v) != nil || (v.Visibility != "admin" && v.Visibility != "all") {
					response.Error(c, 400, "无效的溯源设置")
					return
				}
				if err := settings.SetCCMAXTraceSettings(ctx, v); err != nil {
					response.Error(c, 500, "保存设置失败")
					return
				}
				response.Success(c, v)
				return
			}
		}
		cfg, err := settings.GetCCMAXTraceSettings(ctx)
		if err != nil {
			response.Error(c, 503, "溯源设置暂不可用")
			return
		}
		visible := cfg.Enabled && (admin || cfg.Visibility == "all")
		if mode == "settings" {
			response.Success(c, cfg)
			return
		}
		if mode == "access" {
			response.Success(c, gin.H{"visible": visible})
			return
		}
		if !visible {
			response.Error(c, 403, "溯源未启用或当前账号不可见")
			return
		}
		filters, valid := parseTraceFilters(c)
		if !valid {
			response.Error(c, 400, "请检查时间、编号和 Token 筛选范围")
			return
		}

		if h.traceIndex == nil || subject.UserID <= 0 {
			response.Error(c, 503, "溯源索引尚未就绪")
			return
		}
		page, size := response.ParsePagination(c)
		size = min(size, 50)
		if size <= 0 || page < 1 || page > math.MaxInt/size {
			response.Error(c, 400, "页码超出范围")
			return
		}
		result, err := h.traceIndex.query(ctx, mode, admin, subject.UserID, filters, page, size,
			c.Query("status"), strings.TrimSpace(c.Query("account")))
		if err != nil {
			response.Error(c, 503, "读取本地溯源索引失败")
			return
		}
		response.Success(c, result)
	}
}

func tracePage[T any](rows []T, page, size int) []T {
	if size <= 0 || page < 1 || page-1 > len(rows)/size {
		return []T{}
	}
	start := (page - 1) * size
	return rows[start:min(start+size, len(rows))]
}

type traceFilters struct {
	id, model                                           string
	exact, start, end                                   time.Time
	input, output, readMin, readMax, writeMin, writeMax *int64
}

func traceTime(raw string) time.Time {
	zone, e := time.LoadLocation("Asia/Shanghai")
	if e != nil {
		zone = time.FixedZone("CST", 8*3600)
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006/1/2 15:04:05"} {
		if t, e := time.ParseInLocation(layout, raw, zone); e == nil {
			return t
		}
	}
	return time.Time{}
}

func parseTraceFilters(c *gin.Context) (traceFilters, bool) {
	f := traceFilters{id: strings.TrimSpace(c.Query("request_id")), model: strings.ToLower(strings.TrimSpace(c.Query("model")))}
	if (f.id != "" && !traceIdentifier.MatchString(f.id)) || len(f.model) > 160 {
		return f, false
	}
	for k, dst := range map[string]*time.Time{"time": &f.exact, "start": &f.start, "end": &f.end} {
		if raw := strings.TrimSpace(c.Query(k)); raw != "" {
			*dst = traceTime(raw)
			if dst.IsZero() {
				return f, false
			}
		}
	}
	for k, dst := range map[string]**int64{"input": &f.input, "output": &f.output, "read_min": &f.readMin, "read_max": &f.readMax, "write_min": &f.writeMin, "write_max": &f.writeMax} {
		if raw := c.Query(k); raw != "" {
			v, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || v < 0 {
				return f, false
			}
			*dst = &v
		}
	}
	return f, (f.start.IsZero() || f.end.IsZero() || !f.start.After(f.end)) && (f.readMin == nil || f.readMax == nil || *f.readMin <= *f.readMax) && (f.writeMin == nil || f.writeMax == nil || *f.writeMin <= *f.writeMax)
}

func (f traceFilters) match(r traceRecord, t time.Time) bool {
	return (f.id == "" || r.ID == f.id) && strings.Contains(strings.ToLower(r.Model), f.model) &&
		(f.exact.IsZero() || t.Unix() == f.exact.Unix()) && (f.start.IsZero() || t.Unix() >= f.start.Unix()) && (f.end.IsZero() || t.Unix() <= f.end.Unix()) &&
		(f.input == nil || r.Input == *f.input) && (f.output == nil || r.Output == *f.output) &&
		(f.readMin == nil || r.Read >= *f.readMin) && (f.readMax == nil || r.Read <= *f.readMax) &&
		(f.writeMin == nil || r.Write >= *f.writeMin) && (f.writeMax == nil || r.Write <= *f.writeMax)
}
