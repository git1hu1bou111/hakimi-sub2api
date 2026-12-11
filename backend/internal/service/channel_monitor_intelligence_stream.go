package service

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
)

// Limit the response while Forward is writing it. A long reasoning stream
// should stop its upstream request as soon as the probe's byte budget is spent.
type intelligenceStreamRecorder struct {
	*httptest.ResponseRecorder
	cancel   context.CancelFunc
	tooLarge bool
}

func (r *intelligenceStreamRecorder) fits(n int) bool {
	if !r.tooLarge && n > (1<<20)-r.Body.Len() {
		r.tooLarge = true
		r.cancel()
	}
	return !r.tooLarge
}

func (r *intelligenceStreamRecorder) Write(p []byte) (int, error) {
	if !r.fits(len(p)) {
		return len(p), nil
	}
	return r.ResponseRecorder.Write(p)
}

func (r *intelligenceStreamRecorder) WriteString(s string) (int, error) {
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
		part.text.Reset()
		part.text.WriteString(frame.Text)
		part.done = true
	} else {
		part.text.WriteString(frame.Delta)
	}
}

func classifyIntelligenceStream(body string) IntelligencePoint {
	return interpretIntelligenceStream(body, classifyIntelligenceText)
}

func interpretIntelligenceStream(body string, interpret func(string) IntelligencePoint) IntelligencePoint {
	items := make(map[int]*intelligenceStreamItem)
	var completed *intelligenceResponse
	var problem string
	forEachOpenAISSEFrame(body, func(eventType string, data []byte) {
		if problem != "" {
			return
		}
		var frame intelligenceStreamFrame
		if json.Unmarshal(data, &frame) != nil {
			problem = "invalid_response"
			return
		}
		switch eventType {
		case "response.completed", "response.done":
			if frame.Response == nil || completed != nil {
				problem = "invalid_response"
			}
			completed = frame.Response
		case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
			problem = "response_error"
		case "response.output_text.delta", "response.output_text.done", "response.output_item.done":
			if completed != nil || frame.OutputIndex < 0 || frame.ContentIndex < 0 {
				problem = "invalid_response"
				return
			}
			item := items[frame.OutputIndex]
			if item == nil {
				item = &intelligenceStreamItem{parts: make(map[int]*intelligenceTextPart)}
				items[frame.OutputIndex] = item
			}
			item.observe(eventType, &frame)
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
		return IntelligencePoint{Status: "red", Detail: "invalid_response"}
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
