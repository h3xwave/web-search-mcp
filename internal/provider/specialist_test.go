package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/h3xwave/web-search-mcp/internal/config"
)

func TestSpecialistSupportsURL(t *testing.T) {
	spec := NewSpecialistFetcher(config.Default().Fetch, http.DefaultClient)

	supported := []string{
		"https://github.com/h3xwave/web-search-mcp/issues/42",
		"https://github.com/h3xwave/web-search-mcp/pull/31",
		"https://github.com/h3xwave/web-search-mcp/releases/tag/v0.5.4",
		"https://github.com/h3xwave/web-search-mcp/releases/latest",
		"https://stackoverflow.com/questions/123456/how-to-do-x",
		"https://unix.stackexchange.com/q/98765",
		"https://mathoverflow.net/questions/55555/example",
		"https://arxiv.org/abs/2305.10601v2",
		"https://arxiv.org/pdf/2305.10601.pdf",
		"https://arxiv.org/abs/hep-th/9901001",
		"https://en.wikipedia.org/wiki/Go_(programming_language)",
		"https://zh.m.wikipedia.org/wiki/Go",
	}
	for _, u := range supported {
		if !spec.SupportsURL(u) {
			t.Errorf("SupportsURL(%q) = false, want true", u)
		}
	}

	unsupported := []string{
		"https://github.com/h3xwave/web-search-mcp",
		"https://github.com/h3xwave/web-search-mcp/blob/main/README.md",
		"https://github.com/h3xwave/web-search-mcp/issues/notanumber",
		"https://github.com/../../releases/latest",
		"https://github.com/a/../issues/1",
		"https://github.com/org/repo/releases/tag/../v1",
		"https://github.com/-bad/repo/issues/1",
		"https://api.stackexchange.com/questions/123",
		"https://arxiv.org/html/2305.10601",
		"https://en.wikipedia.org/wiki/Special:Search",
		"https://www.wikipedia.org/wiki/Test",
		"https://example.com/article",
		"ftp://github.com/a/b/issues/1",
	}
	for _, u := range unsupported {
		if spec.SupportsURL(u) {
			t.Errorf("SupportsURL(%q) = true, want false", u)
		}
	}

	off := false
	cfgOff := config.Default().Fetch
	cfgOff.Specialists = &off
	specOff := NewSpecialistFetcher(cfgOff, http.DefaultClient)
	if specOff.Configured() || specOff.SupportsURL("https://github.com/a/b/issues/1") {
		t.Fatal("disabled specialist fetcher must not report configured or supported")
	}
}

