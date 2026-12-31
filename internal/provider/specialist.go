package provider

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"

	"github.com/h3xwave/web-search-mcp/internal/config"
	"github.com/h3xwave/web-search-mcp/internal/keypool"
	"github.com/h3xwave/web-search-mcp/internal/netutil"
)

const (
	specialistProviderName     = "specialist"
	specialistMaxResponseBytes = 4 << 20 // 4 MiB
	specialistMaxGHComments    = 30
	specialistMaxSEAnswers     = 5
)

var (
	digitsOnlyRe         = regexp.MustCompile(`^\d+$`)
	ghOwnerRe            = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	ghRepoRe             = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	seSubdomainRe        = regexp.MustCompile(`^[a-z0-9-]+$`)
	arxivModernIDRe      = regexp.MustCompile(`^\d{4}\.\d{4,5}(?:v\d+)?$`)
	arxivLegacyIDRe      = regexp.MustCompile(`^[a-z-]+(?:\.[A-Z]{2})?/\d{7}(?:v\d+)?$`)
	wikiLangRe           = regexp.MustCompile(`^[a-z]{2,12}(?:-[a-z0-9]{2,8})?$`)
	mediaWikiHeadingLine = regexp.MustCompile(`^(={2,6})\s*(.+?)\s*(={2,6})\s*$`)
)

// SpecialistBases overrides upstream public API base URLs (used in tests).
type SpecialistBases struct {
	GitHub        string
	StackExchange string
	ArXiv         string
	WikipediaHost string // optional override template/base for tests (e.g. http://127.0.0.1:12345)
}

// SpecialistFetcher extracts structured Markdown from public APIs for well-known
// technical and reference URLs (GitHub issues/PRs/releases, StackExchange Q&A,
// arXiv abstracts/PDFs, and Wikipedia articles) without consuming paid API quotas.
type SpecialistFetcher struct {
	cfg     config.FetchConfig
	client  *http.Client
	bases   SpecialistBases
	enabled bool
}

var (
	_ Fetcher    = (*SpecialistFetcher)(nil)
	_ URLMatcher = (*SpecialistFetcher)(nil)
)

// NewSpecialistFetcher creates a keyless structured specialist fetcher.
func NewSpecialistFetcher(cfg config.FetchConfig, client *http.Client) *SpecialistFetcher {
	return NewSpecialistFetcherWithBases(cfg, client, SpecialistBases{})
}

// NewSpecialistFetcherWithBases creates a specialist fetcher with custom API bases (for testing).
func NewSpecialistFetcherWithBases(cfg config.FetchConfig, client *http.Client, bases SpecialistBases) *SpecialistFetcher {
	if strings.TrimSpace(bases.GitHub) == "" {
		bases.GitHub = "https://api.github.com"
	}
	if strings.TrimSpace(bases.StackExchange) == "" {
		bases.StackExchange = "https://api.stackexchange.com/2.3"
	}
	if strings.TrimSpace(bases.ArXiv) == "" {
		bases.ArXiv = "https://export.arxiv.org/api/query"
	}
	return &SpecialistFetcher{
		cfg:     cfg,
		client:  client,
		bases:   bases,
		enabled: cfg.SpecialistsEnabled(),
	}
}

func (s *SpecialistFetcher) Name() string     { return specialistProviderName }
func (s *SpecialistFetcher) Configured() bool { return s.enabled }

func (s *SpecialistFetcher) Status() ProviderStatus {
	return ProviderStatus{
		Name:       specialistProviderName,
		Enabled:    s.enabled,
		Configured: s.enabled,
		Supports:   []string{"fetch"},
	}
}

// SupportsURL reports whether rawURL matches one of the keyless specialist extractors.
func (s *SpecialistFetcher) SupportsURL(rawURL string) bool {
	if !s.enabled {
		return false
	}
	_, ok := matchSpecialistTarget(rawURL)
	return ok
}

type specialistKind string

const (
	specGitHubIssue   specialistKind = "github_issue"
	specGitHubPR      specialistKind = "github_pr"
	specGitHubRelease specialistKind = "github_release"
	specStackExchange specialistKind = "stackexchange"
	specArXiv         specialistKind = "arxiv"
	specWikipedia     specialistKind = "wikipedia"
)

