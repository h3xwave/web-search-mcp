package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type responseEnvelopePolicy struct {
	Message   string
	Scope     ErrorScope
	Retryable bool
	Status    int
}

func classifyProviderResponseError(raw []byte) (responseEnvelopePolicy, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return responseEnvelopePolicy{}, false
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(trimmed, &envelope) != nil {
		return responseEnvelopePolicy{}, false
	}
	message := strings.TrimSpace(normalizedJSONValue(envelope["message"]))
	code := strings.ToLower(strings.TrimSpace(normalizedJSONValue(envelope["code"])))
	status := strings.ToLower(strings.TrimSpace(normalizedJSONValue(envelope["status"])))
	meaningful := false
	for _, key := range []string{"error", "errors", "detail"} {
		if value, ok := envelope[key]; ok && meaningfulErrorValue(value) {
			meaningful = true
			if message == "" {
				message = normalizedJSONValue(value)
			}
			break
		}
	}
	if status == "error" || status == "failed" || status == "failure" {
		meaningful = true
	}
	if !meaningful && !isNonSuccessEnvelopeCode(code) {
		return responseEnvelopePolicy{}, false
	}
	policy := responseEnvelopePolicy{Message: message, Scope: ErrorScopeRequest, Status: http.StatusBadRequest}
	switch code {
	case "401", "unauthorized":
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusUnauthorized
	case "402":
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusPaymentRequired
	case "403", "forbidden":
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusForbidden
	case "408":
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusRequestTimeout
	case "429", "rate_limit", "ratelimit":
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusTooManyRequests
	}
	if policy.Message == "" {
		policy.Message = "upstream returned an error response"
	}
	return policy, true
}

func isNonSuccessEnvelopeCode(code string) bool {
	if code == "" {
		return false
	}
	switch code {
	case "0", "200", "ok", "success", "00000":
		return false
	default:
		return true
	}
}

func providerResponseBodyLooksLikeError(raw []byte) bool {
	_, ok := classifyProviderResponseError(raw)
	return ok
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
