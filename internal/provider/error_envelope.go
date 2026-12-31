package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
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
		if ok && meaningfulErrorValue(value) {
			return true
		}
	}
	code := normalizedJSONValue(envelope["code"])
	message := strings.TrimSpace(normalizedJSONValue(envelope["message"]))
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

func meaningfulErrorValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return true
	}
	switch typed := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(typed) != ""
	case bool:
		return typed
	case json.Number:
		return typed.String() != "0"
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	default:
		return true
	}
}

func normalizedJSONValue(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	case json.Number:
		return typed.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}
