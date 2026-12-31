package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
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
	if !meaningful && isSuccessEnvelopeCode(code) {
		return responseEnvelopePolicy{}, false
	}
	if !meaningful {
		if code == "" && message == "" {
			return responseEnvelopePolicy{}, false
		}
		if code == "" {
			if isTransientProviderMessage(message) {
				meaningful = true
			} else {
				return responseEnvelopePolicy{}, false
			}
		} else if n, err := strconv.Atoi(code); err == nil {
			if n < 400 {
				return responseEnvelopePolicy{}, false
			}
			meaningful = true
		} else if message == "" {
			return responseEnvelopePolicy{}, false
		} else {
			meaningful = true
		}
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
	case "432", "433", "434", "quota_exceeded", "quota_exhausted":
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusTooManyRequests
	}
	if n, err := strconv.Atoi(code); err == nil && n >= 500 && n <= 599 {
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, n
	}
	if !policy.Retryable && isTransientProviderMessage(message) {
		policy.Scope, policy.Retryable, policy.Status = ErrorScopeProvider, true, http.StatusBadGateway
	}
	if policy.Message == "" {
		policy.Message = "upstream returned an error response"
	}
	return policy, true
}

func isTransientProviderMessage(message string) bool {
	message = strings.ToLower(strings.TrimSpace(message))
	for _, marker := range []string{"internal error", "server error", "service unavailable", "temporarily unavailable", "gateway timeout", "upstream timeout"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func isSuccessEnvelopeCode(code string) bool {
	switch code {
	case "0", "200", "ok", "success", "00000":
		return true
	default:
		return false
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