func TestSpecialistGitHubPRAndRelease(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/org/repo/issues/12":
			_, _ = w.Write([]byte(`{
				"number": 12,
				"title": "Fix race condition",
				"state": "closed",
				"html_url": "https://github.com/org/repo/pull/12",
				"body": "Fixes mutex lock order.",
				"created_at": "2026-12-01T10:00:00Z",
				"updated_at": "2026-12-02T10:00:00Z",
				"comments": 1,
				"user": {"login": "alice"},
				"labels": [{"name": "bug"}],
				"pull_request": {"merged_at": "2026-12-02T09:00:00Z"}
			}`))
		case "/repos/org/repo/pulls/12":
			_, _ = w.Write([]byte(`{
				"merged": true,
				"additions": 42,
				"deletions": 7,
				"changed_files": 3,
				"base": {"ref": "main"},
				"head": {"ref": "fix/race"}
			}`))
		case "/repos/org/repo/issues/12/comments":
			_, _ = w.Write([]byte(`[{"user":{"login":"bob"},"created_at":"2026-12-02T08:00:00Z","body":"LGTM!"}]`))
		case "/repos/org/repo/releases/tags/v1.2.3":
			_, _ = w.Write([]byte(`{
				"tag_name": "v1.2.3",
				"name": "Release 1.2.3",
				"html_url": "https://github.com/org/repo/releases/tag/v1.2.3",
				"body": "- Added feature X",
				"published_at": "2026-12-10T00:00:00Z",
				"author": {"login": "release-bot"},
				"assets": [{"name": "app-linux-arm64.tar.gz", "size": 1024}]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default().Fetch
	cfg.GitHubToken = "ghp_testtoken"
	spec := NewSpecialistFetcherWithBases(cfg, srv.Client(), SpecialistBases{GitHub: srv.URL})

	prResp, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://github.com/org/repo/pull/12"})
	if err != nil {
		t.Fatalf("Fetch PR failed: %v", err)
	}
	if seenAuth != "Bearer ghp_testtoken" {
		t.Fatalf("expected GitHub Authorization header, got %q", seenAuth)
	}
	if prResp.Provider != "specialist" || prResp.SourceType != "github_pr" {
		t.Fatalf("unexpected provider/source_type: %+v", prResp)
	}
	for _, want := range []string{"Fix race condition", "State: merged", "Branch: fix/race -> main", "Diff: 3 files (+42 / -7)", "LGTM!"} {
		if !strings.Contains(prResp.Content, want) {
			t.Errorf("PR markdown missing %q:\n%s", want, prResp.Content)
		}
	}

	relResp, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://github.com/org/repo/releases/tag/v1.2.3"})
	if err != nil {
		t.Fatalf("Fetch Release failed: %v", err)
	}
	if relResp.SourceType != "github_release" || !strings.Contains(relResp.Content, "app-linux-arm64.tar.gz") {
		t.Fatalf("unexpected release response: %+v", relResp)
	}
}

func TestSpecialistStackExchangeArXivWikipedia(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/se/questions/99/answers"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[
				{"answer_id":1,"body":"<p>Higher score but not accepted</p>","score":200,"is_accepted":false,"creation_date":1700000100,"owner":{"display_name":"Carol"}},
				{"answer_id":2,"body":"<p>Accepted solution with <code>go test</code></p>","score":50,"is_accepted":true,"creation_date":1700000200,"owner":{"display_name":"Dan"}}
			]}`))
		case strings.HasPrefix(r.URL.Path, "/se/questions/99"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{
				"question_id":99,"title":"How to run &quot;go test&quot;?","body":"<p>Question body</p>",
				"link":"https://stackoverflow.com/questions/99","score":15,"answer_count":2,"is_answered":true,
				"creation_date":1700000000,"tags":["go","testing"],"owner":{"display_name":"Alice"}
			}]}`))
		case r.URL.Path == "/arxiv":
			w.Header().Set("Content-Type", "application/atom+xml")
			if r.URL.Query().Get("id_list") == "0000.00000" {
				_, _ = w.Write([]byte(`<?xml version="1.0"?><feed><entry><title>Error</title><summary>bad id</summary></entry></feed>`))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/abs/2305.10601v2</id>
    <title>Tree of Thoughts: Deliberate Problem Solving</title>
    <summary>We introduce Tree of Thoughts for language models.</summary>
    <published>2023-05-17T17:00:00Z</published>
    <updated>2023-12-03T12:00:00Z</updated>
    <author><name>Shunyu Yao</name></author>
    <category term="cs.CL"/>
    <link title="pdf" href="http://arxiv.org/pdf/2305.10601v2" type="application/pdf"/>
  </entry>
</feed>`))
		case r.URL.Path == "/w/api.php":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"query":{"pages":[{"title":"Go (programming language)","extract":"Go is a statically typed language.\n\n== History ==\nDesigned at Google.\n\n=== Early releases ===\nVersion 1.0."}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	spec := NewSpecialistFetcherWithBases(config.Default().Fetch, srv.Client(), SpecialistBases{
		StackExchange: srv.URL + "/se",
		ArXiv:         srv.URL + "/arxiv",
		WikipediaHost: srv.URL,
	})

	// StackExchange: accepted answer comes before higher-scored unaccepted answer.
	seResp, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://stackoverflow.com/questions/99/how-to-run-go-test"})
	if err != nil {
		t.Fatalf("Fetch StackExchange failed: %v", err)
	}
	if seResp.SourceType != "stackexchange" || seResp.Title != `How to run "go test"?` {
		t.Fatalf("unexpected SE metadata: %+v", seResp)
	}
	acceptedIdx := strings.Index(seResp.Content, "[Accepted]")
	otherIdx := strings.Index(seResp.Content, "Higher score")
	if acceptedIdx < 0 || otherIdx < 0 || acceptedIdx > otherIdx {
		t.Fatalf("expected accepted answer first:\n%s", seResp.Content)
	}

	// arXiv valid + error entry rejected.
	axResp, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://arxiv.org/pdf/2305.10601v2.pdf"})
	if err != nil {
		t.Fatalf("Fetch arXiv failed: %v", err)
	}
	if axResp.SourceType != "arxiv" || !strings.Contains(axResp.Content, "Shunyu Yao") || !strings.Contains(axResp.Content, "Tree of Thoughts") {
		t.Fatalf("unexpected arXiv response: %+v", axResp)
	}
	if _, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://arxiv.org/abs/0000.00000"}); err == nil || IsProviderFault(err) {
		t.Fatalf("invalid arXiv entry should return non-provider-fault target error, got %v", err)
	}

	// Wikipedia converts MediaWiki headings to Markdown headings.
	wResp, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://en.wikipedia.org/wiki/Go_(programming_language)"})
	if err != nil {
		t.Fatalf("Fetch Wikipedia failed: %v", err)
	}
	if wResp.SourceType != "wikipedia" || !strings.Contains(wResp.Content, "## History") || !strings.Contains(wResp.Content, "### Early releases") {
		t.Fatalf("expected Markdown headings in Wikipedia extract:\n%s", wResp.Content)
	}
}