type specialistTarget struct {
	kind   specialistKind
	owner  string
	repo   string
	number string // issue/PR number or StackExchange question ID
	tag    string // release tag or "latest"
	site   string // StackExchange API site
	id     string // arXiv ID
	lang   string // Wikipedia language code
	title  string // Wikipedia title
}

func matchSpecialistTarget(rawURL string) (specialistTarget, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return specialistTarget{}, false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return specialistTarget{}, false
	}

	// 1. GitHub issues, pull requests, and releases.
	if host == "github.com" || host == "www.github.com" {
		segs := splitCleanPath(u.Path)
		if len(segs) >= 4 {
			owner, repo, section := segs[0], segs[1], strings.ToLower(segs[2])
			if !isValidGitHubSlug(owner, repo) {
				return specialistTarget{}, false
			}
			switch section {
			case "issues":
				if len(segs) == 4 && digitsOnlyRe.MatchString(segs[3]) {
					return specialistTarget{kind: specGitHubIssue, owner: owner, repo: repo, number: segs[3]}, true
				}
			case "pull":
				if len(segs) == 4 && digitsOnlyRe.MatchString(segs[3]) {
					return specialistTarget{kind: specGitHubPR, owner: owner, repo: repo, number: segs[3]}, true
				}
			case "releases":
				if len(segs) == 4 && strings.EqualFold(segs[3], "latest") {
					return specialistTarget{kind: specGitHubRelease, owner: owner, repo: repo, tag: "latest"}, true
				}
				if len(segs) >= 5 && strings.EqualFold(segs[3], "tag") {
					tag := strings.Join(segs[4:], "/")
					if tag != "" && !strings.Contains(tag, "..") {
						return specialistTarget{kind: specGitHubRelease, owner: owner, repo: repo, tag: tag}, true
					}
				}
			}
		}
		return specialistTarget{}, false
	}

	// 2. StackExchange family (/questions/<id> or /q/<id>).
	if site, ok := stackExchangeSiteForHost(host); ok {
		segs := splitCleanPath(u.Path)
		if len(segs) >= 2 && (segs[0] == "questions" || segs[0] == "q") && digitsOnlyRe.MatchString(segs[1]) {
			return specialistTarget{kind: specStackExchange, site: site, number: segs[1]}, true
		}
		return specialistTarget{}, false
	}

	// 3. arXiv (/abs/<id> or /pdf/<id>[.pdf]); leave /html/<id> to generic fetchers for full HTML text.
	if host == "arxiv.org" || host == "www.arxiv.org" || host == "export.arxiv.org" {
		segs := splitCleanPath(u.Path)
		if len(segs) >= 2 && (segs[0] == "abs" || segs[0] == "pdf") {
			id := strings.Join(segs[1:], "/")
			id = strings.TrimSuffix(id, ".pdf")
			if arxivModernIDRe.MatchString(id) || arxivLegacyIDRe.MatchString(id) {
				return specialistTarget{kind: specArXiv, id: id}, true
			}
		}
		return specialistTarget{}, false
	}

	// 4. Wikipedia (<lang>.wikipedia.org/wiki/<title> or <lang>.m.wikipedia.org/wiki/<title>).
	if lang, ok := wikipediaLangForHost(host); ok {
		segs := splitCleanPath(u.Path)
		if len(segs) >= 2 && segs[0] == "wiki" {
			title := strings.Join(segs[1:], "/")
			if title != "" && !isExcludedWikiNamespace(title) {
				return specialistTarget{kind: specWikipedia, lang: lang, title: title}, true
			}
		}
	}

	return specialistTarget{}, false
}

func splitCleanPath(p string) []string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		if part == "." || part == ".." {
			return nil
		}
		out = append(out, part)
	}
	return out
}

func isValidGitHubSlug(owner, repo string) bool {
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) {
		return false
	}
	return repo != "." && repo != ".."
}

func stackExchangeSiteForHost(host string) (string, bool) {
	host = strings.TrimPrefix(host, "www.")
	switch host {
	case "stackoverflow.com":
		return "stackoverflow", true
	case "superuser.com":
		return "superuser", true
	case "serverfault.com":
		return "serverfault", true
	case "askubuntu.com":
		return "askubuntu", true
	case "mathoverflow.net":
		return "mathoverflow", true
	}
	const suffix = ".stackexchange.com"
	if strings.HasSuffix(host, suffix) {
		sub := strings.TrimSuffix(host, suffix)
		if sub != "" && !strings.Contains(sub, ".") && seSubdomainRe.MatchString(sub) {
			switch sub {
			case "api", "chat", "data", "area51":
				return "", false
			default:
				return sub, true
			}
		}
	}
	return "", false
}

