package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/tidwall/gjson"
)

const (
	fingerprintFirstByteTimeout = 120 * time.Second
	// Limit a single frame and retained answer, never the sum of heartbeats,
	// reasoning and other metadata received over the life of a stream.
	fingerprintFrameLimit  = 8 << 20
	fingerprintAnswerLimit = 64 << 10
)

// fingerprintSample is shared by the pinned gateway writer and the user-key
// HTTP reader. The SDK's RequestSample owns its HTTP client, so we retain
// gateway routing, billing and account selection and use the SDK number parser.
type fingerprintSample struct {
	path                   string
	expected               int
	firstByte              func()
	mode                   byte // 's' (SSE) or 'j' (JSON)
	line, frame, kept      bytes.Buffer
	text                   strings.Builder
	capped                 string
	problem                string
	ended, queued, afterCR bool
}

func (s *fingerprintSample) stopped() bool {
	return s.capped != "" || s.problem != "" || s.ended
}

func (s *fingerprintSample) feed(b []byte, contentType string) {
	if len(b) == 0 || s.stopped() {
		return
	}
	if s.mode == 0 {
		if strings.Contains(strings.ToLower(contentType), "text/event-stream") && s.firstByte != nil {
			s.firstByte()
			s.firstByte = nil
		}
		b = bytes.TrimLeft(b, " \t\r\n")
		if len(b) == 0 {
			return
		}
		b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
		if len(b) == 0 {
			return
		}
		if b[0] == '{' {
			s.mode = 'j'
		} else {
			s.mode = 's'
			if s.firstByte != nil {
				s.firstByte()
				s.firstByte = nil
			}
		}
	}
	if s.mode == 'j' {
		if len(b) > fingerprintFrameLimit-s.kept.Len() {
			s.problem = "response_too_large"
			return
		}
		s.kept.Write(b)
		return
	}
	for len(b) > 0 && !s.stopped() {
		if s.afterCR {
			s.afterCR = false
			if b[0] == '\n' {
				b = b[1:]
				continue
			}
		}
		i := bytes.IndexAny(b, "\r\n")
		if i < 0 {
			i = len(b)
		}
		if i > fingerprintFrameLimit-s.frame.Len()-s.line.Len() {
			s.problem = "response_too_large"
			return
		}
		s.line.Write(b[:i])
		if i == len(b) {
			return
		}
		s.afterCR = b[i] == '\r'
		b = b[i+1:]
		if s.line.Len() == 0 {
			s.consumeFrame()
		} else {
			s.frame.Write(s.line.Bytes())
			s.frame.WriteByte('\n')
			s.line.Reset()
		}
	}
}

func (s *fingerprintSample) consumeFrame() {
	if s.frame.Len() == 0 || s.stopped() {
		return
	}
	frame := s.frame.String()
	s.frame.Reset()
	if strings.TrimSpace(frame) == "data: [DONE]" {
		s.ended = true
		return
	}
	forEachOpenAISSEFrame(frame, s.event)
}

