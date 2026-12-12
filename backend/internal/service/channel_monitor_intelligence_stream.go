package service

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
)

// Legacy probes buffer a small response. Fingerprints consume SSE as it
// arrives and cancel the pinned request when the sample is complete.
type intelligenceStreamRecorder struct {
	*httptest.ResponseRecorder
	cancel   context.CancelFunc
	tooLarge bool
	sample   *fingerprintSample
}

func (r *intelligenceStreamRecorder) fits(n int) bool {
	if !r.tooLarge && n > (1<<20)-r.Body.Len() {
		r.tooLarge = true
		r.cancel()
	}
	return !r.tooLarge
}

func (r *intelligenceStreamRecorder) Write(p []byte) (int, error) {
	if r.sample != nil {
		r.sample.feed(p, r.Header().Get("Content-Type"))
		if r.sample.stopped() {
			r.cancel()
		}
		return len(p), nil
	}
	if !r.fits(len(p)) {
		return len(p), nil
	}
	return r.ResponseRecorder.Write(p)
}

func (r *intelligenceStreamRecorder) WriteString(s string) (int, error) {
	if r.sample != nil {
		return r.Write([]byte(s))
	}
	if !r.fits(len(s)) {
		return len(s), nil
	}
	return r.ResponseRecorder.WriteString(s)
}

type intelligenceTextPart struct {
	text strings.Builder
	done bool
}

type intelligenceStreamItem struct {
	text  strings.Builder
	done  bool
	parts map[int]*intelligenceTextPart
}

type intelligenceStreamFrame struct {
	Response     *intelligenceResponse   `json:"response"`
	Item         *intelligenceOutputItem `json:"item"`
	OutputIndex  int                     `json:"output_index"`
	ContentIndex int                     `json:"content_index"`
	Text         string                  `json:"text"`
	Delta        string                  `json:"delta"`
}

func (item *intelligenceStreamItem) observe(eventType string, frame *intelligenceStreamFrame) {
	if item.done {
		return
	}
	if eventType == "response.output_item.done" {
		if frame.Item != nil {
			frame.Item.writeText(&item.text)
			// A message snapshot may omit its content. Keep the text already
			// received for that item, but never use deltas from non-assistant items.
			item.done = item.text.Len() > 0 || frame.Item.Type != "message" || frame.Item.Role != "assistant"
		}
		return
	}
	part := item.parts[frame.ContentIndex]
	if part == nil {
		part = &intelligenceTextPart{}
		item.parts[frame.ContentIndex] = part
	}
	if part.done {
		return
	}
	if eventType == "response.output_text.done" {
		if frame.Text != "" {
			part.text.Reset()
			part.text.WriteString(frame.Text)
		}
		part.done = true
	} else {
		part.text.WriteString(frame.Delta)
	}
}

func classifyIntelligenceStream(body string) IntelligencePoint {
	return interpretIntelligenceStream(body, classifyIntelligenceText)
}

// Distinguish an explicit queue wait from a timeout during generation.
// Never save provider text, queue identifiers or partial answers.
func intelligenceTimeoutReason(body string) string {
	queued, progress := false, false
	forEachOpenAISSEFrame(body, func(event string, _ []byte) {
		switch event {
		case "response.queued":
			queued = true
		case "response.in_progress", "response.output_text.delta", "response.output_item.added", "response.output_text.done", "response.completed", "response.done":
			progress = true
		}
	})
	if queued && !progress {
		return "queue_timeout"
	}
	return "timeout"
}