func TestJinaFetchRejectsHTTP200TargetErrorWarningWithoutCoolingKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"title":   "404 Not Found",
				"url":     "https://example.com/missing",
				"content": "Warning: Target URL returned error 404: Not Found\n\nPage does not exist.",
			},
		})
	}))
	defer srv.Close()

	cfg := config.JinaConfig{
		Enabled:       true,
		APIKeys:       []string{"jina_key_1", "jina_key_2"},
		KeyStrategy:   "smart",
		ReaderBaseURL: srv.URL,
	}
	j := NewJina(cfg, srv.Client(), time.Hour)
	_, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com/missing"})
	if err == nil {
		t.Fatal("expected error for Jina HTTP 200 Target URL 404 warning")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.EffectiveScope() != ErrorScopeTarget || apiErr.IsRetryable() {
		t.Fatalf("expected non-retryable ErrorScopeTarget, got %#v", err)
	}
	if IsProviderFault(err) {
		t.Fatalf("target warning should not count as Jina provider fault: %v", err)
	}
	healthy, total, _ := j.Headroom()
	if healthy != 2 || total != 2 {
		t.Fatalf("target warning must not cool Jina keys: healthy=%d total=%d", healthy, total)
	}
}

func TestSpecialistGETRateLimitIsProviderRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("rate limited"))
	}))
	defer srv.Close()

	spec := NewSpecialistFetcherWithBases(config.Default().Fetch, srv.Client(), SpecialistBases{GitHub: srv.URL})
	_, err := spec.doGET(context.Background(), srv.URL+"/limited", nil)
	if err == nil {
		t.Fatal("expected specialist 429 error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %T: %v", err, err)
	}
	if apiErr.EffectiveScope() != ErrorScopeProvider || !apiErr.IsRetryable() {
		t.Fatalf("429 must be a retryable provider fault, got %#v", apiErr)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter <= 0 {
		t.Fatalf("429 policy lost status/retry-after: %#v", apiErr)
	}
	if !IsProviderFault(err) {
		t.Fatalf("429 must count as provider fault: %v", err)
	}
}