func (s *fingerprintSample) event(kind string, data []byte) {
	if s.stopped() {
		return
	}
	if kind == "ping" || kind == "keepalive" || kind == "heartbeat" || string(data) == "ping" || string(data) == "[PING]" {
		return
	}
	if !json.Valid(data) {
		s.problem = "invalid_response:malformed_event"
		return
	}
	obj := gjson.ParseBytes(data)
	if e := obj.Get("error"); e.Exists() && e.Type != gjson.Null {
		s.problem = "response_error"
		return
	}
	switch kind {
	case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "response.refusal.delta", "response.refusal.done":
		s.problem = "response_error"
		return
	case "response.queued":
		s.queued = true
		return
	case "response.in_progress", "response.output_item.added":
		s.queued = false
		return
	}
	var part string
	switch kind {
	case "response.output_text.delta", "response.output_text.done", "response.output_item.done", "response.done", "response.completed":
		if s.path != "/v1/responses" {
			s.problem = "response_error"
			return
		}
		s.queued = false
		if kind == "response.output_text.delta" {
			v := obj.Get("delta")
			if v.Type != gjson.String || obj.Get("output_index").Int() < 0 || obj.Get("content_index").Int() < 0 {
				s.problem = "invalid_response:text_frame"
				return
			}
			part = v.Str
		}
		if kind == "response.done" || kind == "response.completed" {
			s.ended = true
		}
	case "message_start", "content_block_start", "content_block_delta", "message_delta", "message_stop":
		if s.path != "/v1/messages" {
			s.problem = "response_error"
			return
		}
		if kind == "content_block_start" && obj.Get("content_block.type").Str == "text" {
			part = obj.Get("content_block.text").Str
		}
		if kind == "content_block_delta" && obj.Get("delta.type").Str == "text_delta" {
			part = obj.Get("delta.text").Str
		}
		if kind == "content_block_delta" && obj.Get("delta.type").Str != "text_delta" {
			return
		}
		if kind == "message_stop" {
			s.ended = true
		}
	default:
		return
	}
	if part != "" {
		if len(part) > fingerprintAnswerLimit-s.text.Len() {
			s.problem = "response_too_large"
			return
		}
		s.text.WriteString(part)
		// A last digit can still be continued by the next SSE delta (3 -> 355).
		// Do not count it until a delimiter or a normal final response arrives.
		if s.expected > 0 && s.text.Len() >= s.expected*2 {
			complete := strings.TrimRight(s.text.String(), "0123456789")
			if numbers := lmfpd.ParseNumbers(complete); len(numbers) >= s.expected {
				var out strings.Builder
				for i, n := range numbers[:s.expected] {
					if i > 0 {
						out.WriteByte(' ')
					}
					out.WriteString(strconv.Itoa(n))
				}
				s.capped = out.String()
				return
			}
		}
	}
	// Retain only answer and terminal events for natural completions below
	// the cap. The established decoder handles snapshots and usage accounting.
	// Include the event envelope and data prefixes in the retained byte limit.
	if len(data)+len(kind)+16+6*bytes.Count(data, []byte("\n")) > fingerprintFrameLimit-s.kept.Len() {
		s.problem = "response_too_large"
		return
	}
	s.kept.WriteString("event: ")
	s.kept.WriteString(kind)
	s.kept.WriteString("\ndata: ")
	// Frame JSON may span several SSE data lines.
	s.kept.Write(bytes.ReplaceAll(data, []byte("\n"), []byte("\ndata: ")))
	s.kept.WriteString("\n\n")
}

func (s *fingerprintSample) finish() {
	if s.mode == 's' && !s.stopped() {
		s.frame.Write(s.line.Bytes())
		s.line.Reset()
		s.consumeFrame()
	}
}

func (s *fingerprintSample) result(interpret func(string) IntelligencePoint) IntelligencePoint {
	s.finish()
	if s.problem != "" {
		return IntelligencePoint{Status: "red", Detail: s.problem}
	}
	if s.capped != "" {
		return interpret(s.capped)
	}
	if s.queued && !s.ended {
		return IntelligencePoint{Status: "red", Detail: "stream_incomplete"}
	}
	return interpretIntelligenceStream(s.kept.String(), func(text string) IntelligencePoint {
		if len(text) > fingerprintAnswerLimit {
			return IntelligencePoint{Status: "red", Detail: "response_too_large"}
		}
		return interpret(text)
	})
}

func readFingerprintSample(body io.Reader, path, contentType string, expected int, firstByte func()) (userTestAttempt, error) {
	s := fingerprintSample{path: path, expected: expected, firstByte: firstByte}
	buf := make([]byte, 32<<10)
	for !s.stopped() {
		n, err := body.Read(buf)
		s.feed(buf[:n], contentType)
		if err != nil {
			if err != io.EOF && !s.stopped() {
				return userTestAttempt{}, err
			}
			break
		}
	}
	s.finish()
	if s.problem != "" {
		return userTestAttempt{}, errors.New(s.problem)
	}
	if s.capped != "" {
		return userTestAttempt{Answer: s.capped}, nil
	}
	if s.mode == 's' {
		contentType = "text/event-stream"
	} else {
		contentType = "application/json"
	}
	return readIntelligenceResponse(bytes.NewReader(s.kept.Bytes()), path, contentType)
}
