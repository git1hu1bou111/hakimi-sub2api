package service

// Anthropic API Key 账号级"全透传"（raw passthrough）。
//
// 与既有 anthropic_passthrough 的区别：本路径不做任何 body 清洗、不做模型映射、
// 不改写查询参数、不注入/模拟 beta 能力、不重组 SSE、不伪造 keepalive 心跳、
// 不把上游错误改写成网关错误；请求体、请求头（除认证与 hop-by-hop）、响应头
// （除 hop-by-hop）、响应体与流式字节均按原样转发。
//
// 开关：accounts.extra.anthropic_raw_passthrough = true（仅 anthropic + apikey）。
// 鉴权、配额、并发、计费仍由网关正常执行，透传不绕过这些环节。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
)

// RawPassthroughCommittedError 表示全透传路径已经把上游响应（含错误响应）
// 原样写给客户端，handler 不应再追加或改写任何响应内容。
type RawPassthroughCommittedError struct {
	StatusCode int
}

func (e *RawPassthroughCommittedError) Error() string {
	return fmt.Sprintf("anthropic raw passthrough response committed: status=%d", e.StatusCode)
}

// IsRawPassthroughCommitted 判断错误是否来自全透传路径的"响应已写出"。
func IsRawPassthroughCommitted(err error) bool {
	var target *RawPassthroughCommittedError
	return errors.As(err, &target)
}

// rawPassthroughRequestBlockedHeaders 是请求侧不转发的头：
// hop-by-hop、由 HTTP 栈自动管理、以及入站认证残留（上游认证另行注入）。
var rawPassthroughRequestBlockedHeaders = map[string]struct{}{
	"connection":        {},
	"proxy-connection":  {},
	"keep-alive":        {},
	"transfer-encoding": {},
	"te":                {},
	"trailer":           {},
	"upgrade":           {},
	"content-length":    {},
	"host":              {},
	"expect":            {},
	"authorization":     {},
	"x-api-key":         {},
	"x-goog-api-key":    {},
	"anthropic-api-key": {},
	"cookie":            {},
}

// rawPassthroughResponseBlockedHeaders 是响应侧不转发的头（hop-by-hop 由 HTTP 栈管理）。
var rawPassthroughResponseBlockedHeaders = map[string]struct{}{
	"connection":          {},
	"proxy-connection":    {},
	"keep-alive":          {},
	"transfer-encoding":   {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"content-length":      {},
}

const defaultRawAnthropicMessagesURL = "https://api.anthropic.com/v1/messages"

// forwardAnthropicRawPassthrough 执行账号级全透传转发。
func (s *GatewayService) forwardAnthropicRawPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	parsed *ParsedRequest,
	startTime time.Time,
) (*ForwardResult, error) {
	if parsed == nil {
		return nil, fmt.Errorf("parse request: empty request")
	}
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("anthropic raw passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	body := parsed.Body.Bytes()
	upstreamReq, ok := s.buildAnthropicRawUpstreamRequest(ctx, c, account, body, token, "/v1/messages")
	if !ok {
		return nil, fmt.Errorf("failed to build raw passthrough request")
	}

	logRawPassthroughBody(account, body, upstreamReq)

	resp, err := s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
			UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
			Passthrough: true,
		})
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("upstream request failed: empty response")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && parsed.OnUpstreamAccepted != nil {
		parsed.OnUpstreamAccepted()
	}

	if resp.StatusCode >= 400 {
		return s.handleAnthropicRawPassthroughError(ctx, c, resp, account, parsed)
	}

	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	isStream := strings.Contains(strings.ToLower(contentType), "text/event-stream") || parsed.Stream

	var usage *ClaudeUsage
	var firstTokenMs *int
	var clientDisconnect bool
	var responseErr error
	if isStream {
		streamResult, streamErr := s.handleAnthropicRawStreamingResponse(ctx, resp, c, account, startTime)
		if streamResult != nil {
			usage = streamResult.usage
			firstTokenMs = streamResult.firstTokenMs
			clientDisconnect = streamResult.clientDisconnect
		}
		responseErr = streamErr
		if streamResult == nil {
			return nil, streamErr
		}
	} else {
		usage, responseErr = s.handleAnthropicRawNonStreamingResponse(resp, c, account)
		if responseErr != nil {
			return nil, responseErr
		}
	}
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	return &ForwardResult{
		RequestID:             resp.Header.Get("x-request-id"),
		UpstreamHeaders:       resp.Header,
		Usage:                 *usage,
		Model:                 parsed.Model,
		UpstreamModel:         parsed.Model,
		UpstreamResponseModel: observedUpstreamResponseModel(c),
		Stream:                isStream,
		Duration:              time.Since(startTime),
		FirstTokenMs:          firstTokenMs,
		ClientDisconnect:      clientDisconnect,
	}, responseErr
}

