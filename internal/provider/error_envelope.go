package provider

import (
	"bytes"
	"encoding/json"
	"strings"
)

func providerResponseBodyLooksLikeError(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(trimmed, &envelope) != nil {
		return false
	}
	for _, key := range []string{"error", "errors", "detail"} {
		value, ok := envelope[key]
		if ok && len(bytes.TrimSpace(value)) > 0 && string(bytes.TrimSpace(value)) != "null" {
			return true
		}
	}
	var code string
	if value, ok := envelope["code"]; ok {
		_ = json.Unmarshal(value, &code)
	}
	var message string
	if value, ok := envelope["message"]; ok {
		_ = json.Unmarshal(value, &message)
	}
	var status string
	if value, ok := envelope["status"]; ok {
		_ = json.Unmarshal(value, &status)
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "error", "failed", "failure":
		return true
	}
	if code == "" || message == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "0", "200", "ok", "success":
		return false
	default:
		return true
	}
}
