package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestFirecrawlSearchImagesSuccessAndDedup(t *testing.T) {
	var gotBody firecrawlImageSearchBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data": map[string]any{
				"images": []map[string]any{
					{"title": "Logo", "imageUrl": "https://cdn.example/logo.png", "imageWidth": 1200, "imageHeight": 630, "url": "https://example.com"},
					{"title": "Dup", "imageUrl": "https://cdn.example/logo.png", "imageWidth": 1200, "imageHeight": 630, "url": "https://example.com/2"},
					{"title": "Empty", "imageUrl": "   ", "url": "https://example.com/empty"},
					{"title": "Diagram", "imageUrl": "https://cdn.example/diag.webp", "imageWidth": 800, "imageHeight": 600, "url": "https://example.com/docs"},
				},
			},
		})
	}))
	defer srv.Close()

	fc := NewFirecrawl(config.FirecrawlConfig{Enabled: true, APIKeys: []string{"fc-test-key-1"}, BaseURL: srv.URL}, srv.Client(), time.Minute)
	if !slices.Contains(fc.Status().Supports, "image_search") {
		t.Fatalf("expected image_search in Firecrawl supports: %+v", fc.Status().Supports)
	}

	resp, err := fc.SearchImages(context.Background(), ImageSearchRequest{Query: "firecrawl logo", Count: 5})
	if err != nil {
		t.Fatalf("SearchImages failed: %v", err)
	}
	if !slices.Equal(gotBody.Sources, []string{"images"}) || gotBody.Limit != 5 || gotBody.Query != "firecrawl logo" {
		t.Fatalf("unexpected request body: %+v", gotBody)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 deduplicated results, got %+v", resp.Results)
	}
	if resp.Results[0].ImageURL != "https://cdn.example/logo.png" || resp.Results[0].Width != 1200 || resp.Results[0].Height != 630 || resp.Results[0].SourceURL != "https://example.com" {
		t.Fatalf("unexpected first image: %+v", resp.Results[0])
	}
	if resp.Results[1].ImageURL != "https://cdn.example/diag.webp" {
		t.Fatalf("unexpected second image: %+v", resp.Results[1])
	}
}

func TestFirecrawlSearchImagesKeyRotationAndCancelNoCooldown(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"data": map[string]any{
				"images": []map[string]any{{"title": "OK", "imageUrl": "https://img.example/ok.png"}},
			},
		})
	}))
	defer srv.Close()

	fc := NewFirecrawl(config.FirecrawlConfig{Enabled: true, APIKeys: []string{"fc-k1", "fc-k2"}, KeyStrategy: "ordered", BaseURL: srv.URL}, srv.Client(), time.Minute)
	resp, err := fc.SearchImages(context.Background(), ImageSearchRequest{Query: "cats", Count: 2})
	if err != nil || len(resp.Results) != 1 {
		t.Fatalf("expected rotation success, got resp=%+v err=%v", resp, err)
	}

	// Canceled request must not cool down keys.
	release := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		slowSrv.Close()
	}()
	fcSlow := NewFirecrawl(config.FirecrawlConfig{Enabled: true, APIKeys: []string{"fc-c1", "fc-c2"}, BaseURL: slowSrv.URL}, slowSrv.Client(), time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := fcSlow.SearchImages(ctx, ImageSearchRequest{Query: "slow"}); err == nil {
		t.Fatal("expected timeout error")
	}
	if healthy, total, _ := fcSlow.Headroom(); healthy != 2 || total != 2 {
		t.Fatalf("canceled SearchImages cooled keys: healthy=%d total=%d", healthy, total)
	}
}