// buildAnthropicRawUpstreamRequest 构造全透传上游请求：
// body 原样、查询参数原样、客户端头原样（去掉 hop-by-hop 与入站认证），
// 仅注入上游认证。返回 false 表示 base_url 不合法。
func (s *GatewayService) buildAnthropicRawUpstreamRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
	endpointPath string,
) (*http.Request, bool) {
	baseURL := getAnthropicGatewayBaseURL(account)
	targetURL := strings.TrimRight(defaultRawAnthropicMessagesURL, "/")
	if endpointPath != "" && endpointPath != "/v1/messages" {
		targetURL = strings.TrimRight("https://api.anthropic.com"+endpointPath, "/")
	}
	if baseURL != "" {
		validatedURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return nil, false
		}
		targetURL = strings.TrimRight(validatedURL, "/") + endpointPath
	}
	if c != nil && c.Request != nil && c.Request.URL != nil && c.Request.URL.RawQuery != "" {
		targetURL += "?" + c.Request.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, false
	}

	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lowerKey := strings.ToLower(strings.TrimSpace(key))
			if _, blocked := rawPassthroughRequestBlockedHeaders[lowerKey]; blocked {
				continue
			}
			wireKey := resolveWireCasing(key)
			for _, v := range values {
				addHeaderRaw(req.Header, wireKey, v)
			}
		}
	}

	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)
	return req, true
}

func logRawPassthroughBody(account *Account, inbound []byte, req *http.Request) {
	if account == nil || account.Extra == nil {
		return
	}
	debug, _ := account.Extra["anthropic_raw_passthrough_debug"].(bool)
	if !debug || req == nil || req.Body == nil {
		return
	}
	outbound, err := io.ReadAll(req.Body)
	if err != nil {
		return
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(outbound))

	inSum := sha256.Sum256(inbound)
	outSum := sha256.Sum256(outbound)
	logger.LegacyPrintf("service.gateway",
		"[RAW PASSTHROUGH] account=%d bytes_in=%d bytes_out=%d sha256_in=%s sha256_out=%s identical=%v",
		account.ID, len(inbound), len(outbound), hex.EncodeToString(inSum[:]), hex.EncodeToString(outSum[:]), bytes.Equal(inbound, outbound))
}

