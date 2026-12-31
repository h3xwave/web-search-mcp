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
