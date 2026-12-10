package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"golang.org/x/sync/errgroup"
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
	No       int64    `json:"no"`
	Status   string   `json:"status"`
	Conc     int      `json:"conc"`
	Sess     int      `json:"sess"`
	SessMax  int      `json:"sess_max"`
	FiveHour *float64 `json:"usage_5h"`
	Week     *float64 `json:"usage_7d"`
	Fable    *float64 `json:"fable_usage"`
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

		allowed := map[string]bool{}
		if !admin {
			start := time.Now().Add(-36 * time.Hour)
			for page := 1; page <= 10; page++ {
				logs, _, e := h.usageService.ListWithFilters(ctx, pagination.PaginationParams{Page: page, PageSize: 100, SortBy: "created_at", SortOrder: "desc"}, usagestats.UsageLogFilters{UserID: subject.UserID, StartTime: &start})
				if e != nil {
					response.Error(c, 503, "本地请求归属暂不可核对")
					return
				}
				for _, log := range logs {
					// Do not use the local request ID: client-supplied IDs are not proof of ownership.
					if log.UpstreamRequestID != nil && *log.UpstreamRequestID != "" {
						allowed[*log.UpstreamRequestID] = true
					}
				}
				if len(logs) < 100 {
					break
				}
			}
		}
		source, e := newTraceSource()
		if e != nil {
			response.Error(c, 503, "溯源数据源尚未配置")
			return
		}
		var login struct {
			Customer json.RawMessage `json:"customer"`
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		credential, _ := json.Marshal(map[string]string{"username": source.user, "password": source.password})
		if source.call(ctx, "POST", "login", bytes.NewReader(credential), &login) != nil || len(login.Customer) == 0 {
			response.Error(c, 502, "溯源数据源暂不可用")
			return
		}
		defer func() {
			cleanup, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			_ = source.call(cleanup, "POST", "logout", nil, &struct{}{})
		}()
		fetch := func(ctx context.Context, path string) (tracePayload, error) {
			var result tracePayload
			err := source.call(ctx, "GET", path, nil, &result)
			if result.Error != "" {
				err = errTraceSource
			}
			return result, err
		}
		rows := []traceRecord{}
		ownedAccounts := map[int64]bool{}
		truncated := false
		page, size := response.ParsePagination(c)
		size = min(size, 50)
		consume := func(result tracePayload) {
			for _, r := range result.Results {
				if !admin && !allowed[r.ID] {
					continue
				}
				ownedAccounts[r.Account] = true
				r.ID = source.clean(r.ID)
				r.Model = source.clean(r.Model)
				at := traceTime(r.At)
				if r.ID == "" || at.IsZero() || !filters.match(r, at) {
					continue
				}
				r.At = at.Format(time.RFC3339)
				rows = append(rows, r)
			}
		}
		if admin && mode == "recent" {
			if page > 10000 {
				response.Error(c, 400, "页码超出范围")
				return
			}
			result, e := fetch(ctx, fmt.Sprintf("recent?limit=%d&offset=%d", size, (page-1)*size))
			if e != nil {
				response.Error(c, 502, "读取溯源记录失败")
				return
			}
			consume(result)
			response.Success(c, gin.H{"items": rows, "total": result.Total, "truncated": false})
			return
		}
		if mode != "accounts" || !admin {
			path := "recent?limit=50&offset=0"
			if filters.id != "" {
				path = "lookup?q=" + url.QueryEscape(filters.id)
			}
			if admin || len(allowed) > 0 {
				first, e := fetch(ctx, path)
				if e != nil {
					response.Error(c, 502, "读取溯源记录失败")
					return
				}
				consume(first)
				if filters.id == "" && first.More {
					const scanLimit = 900
					truncated = first.Total > scanLimit
					pages := max(1, (min(first.Total, scanLimit)+49)/50)
					next := make([]tracePayload, pages-1)
					group, readCtx := errgroup.WithContext(ctx)
					group.SetLimit(4)
					for i := range next {
						group.Go(func() error {
							var e error
							next[i], e = fetch(readCtx, fmt.Sprintf("recent?limit=50&offset=%d", (i+1)*50))
							return e
						})
					}
					if group.Wait() != nil {
						response.Error(c, 502, "读取溯源记录失败")
						return
					}
					for _, result := range next {
						consume(result)
					}
				}
			}
		}
		if mode == "accounts" {
			result, e := fetch(ctx, "pool")
			if e != nil {
				response.Error(c, 502, "读取溯源账号失败")
				return
			}
			accounts := []traceAccount{}
			for _, a := range result.Accounts {
				if !admin && !ownedAccounts[a.No] {
					continue
				}
				switch a.Status {
				case "active", "off", "paused", "failed":
				default:
					a.Status = "unknown"
				}
				if st := c.Query("status"); st != "" && st != a.Status {
					continue
				}
				if q := strings.TrimSpace(c.Query("account")); q != "" && !strings.Contains(strconv.FormatInt(a.No, 10), strings.TrimPrefix(q, "#")) {
					continue
				}
				accounts = append(accounts, a)
			}
			response.Success(c, gin.H{"items": tracePage(accounts, page, size), "total": len(accounts), "truncated": truncated})
			return
		}
		response.Success(c, gin.H{"items": tracePage(rows, page, size), "total": len(rows), "truncated": truncated})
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