// handleAnthropicRawPassthroughError 原样透传上游错误（状态、头、body），
// 仍记录运维事件并按状态码更新账号限流状态；不重试、不 failover。
func (s *GatewayService) handleAnthropicRawPassthroughError(
	ctx context.Context,
	c *gin.Context,
	resp *http.Response,
	account *Account,
	parsed *ParsedRequest,
) (*ForwardResult, error) {
	body, _ := s.readUpstreamErrorBody(resp)

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(body))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	detail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		detail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, detail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Passthrough:        true,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             detail,
	})
	if s.rateLimitService != nil {
		model := ""
		if parsed != nil {
			model = parsed.Model
		}
		if model != "" {
			s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body, model)
		} else {
			s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body)
		}
	}

	if account != nil && account.IsAnthropicRawPassthroughFailoverEnabled() &&
		rawPassthroughFailoverStatus(resp.StatusCode) && c.Writer.Size() == 0 {
		return &ForwardResult{
			RequestID:       resp.Header.Get("x-request-id"),
			UpstreamHeaders: resp.Header,
			Usage:           *parseClaudeUsageFromResponseBody(body),
			Model:           parsedModel(parsed),
			UpstreamModel:   parsedModel(parsed),
		}, &UpstreamFailoverError{
			StatusCode:             resp.StatusCode,
			ResponseBody:           body,
			ResponseHeaders:        resp.Header,
			RawPassthroughVerbatim: true,
			ClientStatusCode:       resp.StatusCode,
		}
	}
	if account != nil && !account.ForwardsRawPassthroughErrorsVerbatim() {
		body = []byte(`{"type":"error","error":{"type":"api_error","message":"Upstream request failed"}}`)
	}

	copyRawPassthroughResponseHeaders(c.Writer.Header(), resp.Header, account)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	c.Header("Content-Type", contentType)
	c.Status(resp.StatusCode)
	_, _ = c.Writer.Write(body)
	MarkResponseCommitted(c)

	usage := parseClaudeUsageFromResponseBody(body)
	return &ForwardResult{
		RequestID:       resp.Header.Get("x-request-id"),
		UpstreamHeaders: resp.Header,
		Usage:           *usage,
		Model:           parsedModel(parsed),
		UpstreamModel:   parsedModel(parsed),
		Duration:        0,
	}, &RawPassthroughCommittedError{StatusCode: resp.StatusCode}
}

func parsedModel(parsed *ParsedRequest) string {
	if parsed == nil {
		return ""
	}
	return parsed.Model
}

// handleAnthropicRawNonStreamingResponse 原样写回非流式响应 body。
func (s *GatewayService) handleAnthropicRawNonStreamingResponse(resp *http.Response, c *gin.Context, account *Account) (*ClaudeUsage, error) {
	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)

	copyRawPassthroughResponseHeaders(c.Writer.Header(), resp.Header, account)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	c.Header("Content-Type", contentType)
	c.Status(resp.StatusCode)
	_, _ = c.Writer.Write(body)

	return parseClaudeUsageFromResponseBody(body), nil
}

// handleAnthropicRawStreamingResponse 逐字节转发 SSE，不重组、不改写、不插入心跳。
// 旁路 tee 一份做 usage 解析，解析不改变写给客户端的字节。
func (s *GatewayService) handleAnthropicRawStreamingResponse(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	startTime time.Time,
) (*streamingResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}

	copyRawPassthroughResponseHeaders(c.Writer.Header(), resp.Header, account)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "text/event-stream"
	}
	c.Header("Content-Type", contentType)
	c.Header("X-Accel-Buffering", "no")

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	var usageMu sync.Mutex
	var committed sync.Once

	pr, pw := io.Pipe()
	parserDone := make(chan struct{})
	go func() {
		defer close(parserDone)
		reader := bufio.NewReaderSize(pr, 64*1024)
		dataLines := make([]string, 0, 4)
		for {
			line, readErr := reader.ReadString('\n')
			if len(line) > 0 {
				line = strings.TrimRight(line, "\r\n")
				switch {
				case line == "":
					if len(dataLines) > 0 {
						data := strings.Join(dataLines, "\n")
						trimmed := strings.TrimSpace(data)
						if trimmed != "" && trimmed != "[DONE]" {
							observer.ObserveAnthropic([]byte(trimmed))
							usageMu.Lock()
							parseSSEUsagePassthrough(data, usage)
							if firstTokenMs == nil {
								ms := int(time.Since(startTime).Milliseconds())
								firstTokenMs = &ms
							}
							usageMu.Unlock()
							committed.Do(func() { commitAnthropicStreamBody(ctx, trimmed) })
						}
					}
					dataLines = dataLines[:0]
				case strings.HasPrefix(line, "data:"):
					dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	clientDisconnected := false
	var readErr error
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if !clientDisconnected {
				if _, werr := w.Write(buf[:n]); werr != nil {
					clientDisconnected = true
					logger.LegacyPrintf("service.gateway", "[RAW PASSTHROUGH] client disconnected during streaming: account=%d", account.ID)
				} else {
					flusher.Flush()
				}
			}
			if _, perr := pw.Write(buf[:n]); perr != nil {
				// 解析端已退出：继续把上游数据转发给客户端即可。
			}
		}
		if err != nil {
			readErr = err
			break
		}
	}
	_ = pw.Close()
	<-parserDone

	usageMu.Lock()
	resultUsage := usage
	first := firstTokenMs
	usageMu.Unlock()

	result := &streamingResult{usage: resultUsage, firstTokenMs: first, clientDisconnect: clientDisconnected}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return result, fmt.Errorf("stream read error: %w", readErr)
	}
	return result, nil
}

