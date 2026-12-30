package provider

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestCancellationDoesNotCoolDownKeys(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	client := &http.Client{Timeout: 5 * time.Second}

	t.Run("keenable_search_and_fetch", func(t *testing.T) {
		k := NewKeenable(config.KeenableConfig{
			Enabled: true,
			BaseURL: slowSrv.URL,
			APIKeys: []string{"keen_key_1", "keen_key_2"},
		}, client)

		ctx1, cancel1 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel1()
		if _, err := k.Search(ctx1, SearchRequest{Query: "timeout test", Count: 3}); err == nil {
			t.Fatalf("expected timeout error on keenable Search")
		}
		if healthy, total, _ := k.Headroom(); healthy != 2 || total != 2 {
			t.Fatalf("keenable Search cancel cooled down keys: healthy=%d total=%d status=%+v", healthy, total, k.Status().Keys)
		}

		ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel2()
		if _, err := k.Fetch(ctx2, FetchRequest{URL: "https://example.com"}); err == nil {
			t.Fatalf("expected timeout error on keenable Fetch")
		}
		if healthy, total, _ := k.Headroom(); healthy != 2 || total != 2 {
			t.Fatalf("keenable Fetch cancel cooled down keys: healthy=%d total=%d status=%+v", healthy, total, k.Status().Keys)
		}
	})

	t.Run("tavily_search_fetch_and_images", func(t *testing.T) {
		tv := NewTavily(config.TavilyConfig{
			Enabled: true,
			BaseURL: slowSrv.URL,
			APIKeys: []string{"tvly-key-1", "tvly-key-2"},
		}, client)

		ctx1, cancel1 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel1()
		if _, err := tv.Search(ctx1, SearchRequest{Query: "timeout test", Count: 3}); err == nil {
			t.Fatalf("expected timeout error on tavily Search")
		}
		if healthy, total, _ := tv.Headroom(); healthy != 2 || total != 2 {
			t.Fatalf("tavily Search cancel cooled down keys: healthy=%d total=%d status=%+v", healthy, total, tv.Status().Keys)
		}

		ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel2()
		if _, err := tv.Fetch(ctx2, FetchRequest{URL: "https://example.com"}); err == nil {
			t.Fatalf("expected timeout error on tavily Fetch")
		}
		if healthy, total, _ := tv.Headroom(); healthy != 2 || total != 2 {
			t.Fatalf("tavily Fetch cancel cooled down keys: healthy=%d total=%d status=%+v", healthy, total, tv.Status().Keys)
		}

		ctx3, cancel3 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel3()
		if _, err := tv.SearchImages(ctx3, ImageSearchRequest{Query: "gopher", Count: 2}); err == nil {
			t.Fatalf("expected timeout error on tavily SearchImages")
		}
		if healthy, total, _ := tv.Headroom(); healthy != 2 || total != 2 {
			t.Fatalf("tavily SearchImages cancel cooled down keys: healthy=%d total=%d status=%+v", healthy, total, tv.Status().Keys)
		}
	})

	t.Run("zhihu_search", func(t *testing.T) {
		zh := NewZhihuGlobal(config.ZhihuConfig{
			Enabled:       true,
			BaseURL:       slowSrv.URL,
			AccessSecrets: []string{"zh-secret-1", "zh-secret-2"},
		}, client, time.Hour)

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if _, err := zh.Search(ctx, SearchRequest{Query: "超时测试", Count: 3}); err == nil {
			t.Fatalf("expected timeout error on zhihu Search")
		}
		if healthy, total, _ := zh.Headroom(); healthy != 2 || total != 2 {
			t.Fatalf("zhihu Search cancel cooled down keys: healthy=%d total=%d status=%+v", healthy, total, zh.Status().Keys)
		}
	})
}

func TestCorruptHTTP200AndBodyLimitDoNotCoolDownKeys(t *testing.T) {
	var hits atomic.Int64
	corruptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"broken":`))
	}))
	defer corruptSrv.Close()

	client := &http.Client{Timeout: 5 * time.Second}

	k := NewKeenable(config.KeenableConfig{
		Enabled: true,
		BaseURL: corruptSrv.URL,
		APIKeys: []string{"keen_k1", "keen_k2"},
	}, client)
	if _, err := k.Search(context.Background(), SearchRequest{Query: "q"}); err == nil {
		t.Fatalf("expected decode error")
	}
	if hits.Load() != 1 {
		t.Fatalf("corrupt HTTP 200 should not rotate across keys: hits=%d", hits.Load())
	}
	if healthy, total, _ := k.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("corrupt HTTP 200 must not cool down keys: healthy=%d total=%d", healthy, total)
	}

	hits.Store(0)
	tv := NewTavily(config.TavilyConfig{
		Enabled: true,
		BaseURL: corruptSrv.URL,
		APIKeys: []string{"tvly_k1", "tvly_k2"},
	}, client)
	if _, err := tv.Search(context.Background(), SearchRequest{Query: "q"}); err == nil {
		t.Fatalf("expected decode error")
	}
	if hits.Load() != 1 {
		t.Fatalf("tavily corrupt HTTP 200 should not rotate across keys: hits=%d", hits.Load())
	}
	if healthy, total, _ := tv.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("tavily corrupt HTTP 200 must not cool down keys: healthy=%d total=%d", healthy, total)
	}

	// ReadBodyLimited detects overflow beyond maxBytes via ErrResponseTooLarge instead of silently truncating.
	if got, err := ReadBodyLimited(bytes.NewReader([]byte("12345")), 5); err != nil || string(got) != "12345" {
		t.Fatalf("expected exact-limit read to succeed, got %q err=%v", got, err)
	}
	if _, err := ReadBodyLimited(bytes.NewReader([]byte("123456")), 5); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}
	// NewResponseError does not rotate/cool down keys, yet still counts as a provider fault for router stats.
	respErr := NewResponseError("keenable", "corrupt body", nil)
	if respErr.IsRetryable() || !IsProviderFault(respErr) {
		t.Fatalf("NewResponseError policy mismatch: retryable=%v fault=%v", respErr.IsRetryable(), IsProviderFault(respErr))
	}
}