func TestSpecialistGitHub403RateLimitAndTransportErrorsAreProviderFaults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rate-limited-403":
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		case "/private-403":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	spec := NewSpecialistFetcherWithBases(config.Default().Fetch, srv.Client(), SpecialistBases{GitHub: srv.URL})

	if _, err := spec.doGET(context.Background(), srv.URL+"/rate-limited-403", nil); err == nil || !IsProviderFault(err) {
		t.Fatalf("GitHub 403 with X-RateLimit-Remaining=0 must count as provider fault, got %v", err)
	}
	if _, err := spec.doGET(context.Background(), srv.URL+"/private-403", nil); err == nil || IsProviderFault(err) {
		t.Fatalf("plain 403 without rate-limit headers must remain non-fault target error, got %v", err)
	}

	// Transport failure (closed server) must count as provider/transport fault.
	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedURL := closedSrv.URL
	closedSrv.Close()
	if _, err := spec.doGET(context.Background(), closedURL+"/unreachable", nil); err == nil || !IsProviderFault(err) {
		t.Fatalf("transport error must count as provider fault, got %v", err)
	}
}

func TestSpecialistStackExchangeFetchesAcceptedAnswerOutsideTopVotes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/se/questions/500":
			_, _ = w.Write([]byte(`{"items":[{
				"question_id":500,"title":"Deep question","body":"<p>Q</p>",
				"link":"https://stackoverflow.com/questions/500","score":10,"answer_count":6,
				"is_answered":true,"accepted_answer_id":999,"tags":["go"]
			}]}`))
		case "/se/questions/500/answers":
			_, _ = w.Write([]byte(`{"items":[
				{"answer_id":1,"body":"<p>Top 1</p>","score":50,"is_accepted":false},
				{"answer_id":2,"body":"<p>Top 2</p>","score":40,"is_accepted":false},
				{"answer_id":3,"body":"<p>Top 3</p>","score":30,"is_accepted":false},
				{"answer_id":4,"body":"<p>Top 4</p>","score":20,"is_accepted":false},
				{"answer_id":5,"body":"<p>Top 5</p>","score":10,"is_accepted":false}
			]}`))
		case "/se/answers/999":
			_, _ = w.Write([]byte(`{"items":[{"answer_id":999,"body":"<p>True accepted answer</p>","score":3,"is_accepted":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	spec := NewSpecialistFetcherWithBases(config.Default().Fetch, srv.Client(), SpecialistBases{StackExchange: srv.URL + "/se"})
	resp, err := spec.Fetch(context.Background(), FetchRequest{URL: "https://stackoverflow.com/questions/500"})
	if err != nil {
		t.Fatalf("Fetch StackExchange failed: %v", err)
	}
	if !strings.Contains(resp.Content, "True accepted answer") {
		t.Fatalf("accepted answer outside top 5 votes was omitted:\n%s", resp.Content)
	}
	if strings.Index(resp.Content, "True accepted answer") > strings.Index(resp.Content, "Top 1") {
		t.Fatalf("accepted answer must appear before top-voted unaccepted answer:\n%s", resp.Content)
	}
}

func TestJinaFetchRejectsDataWarningAndIgnoresInvalidStatusCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"title":   "Notice",
				"url":     "https://example.com/blocked",
				"warning": "Warning: Target URL returned error 403: Forbidden",
				"content": "Access denied",
			},
		})
	}))
	defer srv.Close()

	j := NewJina(config.JinaConfig{Enabled: true, APIKeys: []string{"k1"}, ReaderBaseURL: srv.URL}, srv.Client(), time.Hour)
	if _, err := j.Fetch(context.Background(), FetchRequest{URL: "https://example.com/blocked"}); err == nil {
		t.Fatal("expected error for Jina data.warning 403")
	}
	if _, _, ok := detectJinaTargetError("", "Warning: Target URL returned error 999: Fake"); ok {
		t.Fatal("status code 999 must not match valid 5xx range")
	}
}
