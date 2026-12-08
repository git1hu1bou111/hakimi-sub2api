//go:build unit

package handler

// Reference implementation using a full input decode, based on 175e7fb and
// updated for the v0.2.28 agent context and heartbeat wire behavior.
// openai_page_context.go SHA256 before modification:
// A1D20A57C80F05D7F8A96A9E52D243A5CF5DFF934A4C465DC223C7A1AF51DD56
import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func legacyCodexNormalizeUntrustedContext(body []byte) ([]byte, bool) {
	if !hasUniqueJSONMembers(body) {
		return body, false
	}
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil {
		return body, false
	}
	var input []json.RawMessage
	if json.Unmarshal(request["input"], &input) != nil {
		return body, false
	}
	changed := false
	for i, raw := range input {
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil {
			continue
		}
		readString := func(key string) string {
			var value string
			_ = json.Unmarshal(item[key], &value)
			return value
		}
		if readString("type") != "function_call_output" || readString("namespace") != "agent" {
			continue
		}
		if callID, exists := item["call_id"]; exists {
			var value string
			if bytes.Equal(bytes.TrimSpace(callID), []byte("null")) || json.Unmarshal(callID, &value) != nil || strings.TrimSpace(value) != "" {
				continue
			}
		}
		name := readString("name")
		var output *string
		if json.Unmarshal(item["output"], &output) != nil || output == nil {
			continue
		}
		tag := name
		if knownCodexUntrustedContextName(name) {
			if !legacyCodexValidUntrustedContext(name, *output) {
				continue
			}
		} else if !codexContextTagName.MatchString(name) {
			tag = "agent_context"
		}
		text := "<external_" + tag + ">" + *output + "</external_" + tag + ">"
		if validCodexPageContext(name, *output) {
			text = "<external_" + name + ">\n" + *output + "\n</external_" + name + ">"
		}
		message := map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]string{{
				"type": "input_text",
				"text": text,
			}},
		}
		encoded, err := json.Marshal(message)
		if err != nil {
			return body, false
		}
		input[i] = encoded
		changed = true
	}
	if !changed {
		return body, false
	}
	encodedInput, err := json.Marshal(input)
	if err != nil {
		return body, false
	}
	request["input"] = encodedInput
	encoded, err := json.Marshal(request)
	if err != nil {
		return body, false
	}
	return encoded, true
}

func legacyCodexValidUntrustedContext(name, output string) bool {
	switch name {
	case "thread_hint":
		return codexThreadHint.MatchString(output)
	case "browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "ide_context":
		return strings.TrimSpace(output) != ""
	case "untrusted_content":
		// Codex's fallback for an unnamed context source can carry any text, including an empty value.
		return true
	case "proposed_plan":
		// Codex splits an approved plan by byte length, so a chunk can be all whitespace.
		return output != ""
	default:
		return validCodexPageContext(name, output)
	}
}

func legacyCodexMayContainCallOutputCandidate(body []byte, toolNames ...string) bool {
	if !service.JSONMayEscapePlainASCII(body) && !containsCodexCallOutputLiterals(body, toolNames) {
		return false
	}
	return service.ResponsesInputHasFunctionCallOutputNamed(body, toolNames...)
}

func legacyCodexNormalizeAutomation(body []byte) ([]byte, bool) {
	if !legacyCodexMayContainCallOutputCandidate(body, "automation_update") {
		return body, false
	}
	return normalizeCodexCallOutputBootstrap(body, isCodexAutomationCandidate, true)
}

func legacyCodexNormalizeDelegation(body []byte) ([]byte, bool) {
	if !legacyCodexMayContainCallOutputCandidate(body, "create_thread", "send_message_to_thread") {
		return body, false
	}
	return normalizeCodexCallOutputBootstrap(body, isCodexDelegationCandidate, true)
}