func wikipediaLangForHost(host string) (string, bool) {
	const suffix = ".wikipedia.org"
	if !strings.HasSuffix(host, suffix) {
		return "", false
	}
	sub := strings.TrimSuffix(host, suffix)
	sub = strings.TrimSuffix(sub, ".m")
	if !wikiLangRe.MatchString(sub) {
		return "", false
	}
	switch sub {
	case "www", "meta", "commons", "species", "incubator", "upload":
		return "", false
	default:
		return sub, true
	}
}

func isExcludedWikiNamespace(title string) bool {
	idx := strings.IndexByte(title, ':')
	if idx <= 0 {
		return false
	}
	ns := strings.ToLower(strings.TrimSpace(title[:idx]))
	switch ns {
	case "special", "file", "image", "category", "template", "help", "portal",
		"talk", "user", "wikipedia", "module", "draft", "mediawiki", "timedtext",
		"特殊", "文件", "分类", "模板", "帮助", "讨论", "用户":
		return true
	default:
		return false
	}
}

// Fetch retrieves structured Markdown for supported URLs via their official public APIs.
func (s *SpecialistFetcher) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if !s.enabled {
		return nil, NewRequestError(specialistProviderName, "specialist fetchers are disabled")
	}
	target, ok := matchSpecialistTarget(req.URL)
	if !ok {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadRequest, 0, "URL is not supported by specialist extractors", nil)
	}
	switch target.kind {
	case specGitHubIssue, specGitHubPR:
		return s.fetchGitHubIssueOrPR(ctx, req.URL, target)
	case specGitHubRelease:
		return s.fetchGitHubRelease(ctx, req.URL, target)
	case specStackExchange:
		return s.fetchStackExchange(ctx, req.URL, target)
	case specArXiv:
		return s.fetchArXiv(ctx, req.URL, target)
	case specWikipedia:
		return s.fetchWikipedia(ctx, req.URL, target)
	default:
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadRequest, 0, "unsupported specialist target", nil)
	}
}

func (s *SpecialistFetcher) userAgent() string {
	if ua := strings.TrimSpace(s.cfg.LocalUserAgent); ua != "" {
		return ua
	}
	return "web-search-mcp/0.5"
}