// forwardCountTokensAnthropicRawPassthrough 原样转发 count_tokens：
// 请求体、查询参数、客户端头保持不变，响应状态/头/body 原样写回。
func (s *GatewayService) forwardCountTokensAnthropicRawPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	parsed *ParsedRequest,
) error {
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		s.countTokensError(c, http.StatusBadGateway, "upstream_error", "Failed to get access token")
		return err
	}
	if tokenType != "apikey" {
		s.countTokensError(c, http.StatusBadGateway, "upstream_error", "Invalid account token type")
		return fmt.Errorf("anthropic raw passthrough requires apikey token, got: %s", tokenType)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	body := parsed.Body.Bytes()
	upstreamReq, ok := s.buildAnthropicRawUpstreamRequest(ctx, c, account, body, token, "/v1/messages/count_tokens")
	if !ok {
		s.countTokensError(c, http.StatusInternalServerError, "api_error", "Failed to build request")
		return fmt.Errorf("failed to build raw count_tokens request")
	}
	logRawPassthroughBody(account, body, upstreamReq)

	resp, err := s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
	if err != nil {
		s.countTokensError(c, http.StatusBadGateway, "upstream_error", "Request failed")
		return fmt.Errorf("upstream request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, func(c *gin.Context) {
		s.countTokensError(c, http.StatusBadGateway, "upstream_error", "Upstream response too large")
	})
	if err != nil {
		return err
	}

	if resp.StatusCode >= 400 {
		setOpsUpstreamError(c, resp.StatusCode, sanitizeUpstreamErrorMessage(extractUpstreamErrorMessage(respBody)), "")
	}

	copyRawPassthroughResponseHeaders(c.Writer.Header(), resp.Header, account)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	c.Header("Content-Type", contentType)
	c.Status(resp.StatusCode)
	_, _ = c.Writer.Write(respBody)
	return nil
}

// rawPassthroughFailoverStatus 判断该上游状态码是否允许同组换号。
func rawPassthroughFailoverStatus(code int) bool {
	switch code {
	case 401, 403, 429:
		return true
	}
	return code >= 500 && code <= 599
}

// WriteRawPassthroughFailureResponse 把全透传失败最后一跳的上游状态、响应头与 body 原样写回客户端。
func WriteRawPassthroughFailureResponse(c *gin.Context, status int, headers http.Header, body []byte) {
	if c == nil {
		return
	}
	copyRawPassthroughResponseHeaders(c.Writer.Header(), headers, nil)
	contentType := strings.TrimSpace(headers.Get("Content-Type"))
	if contentType == "" {
		contentType = "application/json"
	}
	c.Header("Content-Type", contentType)
	c.Status(status)
	_, _ = c.Writer.Write(body)
	MarkResponseCommitted(c)
}

// copyRawPassthroughResponseHeaders 复制上游响应头：默认剔除 hop-by-hop 头后全部透传；
// 账号关闭“透传全部响应头”时回退到网关白名单。
func copyRawPassthroughResponseHeaders(dst http.Header, src http.Header, account *Account) {
	if dst == nil || src == nil {
		return
	}
	if account != nil && !account.ForwardsAllRawPassthroughHeaders() {
		writeAnthropicPassthroughResponseHeaders(dst, src, nil)
		return
	}
	for key, values := range src {
		lowerKey := strings.ToLower(strings.TrimSpace(key))
		if _, blocked := rawPassthroughResponseBlockedHeaders[lowerKey]; blocked {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
