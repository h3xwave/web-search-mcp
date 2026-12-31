package provider

import "testing"

func TestProviderResponseBodyLooksLikeError(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{
		{`{"error":null}`, false},
		{`{"error":""}`, false},
		{`{"errors":[]}`, false},
		{`{"detail":{}}`, false},
		{`{"code":0,"message":"ok"}`, false},
		{`{"code":200,"message":"ok"}`, false},
		{`{"message":"ok","results":[]}`, false},
		{`{"code":40001,"message":"quota"}`, true},
		{`{"code":"E_QUOTA","message":"quota"}`, true},
		{`{"status":"error","message":"failed"}`, true},
	}
	for _, test := range tests {
		if got := providerResponseBodyLooksLikeError([]byte(test.raw)); got != test.want {
			t.Errorf("providerResponseBodyLooksLikeError(%s) = %v, want %v", test.raw, got, test.want)
		}
	}
}

func TestClassifyProviderResponseErrorServerCodesAndLegitimateBusinessCodes(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		wantError bool
		wantRetry bool
		wantCode  int
	}{
		{`{"code":500,"message":"internal error"}`, true, true, 500},
		{`{"code":503,"message":"busy"}`, true, true, 503},
		{`{"code":1,"results":[{"url":"https://example.com"}]}`, false, false, 0},
		{`{"code":"E_INTERNAL","message":"internal error"}`, true, true, 502},
		{`{"code":432,"message":"quota exceeded"}`, true, true, 429},
		{`{"code":434,"message":"provider error"}`, true, true, 429},
	} {
		policy, ok := classifyProviderResponseError([]byte(tc.raw))
		if ok != tc.wantError || (ok && (policy.Retryable != tc.wantRetry || policy.Status != tc.wantCode)) {
			t.Errorf("%s => ok=%v policy=%+v, want ok=%v retry=%v status=%d", tc.raw, ok, policy, tc.wantError, tc.wantRetry, tc.wantCode)
		}
	}
}

func TestClassifyProviderResponseErrorScopesRequestFailures(t *testing.T) {
	policy, ok := classifyProviderResponseError([]byte(`{"error":"bad query"}`))
	if !ok || policy.Scope != ErrorScopeRequest || policy.Retryable || policy.Status != 400 {
		t.Fatalf("unexpected request policy: %+v ok=%v", policy, ok)
	}
	policy, ok = classifyProviderResponseError([]byte(`{"code":429,"message":"rate limited"}`))
	if !ok || policy.Scope != ErrorScopeProvider || !policy.Retryable || policy.Status != 429 {
		t.Fatalf("unexpected rate-limit policy: %+v ok=%v", policy, ok)
	}
}
