package service

import (
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	anthropicUsageMissingCode    = "upstream_usage_missing"
	anthropicUsageMissingMessage = "Upstream response completed without valid token usage"
)

type anthropicUsageMissingError struct{}

func (*anthropicUsageMissingError) Error() string { return anthropicUsageMissingMessage }

// Presence is distinct from a positive token count: an explicit zero is a valid
// report, while an absent, empty or unrecognized usage object is not.
func hasAnthropicUsageFields(node gjson.Result) bool {
	if !node.IsObject() {
		return false
	}
	for _, path := range []string{
		"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens",
		"cached_tokens", "prompt_tokens", "completion_tokens", "prompt_cache_hit_tokens", "prompt_cache_miss_tokens",
		"prompt_tokens_details.cached_tokens", "cache_creation.ephemeral_5m_input_tokens",
		"cache_creation.ephemeral_1h_input_tokens",
	} {
		value := node.Get(path)
		switch value.Type {
		case gjson.Number:
			number := value.Float()
			if !math.IsNaN(number) && !math.IsInf(number, 0) && number >= 0 &&
				number < math.Ldexp(1, strconv.IntSize-1) && math.Trunc(number) == number {
				return true
			}
		case gjson.String:
			if number, err := strconv.ParseInt(strings.TrimSpace(value.String()), 10, strconv.IntSize); err == nil && number >= 0 {
				return true
			}
		}
	}
	return false
}

func (u *ClaudeUsage) hasReportedUsage() bool {
	return u != nil && (u.usageReported || u.hasObservedTokens())
}

// Missing metering must remain an ordinary terminal error. Retrying an answer
// whose content may already have reached the client could duplicate generation.
func (s *GatewayService) missingAnthropicUsage(c *gin.Context, resp *http.Response, account *Account) error {
	err := &anthropicUsageMissingError{}
	if c == nil {
		return err
	}
	status := 0
	requestID := ""
	if resp != nil {
		status = resp.StatusCode
		requestID = UpstreamRequestIDFromHeaders(account, resp.Header)
		for _, name := range []string{"X-Oneapi-Request-Id", "x-request-id", "request-id"} {
			if requestID != "" {
				break
			}
			requestID = strings.TrimSpace(resp.Header.Get(name))
		}
	}
	if len(requestID) > maxUsageUpstreamRequestIDLen {
		requestID = requestID[:maxUsageUpstreamRequestIDLen]
	}
	accountID, accountName, platform := int64(0), "", PlatformAnthropic
	if account != nil {
		accountID, accountName, platform = account.ID, account.Name, account.Platform
	}
	SetOpsUpstreamError(c, status, anthropicUsageMissingMessage, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: platform, AccountID: accountID, AccountName: accountName,
		UpstreamStatusCode: status, UpstreamRequestID: requestID,
		Kind: "usage_missing", Message: anthropicUsageMissingMessage,
	})
	contentType := ""
	if resp != nil {
		contentType = resp.Header.Get("Content-Type")
	}
	if contentType == "" && c.Writer != nil {
		contentType = c.Writer.Header().Get("Content-Type")
	}
	MarkOpsStreamErrorValue(c, OpsStreamError{
		ErrType: "upstream_error", Code: anthropicUsageMissingCode, Message: anthropicUsageMissingMessage,
		IntendedStatus: http.StatusBadGateway, CountTowardsSLA: true,
		NonStream: !strings.HasPrefix(strings.ToLower(contentType), "text/event-stream"),
	})
	if c.Writer == nil || IsResponseCommitted(c) {
		return err
	}
	payload := gin.H{"type": "error", "error": gin.H{
		"type": "upstream_error", "code": anthropicUsageMissingCode, "message": anthropicUsageMissingMessage,
	}}
	if gatewaySSEStarted(c) {
		c.SSEvent("error", payload)
		c.Writer.Flush()
	} else {
		c.Header("Content-Type", "application/json")
		c.Writer.Header().Del("Content-Length")
		c.JSON(http.StatusBadGateway, payload)
	}
	MarkResponseCommitted(c)
	return err
}