func TestSearXNGSearchImagesSuccessAndResolutionParsing(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{
					"title":         "Sunset",
					"url":           "https://photos.example/sunset",
					"img_src":       "https://cdn.example/sunset.jpg",
					"thumbnail_src": "https://cdn.example/sunset-thumb.jpg",
					"resolution":    "1920x1080",
				},
				{
					"title":      "Unicode Multiply",
					"url":        "https://photos.example/2",
					"img_src":    "https://cdn.example/2.png",
					"thumbnail":  "https://cdn.example/2-thumb.png",
					"resolution": "800 × 600",
				},
				{
					"title":   "Bad Scheme",
					"img_src": "javascript:alert(1)",
				},
			},
		})
	}))
	defer srv.Close()

	sx := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: srv.URL, SafeSearch: 1}, srv.Client())
	if !slices.Contains(sx.Status().Supports, "image_search") {
		t.Fatalf("expected image_search in SearXNG supports: %+v", sx.Status().Supports)
	}

	resp, err := sx.SearchImages(context.Background(), ImageSearchRequest{Query: "sunset", Count: 5, Region: "zh-CN", SafeSearch: "strict"})
	if err != nil {
		t.Fatalf("SearXNG SearchImages failed: %v", err)
	}
	if !strings.Contains(gotQuery, "categories=images") || !strings.Contains(gotQuery, "format=json") || !strings.Contains(gotQuery, "language=zh-CN") || !strings.Contains(gotQuery, "safesearch=2") {
		t.Fatalf("unexpected SearXNG image query params: %s", gotQuery)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 valid image results, got %+v", resp.Results)
	}
	if resp.Results[0].Width != 1920 || resp.Results[0].Height != 1080 || resp.Results[0].ThumbnailURL != "https://cdn.example/sunset-thumb.jpg" {
		t.Fatalf("unexpected first SearXNG image: %+v", resp.Results[0])
	}
	if resp.Results[1].Width != 800 || resp.Results[1].Height != 600 || resp.Results[1].ThumbnailURL != "https://cdn.example/2-thumb.png" {
		t.Fatalf("unexpected second SearXNG image: %+v", resp.Results[1])
	}
}

func TestSearXNGSearchImagesUnresponsiveEnginesReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results":              []any{},
			"unresponsive_engines": [][]string{{"bing images", "timeout"}},
		})
	}))
	defer srv.Close()

	sx := NewSearXNG(config.SearXNGConfig{Enabled: true, BaseURL: srv.URL}, srv.Client())
	if _, err := sx.SearchImages(context.Background(), ImageSearchRequest{Query: "cats"}); err == nil {
		t.Fatal("expected unresponsive engines error")
	}
}

func TestDoubaoSearchImagesSuccessCountCapAndValidation(t *testing.T) {
	var gotBody doubaoImageSearchBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Result": map[string]any{
				"ImageResults": []map[string]any{
					{
						"Title": "颐和园秋景",
						"Url":   "https://news.example/yhy",
						"Image": map[string]any{
							"Url":    "https://img.byteimg.example/1.jpg",
							"Width":  1024,
							"Height": 768,
						},
					},
					{
						"Title": "",
						"Url":   "",
						"Image": map[string]any{
							"Url":      "https://img.byteimg.example/2.jpg",
							"Width":    600,
							"Height":   400,
							"Features": map[string]any{"Description": "十七孔桥实拍图"},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	db := NewDoubao(config.DoubaoConfig{Enabled: true, APIKeys: []string{"db-key-1"}, BaseURL: srv.URL}, srv.Client(), time.Minute)
	if !slices.Contains(db.Status().Supports, "image_search") {
		t.Fatalf("expected image_search in Doubao supports: %+v", db.Status().Supports)
	}

	resp, err := db.SearchImages(context.Background(), ImageSearchRequest{Query: "颐和园", Count: 12})
	if err != nil {
		t.Fatalf("Doubao SearchImages failed: %v", err)
	}
	if gotBody.SearchType != "image" || gotBody.Count != 5 || gotBody.Query != "颐和园" {
		t.Fatalf("unexpected Doubao image body: %+v", gotBody)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("expected 2 results, got %+v", resp.Results)
	}
	if resp.Results[0].ImageURL != "https://img.byteimg.example/1.jpg" || resp.Results[0].Width != 1024 || resp.Results[0].SourceURL != "https://news.example/yhy" {
		t.Fatalf("unexpected first Doubao image: %+v", resp.Results[0])
	}
	if resp.Results[1].Title != "十七孔桥实拍图" {
		t.Fatalf("expected Features.Description title fallback, got %+v", resp.Results[1])
	}

	// Reject queries over 100 runes cleanly as request error.
	if _, err := db.SearchImages(context.Background(), ImageSearchRequest{Query: strings.Repeat("图", 101)}); err == nil {
		t.Fatal("expected error for >100 rune Doubao image query")
	}
}