func (s *SpecialistFetcher) doGET(ctx context.Context, endpoint string, headers map[string]string) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadRequest, 0, "create specialist request", err)
	}
	httpReq.Header.Set("User-Agent", s.userAgent())
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(specialistProviderName, errors.New(RedactAttemptError(err)))
	}
	defer resp.Body.Close()

	raw, err := ReadBodyLimited(resp.Body, specialistMaxResponseBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadGateway, 0, "specialist response exceeds maximum size", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, NewTransportError(specialistProviderName, errors.New(RedactAttemptError(err)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// HTTP 429, 5xx, and GitHub's 403 rate-limit responses indicate an upstream
		// specialist failure that should feed failure stats and circuit cooldowns.
		// Target-level 4xx (for example a missing/private GitHub issue) remain
		// non-retryable ErrorScopeTarget so one bad URL does not trip the breaker.
		isGitHubRateLimit := resp.StatusCode == http.StatusForbidden &&
			(strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
				strings.TrimSpace(resp.Header.Get("Retry-After")) != "")
		retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || isGitHubRateLimit
		scope := ErrorScopeTarget
		if retryable {
			scope = ErrorScopeProvider
		}
		retryAfter := keypool.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return nil, NewAPIErrorWithPolicy(specialistProviderName, scope, retryable, resp.StatusCode, retryAfter, fmt.Sprintf("specialist API HTTP %d for %s", resp.StatusCode, netutil.RedactURL(endpoint)), nil)
	}
	return raw, nil
}

// --- GitHub Issue / PR / Release ---

type ghUser struct {
	Login string `json:"login"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssueResp struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	State       string    `json:"state"`
	StateReason string    `json:"state_reason"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	CreatedAt   string    `json:"created_at"`
	UpdatedAt   string    `json:"updated_at"`
	Comments    int       `json:"comments"`
	User        ghUser    `json:"user"`
	Labels      []ghLabel `json:"labels"`
	PullRequest *struct {
		MergedAt string `json:"merged_at"`
	} `json:"pull_request"`
}

type ghPullResp struct {
	Merged       bool   `json:"merged"`
	MergedAt     string `json:"merged_at"`
	Draft        bool   `json:"draft"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	ChangedFiles int    `json:"changed_files"`
	Base         struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Head struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

type ghCommentResp struct {
	User      ghUser `json:"user"`
	CreatedAt string `json:"created_at"`
	Body      string `json:"body"`
}

type ghReleaseResp struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	HTMLURL     string `json:"html_url"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	CreatedAt   string `json:"created_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	Author      ghUser `json:"author"`
	Assets      []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

func (s *SpecialistFetcher) githubHeaders() map[string]string {
	h := map[string]string{
		"Accept":               "application/vnd.github+json",
		"X-GitHub-Api-Version": "2022-11-28",
	}
	if tok := strings.TrimSpace(s.cfg.GitHubToken); tok != "" {
		h["Authorization"] = "Bearer " + tok
	}
	return h
}

func (s *SpecialistFetcher) fetchGitHubIssueOrPR(ctx context.Context, rawURL string, target specialistTarget) (*FetchResponse, error) {
	start := time.Now()
	base := strings.TrimRight(s.bases.GitHub, "/")
	owner := url.PathEscape(target.owner)
	repo := url.PathEscape(target.repo)
	headers := s.githubHeaders()

	issueRaw, err := s.doGET(ctx, fmt.Sprintf("%s/repos/%s/%s/issues/%s", base, owner, repo, target.number), headers)
	if err != nil {
		return nil, err
	}
	var issue ghIssueResp
	if err := json.Unmarshal(issueRaw, &issue); err != nil {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadGateway, 0, "decode GitHub issue: "+err.Error(), err)
	}

	isPR := target.kind == specGitHubPR || issue.PullRequest != nil
	var pr *ghPullResp
	if isPR {
		if prRaw, prErr := s.doGET(ctx, fmt.Sprintf("%s/repos/%s/%s/pulls/%s", base, owner, repo, target.number), headers); prErr == nil {
			var parsedPR ghPullResp
			if json.Unmarshal(prRaw, &parsedPR) == nil {
				pr = &parsedPR
			}
		}
	}

	var comments []ghCommentResp
	if issue.Comments > 0 {
		if cRaw, cErr := s.doGET(ctx, fmt.Sprintf("%s/repos/%s/%s/issues/%s/comments?per_page=%d", base, owner, repo, target.number, specialistMaxGHComments), headers); cErr == nil {
			_ = json.Unmarshal(cRaw, &comments)
		}
	}

	var b strings.Builder
	kindLabel := "Issue"
	sourceType := string(specGitHubIssue)
	if isPR {
		kindLabel = "Pull Request"
		sourceType = string(specGitHubPR)
	}
	title := strings.TrimSpace(issue.Title)
	if title == "" {
		title = fmt.Sprintf("%s/%s #%s", target.owner, target.repo, target.number)
	}
	fmt.Fprintf(&b, "# %s (%s/%s #%d)\n\n", title, target.owner, target.repo, issue.Number)

	stateText := issue.State
	if pr != nil && pr.Merged {
		stateText = "merged"
	} else if pr != nil && pr.Draft {
		stateText = "draft"
	} else if issue.StateReason != "" {
		stateText = fmt.Sprintf("%s (%s)", issue.State, issue.StateReason)
	}
	meta := []string{
		"Type: " + kindLabel,
		"State: " + stateText,
	}
	if issue.User.Login != "" {
		meta = append(meta, "Author: @"+issue.User.Login)
	}
	if issue.CreatedAt != "" {
		meta = append(meta, "Created: "+shortDate(issue.CreatedAt))
	}
	if issue.UpdatedAt != "" {
		meta = append(meta, "Updated: "+shortDate(issue.UpdatedAt))
	}
	if len(issue.Labels) > 0 {
		lbls := make([]string, 0, len(issue.Labels))
		for _, l := range issue.Labels {
			if l.Name != "" {
				lbls = append(lbls, l.Name)
			}
		}
		if len(lbls) > 0 {
			meta = append(meta, "Labels: "+strings.Join(lbls, ", "))
		}
	}
	if pr != nil {
		if pr.Head.Ref != "" && pr.Base.Ref != "" {
			meta = append(meta, fmt.Sprintf("Branch: %s -> %s", pr.Head.Ref, pr.Base.Ref))
		}
		if pr.ChangedFiles > 0 || pr.Additions > 0 || pr.Deletions > 0 {
			meta = append(meta, fmt.Sprintf("Diff: %d files (+%d / -%d)", pr.ChangedFiles, pr.Additions, pr.Deletions))
		}
	}
	b.WriteString(strings.Join(meta, " | "))
	b.WriteString("\n\n")

	if body := strings.TrimSpace(issue.Body); body != "" {
		b.WriteString(body)
		b.WriteByte('\n')
	} else {
		b.WriteString("_No description provided._\n")
	}

	if len(comments) > 0 {
		fmt.Fprintf(&b, "\n## Comments (%d", len(comments))
		if issue.Comments > len(comments) {
			fmt.Fprintf(&b, " of %d", issue.Comments)
		}
		b.WriteString(")\n")
		for i, c := range comments {
			author := c.User.Login
			if author == "" {
				author = "unknown"
			}
			fmt.Fprintf(&b, "\n### Comment %d — @%s (%s)\n\n%s\n", i+1, author, shortDate(c.CreatedAt), strings.TrimSpace(c.Body))
		}
		if issue.Comments > len(comments) {
			fmt.Fprintf(&b, "\n[Showing first %d of %d comments]\n", len(comments), issue.Comments)
		}
	}

	finalURL := rawURL
	if strings.TrimSpace(issue.HTMLURL) != "" {
		finalURL = issue.HTMLURL
	}
	return &FetchResponse{
		Provider:   specialistProviderName,
		SourceType: sourceType,
		URL:        finalURL,
		Title:      title,
		Content:    strings.TrimSpace(b.String()),
		Elapsed:    time.Since(start),
	}, nil
}

func (s *SpecialistFetcher) fetchGitHubRelease(ctx context.Context, rawURL string, target specialistTarget) (*FetchResponse, error) {
	start := time.Now()
	base := strings.TrimRight(s.bases.GitHub, "/")
	owner := url.PathEscape(target.owner)
	repo := url.PathEscape(target.repo)
	var endpoint string
	if strings.EqualFold(target.tag, "latest") {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/releases/latest", base, owner, repo)
	} else {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", base, owner, repo, url.PathEscape(target.tag))
	}

	raw, err := s.doGET(ctx, endpoint, s.githubHeaders())
	if err != nil {
		return nil, err
	}
	var rel ghReleaseResp
	if err := json.Unmarshal(raw, &rel); err != nil {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadGateway, 0, "decode GitHub release: "+err.Error(), err)
	}

	title := strings.TrimSpace(rel.Name)
	if title == "" {
		title = rel.TagName
	}
	if title == "" {
		title = fmt.Sprintf("%s/%s release %s", target.owner, target.repo, target.tag)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s (%s/%s)\n\n", title, target.owner, target.repo)
	meta := []string{"Tag: " + rel.TagName}
	if rel.Author.Login != "" {
		meta = append(meta, "Author: @"+rel.Author.Login)
	}
	if rel.PublishedAt != "" {
		meta = append(meta, "Published: "+shortDate(rel.PublishedAt))
	} else if rel.CreatedAt != "" {
		meta = append(meta, "Created: "+shortDate(rel.CreatedAt))
	}
	if rel.Prerelease {
		meta = append(meta, "Prerelease: true")
	}
	b.WriteString(strings.Join(meta, " | "))
	b.WriteString("\n\n")
	if body := strings.TrimSpace(rel.Body); body != "" {
		b.WriteString(body)
		b.WriteByte('\n')
	}
	if len(rel.Assets) > 0 {
		b.WriteString("\n## Assets\n\n")
		for _, a := range rel.Assets {
			fmt.Fprintf(&b, "- `%s` (%d bytes)\n", a.Name, a.Size)
		}
	}

	finalURL := rawURL
	if strings.TrimSpace(rel.HTMLURL) != "" {
		finalURL = rel.HTMLURL
	}
	return &FetchResponse{
		Provider:   specialistProviderName,
		SourceType: string(specGitHubRelease),
		URL:        finalURL,
		Title:      title,
		Content:    strings.TrimSpace(b.String()),
		Elapsed:    time.Since(start),
	}, nil
}

// --- StackExchange Q&A ---

type seQuestionsResp struct {
	Items []struct {
		QuestionID       int64    `json:"question_id"`
		Title            string   `json:"title"`
		Body             string   `json:"body"`
		Link             string   `json:"link"`
		Score            int      `json:"score"`
		AnswerCount      int      `json:"answer_count"`
		IsAnswered       bool     `json:"is_answered"`
		AcceptedAnswerID int64    `json:"accepted_answer_id"`
		CreationDate     int64    `json:"creation_date"`
		Tags             []string `json:"tags"`
		Owner            struct {
			DisplayName string `json:"display_name"`
		} `json:"owner"`
	} `json:"items"`
}

type seAnswersResp struct {
	Items []struct {
		AnswerID     int64  `json:"answer_id"`
		Body         string `json:"body"`
		Score        int    `json:"score"`
		IsAccepted   bool   `json:"is_accepted"`
		CreationDate int64  `json:"creation_date"`
		Owner        struct {
			DisplayName string `json:"display_name"`
		} `json:"owner"`
	} `json:"items"`
}

func (s *SpecialistFetcher) fetchStackExchange(ctx context.Context, rawURL string, target specialistTarget) (*FetchResponse, error) {
	start := time.Now()
	base := strings.TrimRight(s.bases.StackExchange, "/")
	site := url.QueryEscape(target.site)
	headers := map[string]string{"Accept": "application/json"}

	qRaw, err := s.doGET(ctx, fmt.Sprintf("%s/questions/%s?site=%s&filter=withbody", base, target.number, site), headers)
	if err != nil {
		return nil, err
	}
	var qResp seQuestionsResp
	if err := json.Unmarshal(qRaw, &qResp); err != nil {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadGateway, 0, "decode StackExchange question: "+err.Error(), err)
	}
	if len(qResp.Items) == 0 {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusNotFound, 0, "StackExchange question not found", nil)
	}
	q := qResp.Items[0]

	var ansResp seAnswersResp
	if q.AnswerCount > 0 {
		if aRaw, aErr := s.doGET(ctx, fmt.Sprintf("%s/questions/%s/answers?site=%s&order=desc&sort=votes&pagesize=%d&filter=withbody", base, target.number, site, specialistMaxSEAnswers), headers); aErr == nil {
			_ = json.Unmarshal(aRaw, &ansResp)
		}
	}
	if q.AcceptedAnswerID > 0 {
		hasAccepted := false
		for _, item := range ansResp.Items {
			if item.AnswerID == q.AcceptedAnswerID {
				hasAccepted = true
				break
			}
		}
		if !hasAccepted {
			if accRaw, accErr := s.doGET(ctx, fmt.Sprintf("%s/answers/%d?site=%s&filter=withbody", base, q.AcceptedAnswerID, site), headers); accErr == nil {
				var accResp seAnswersResp
				if json.Unmarshal(accRaw, &accResp) == nil && len(accResp.Items) > 0 {
					accResp.Items[0].IsAccepted = true
					ansResp.Items = append(ansResp.Items, accResp.Items[0])
				}
			}
		}
	}

	sort.SliceStable(ansResp.Items, func(i, j int) bool {
		if ansResp.Items[i].IsAccepted != ansResp.Items[j].IsAccepted {
			return ansResp.Items[i].IsAccepted
		}
		return ansResp.Items[i].Score > ansResp.Items[j].Score
	})
	if len(ansResp.Items) > specialistMaxSEAnswers {
		ansResp.Items = ansResp.Items[:specialistMaxSEAnswers]
	}

	title := html.UnescapeString(strings.TrimSpace(q.Title))
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	meta := []string{
		fmt.Sprintf("Site: %s", target.site),
		fmt.Sprintf("Score: %d", q.Score),
		fmt.Sprintf("Answers: %d", q.AnswerCount),
	}
	if q.Owner.DisplayName != "" {
		meta = append(meta, "Asked by: "+html.UnescapeString(q.Owner.DisplayName))
	}
	if q.CreationDate > 0 {
		meta = append(meta, "Asked: "+time.Unix(q.CreationDate, 0).UTC().Format("2006-01-02"))
	}
	if len(q.Tags) > 0 {
		meta = append(meta, "Tags: "+strings.Join(q.Tags, ", "))
	}
	b.WriteString(strings.Join(meta, " | "))
	b.WriteString("\n\n")
	b.WriteString(htmlSnippetToMarkdown(q.Body))
	b.WriteByte('\n')

	if len(ansResp.Items) > 0 {
		fmt.Fprintf(&b, "\n## Answers (%d", len(ansResp.Items))
		if q.AnswerCount > len(ansResp.Items) {
			fmt.Fprintf(&b, " of %d", q.AnswerCount)
		}
		b.WriteString(")\n")
		for i, ans := range ansResp.Items {
			badge := ""
			if ans.IsAccepted {
				badge = " [Accepted]"
			}
			author := html.UnescapeString(ans.Owner.DisplayName)
			if author == "" {
				author = "unknown"
			}
			dateStr := ""
			if ans.CreationDate > 0 {
				dateStr = ", " + time.Unix(ans.CreationDate, 0).UTC().Format("2006-01-02")
			}
			fmt.Fprintf(&b, "\n### Answer %d%s (Score: %d, by %s%s)\n\n%s\n", i+1, badge, ans.Score, author, dateStr, htmlSnippetToMarkdown(ans.Body))
		}
	}

	finalURL := rawURL
	if strings.TrimSpace(q.Link) != "" {
		finalURL = q.Link
	}
	return &FetchResponse{
		Provider:   specialistProviderName,
		SourceType: string(specStackExchange),
		URL:        finalURL,
		Title:      title,
		Content:    strings.TrimSpace(b.String()),
		Elapsed:    time.Since(start),
	}, nil
}

// --- arXiv Atom API ---

type arxivFeed struct {
	Entries []struct {
		ID        string `xml:"id"`
		Title     string `xml:"title"`
		Summary   string `xml:"summary"`
		Published string `xml:"published"`
		Updated   string `xml:"updated"`
		Authors   []struct {
			Name string `xml:"name"`
		} `xml:"author"`
		Categories []struct {
			Term string `xml:"term,attr"`
		} `xml:"category"`
		Links []struct {
			Href  string `xml:"href,attr"`
			Title string `xml:"title,attr"`
			Type  string `xml:"type,attr"`
		} `xml:"link"`
		DOI        string `xml:"doi"`
		JournalRef string `xml:"journal_ref"`
	} `xml:"entry"`
}

func (s *SpecialistFetcher) fetchArXiv(ctx context.Context, rawURL string, target specialistTarget) (*FetchResponse, error) {
	start := time.Now()
	endpoint := s.bases.ArXiv + "?id_list=" + url.QueryEscape(target.id)
	raw, err := s.doGET(ctx, endpoint, map[string]string{"Accept": "application/atom+xml, application/xml"})
	if err != nil {
		return nil, err
	}
	var feed arxivFeed
	if err := xml.Unmarshal(raw, &feed); err != nil {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadGateway, 0, "decode arXiv XML: "+err.Error(), err)
	}
	if len(feed.Entries) == 0 {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusNotFound, 0, "arXiv paper not found", nil)
	}
	entry := feed.Entries[0]
	title := collapseWhitespace(entry.Title)
	summary := collapseWhitespace(entry.Summary)
	if title == "" || strings.EqualFold(title, "error") || summary == "" {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusNotFound, 0, "arXiv entry unavailable or invalid ID", nil)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	meta := []string{"arXiv: " + target.id}
	if entry.Published != "" {
		meta = append(meta, "Published: "+shortDate(entry.Published))
	}
	if entry.Updated != "" && shortDate(entry.Updated) != shortDate(entry.Published) {
		meta = append(meta, "Updated: "+shortDate(entry.Updated))
	}
	if len(entry.Categories) > 0 {
		cats := make([]string, 0, len(entry.Categories))
		for _, c := range entry.Categories {
			if c.Term != "" {
				cats = append(cats, c.Term)
			}
		}
		if len(cats) > 0 {
			meta = append(meta, "Categories: "+strings.Join(cats, ", "))
		}
	}
	if doi := strings.TrimSpace(entry.DOI); doi != "" {
		meta = append(meta, "DOI: "+doi)
	}
	if jref := collapseWhitespace(entry.JournalRef); jref != "" {
		meta = append(meta, "Journal: "+jref)
	}
	b.WriteString(strings.Join(meta, " | "))
	b.WriteString("\n")

	if len(entry.Authors) > 0 {
		names := make([]string, 0, len(entry.Authors))
		for _, a := range entry.Authors {
			if n := collapseWhitespace(a.Name); n != "" {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			fmt.Fprintf(&b, "Authors: %s\n", strings.Join(names, ", "))
		}
	}
	for _, l := range entry.Links {
		if strings.EqualFold(l.Title, "pdf") && l.Href != "" {
			fmt.Fprintf(&b, "PDF: %s\n", l.Href)
			break
		}
	}
	fmt.Fprintf(&b, "\n## Abstract\n\n%s\n", summary)

	finalURL := rawURL
	if strings.TrimSpace(entry.ID) != "" {
		finalURL = strings.TrimSpace(entry.ID)
	}
	return &FetchResponse{
		Provider:   specialistProviderName,
		SourceType: string(specArXiv),
		URL:        finalURL,
		Title:      title,
		Content:    strings.TrimSpace(b.String()),
		Elapsed:    time.Since(start),
	}, nil
}

// --- Wikipedia MediaWiki API ---

type wikiQueryResp struct {
	Query struct {
		Pages []struct {
			Title   string `json:"title"`
			Extract string `json:"extract"`
			Missing bool   `json:"missing"`
		} `json:"pages"`
	} `json:"query"`
}

func (s *SpecialistFetcher) fetchWikipedia(ctx context.Context, rawURL string, target specialistTarget) (*FetchResponse, error) {
	start := time.Now()
	base := fmt.Sprintf("https://%s.wikipedia.org", target.lang)
	if strings.TrimSpace(s.bases.WikipediaHost) != "" {
		base = strings.TrimRight(s.bases.WikipediaHost, "/")
	}
	endpoint := fmt.Sprintf(
		"%s/w/api.php?action=query&prop=extracts&explaintext=1&redirects=1&format=json&formatversion=2&titles=%s",
		base,
		url.QueryEscape(target.title),
	)
	raw, err := s.doGET(ctx, endpoint, map[string]string{"Accept": "application/json"})
	if err != nil {
		return nil, err
	}
	var parsed wikiQueryResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusBadGateway, 0, "decode Wikipedia response: "+err.Error(), err)
	}
	if len(parsed.Query.Pages) == 0 || parsed.Query.Pages[0].Missing || strings.TrimSpace(parsed.Query.Pages[0].Extract) == "" {
		return nil, NewAPIErrorWithPolicy(specialistProviderName, ErrorScopeTarget, false, http.StatusNotFound, 0, "Wikipedia article not found", nil)
	}
	page := parsed.Query.Pages[0]
	title := strings.TrimSpace(page.Title)
	mdBody := mediaWikiToMarkdownHeadings(page.Extract)

	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s", title, strings.TrimSpace(mdBody))
	return &FetchResponse{
		Provider:   specialistProviderName,
		SourceType: string(specWikipedia),
		URL:        rawURL,
		Title:      title,
		Content:    strings.TrimSpace(b.String()),
		Elapsed:    time.Since(start),
	}, nil
}

func mediaWikiToMarkdownHeadings(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		m := mediaWikiHeadingLine.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) == 4 && len(m[1]) == len(m[3]) {
			level := len(m[1])
			lines[i] = strings.Repeat("#", level) + " " + strings.TrimSpace(m[2])
		}
	}
	return strings.Join(lines, "\n")
}

func htmlSnippetToMarkdown(rawHTML string) string {
	md, err := htmltomarkdown.ConvertString(rawHTML)
	if err == nil && strings.TrimSpace(md) != "" {
		return strings.TrimSpace(md)
	}
	return strings.TrimSpace(html.UnescapeString(rawHTML))
}

func shortDate(iso string) string {
	s := strings.TrimSpace(iso)
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}