// Only decode fields belonging to this event. Providers also use "delta"
// for structured, non-text events. They must never become answer text.
func interpretIntelligenceStream(body string, interpret func(string) IntelligencePoint) IntelligencePoint {
	body = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), "\uFEFF"))
	issue := func(detail string) IntelligencePoint { return IntelligencePoint{Status: "red", Detail: detail} }
	if body == "" {
		return issue("empty_response")
	}
	if strings.HasPrefix(body, "{") {
		var r intelligenceResponse
		if json.Unmarshal([]byte(body), &r) != nil {
			return issue("invalid_response:json")
		}
		if r.Type != "" && r.Type != "response" {
			return issue("response_error")
		}
		text, why := r.answer()
		if why != "" {
			return issue(why)
		}
		if strings.TrimSpace(text) == "" {
			return issue("empty_response")
		}
		return interpret(text)
	}
	items := make(map[int]*intelligenceStreamItem)
	var completed *intelligenceResponse
	var problem string
	forEachOpenAISSEFrame(body, func(eventType string, data []byte) {
		if problem != "" {
			return
		}
		switch eventType {
		case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
			problem = "response_error"
		case "response.completed", "response.done":
			var frame struct {
				Response *intelligenceResponse `json:"response"`
				Error    json.RawMessage       `json:"error"`
			}
			if json.Unmarshal(data, &frame) != nil || frame.Response == nil {
				problem = "invalid_response:termination"
				return
			}
			if len(frame.Error) > 0 && string(frame.Error) != "null" {
				problem = "response_error"
				return
			}
			next := frame.Response
			if completed != nil {
				a, aErr := completed.answer()
				b, bErr := next.answer()
				if aErr != "" || bErr != "" {
					problem = "response_error"
					return
				}
				// A gateway can send both completed and done. Never combine two
				// different response IDs or accept conflicting terminal answers.
				if completed.ID != next.ID || (a != b && ((a != "" && b != "") || next.ID == "")) {
					problem = "invalid_response:conflicting_end"
					return
				}
				if b == "" {
					return
				}
			}
			completed = next
		case "response.output_text.delta", "response.output_text.done", "response.output_item.done":
			var frame intelligenceStreamFrame
			if json.Unmarshal(data, &frame) != nil {
				problem = "invalid_response:text_frame"
				return
			}
			if completed != nil || frame.OutputIndex < 0 || frame.ContentIndex < 0 {
				problem = "invalid_response:sequence"
				return
			}
			item := items[frame.OutputIndex]
			if item == nil {
				item = &intelligenceStreamItem{parts: make(map[int]*intelligenceTextPart)}
				items[frame.OutputIndex] = item
			}
			item.observe(eventType, &frame)
		case "ping", "keepalive", "heartbeat":
			return
		default:
			if string(data) == "ping" || string(data) == "[PING]" {
				return
			}
			if !json.Valid(data) {
				problem = "invalid_response:malformed_event"
				return
			}
			if eventType == "" {
				var unknown struct {
					Error json.RawMessage `json:"error"`
				}
				if json.Unmarshal(data, &unknown) != nil || (len(unknown.Error) > 0 && string(unknown.Error) != "null") {
					problem = "response_error"
				}
			}
		}
	})
	if problem != "" {
		return IntelligencePoint{Status: "red", Detail: problem}
	}
	if completed == nil {
		// A partial answer or [DONE] alone cannot establish response completion.
		if bodyHasSSEFraming([]byte(body)) {
			return IntelligencePoint{Status: "red", Detail: "stream_incomplete"}
		}
		return issue("invalid_response:unframed")
	}
	text, problem := completed.answer()
	if problem != "" {
		return IntelligencePoint{Status: "red", Detail: problem}
	}
	if strings.TrimSpace(text) == "" {
		var answer strings.Builder
		for _, index := range slices.Sorted(maps.Keys(items)) {
			item := items[index]
			if item.done {
				answer.WriteString(item.text.String())
				continue
			}
			for _, part := range slices.Sorted(maps.Keys(item.parts)) {
				answer.WriteString(item.parts[part].text.String())
			}
		}
		text = answer.String()
	}
	if strings.TrimSpace(text) == "" {
		return IntelligencePoint{Status: "red", Detail: "empty_response"}
	}
	return interpret(text)
}
