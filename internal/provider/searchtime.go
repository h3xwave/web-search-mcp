package provider

import (
	"net/url"
	"strings"
)

// searchRecencyDays converts SearchRequest recency/time-range hints into days.
// Explicit RecencyDays wins over the named TimeRange, matching the other providers.
func searchRecencyDays(req SearchRequest) int {
	if req.RecencyDays > 0 {
		return req.RecencyDays
	}
	switch strings.ToLower(strings.TrimSpace(req.TimeRange)) {
	case "day", "d":
		return 1
	case "week", "w":
		return 7
	case "month", "m":
		return 30
	case "year", "y":
		return 365
	default:
		return 0
	}
}

func cleanSearchValues(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

func hostMatchesAnyDomain(rawURL string, domains []string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return false
	}
	for _, domain := range domains {
		d := strings.ToLower(strings.TrimSpace(domain))
		d = strings.TrimPrefix(d, ".")
		d = strings.TrimPrefix(d, "*.")
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

func filterResultsByDomains(results []SearchResult, allowed, blocked []string) []SearchResult {
	if len(allowed) == 0 && len(blocked) == 0 {
		return results
	}
	out := make([]SearchResult, 0, len(results))
	for _, result := range results {
		if len(allowed) > 0 && !hostMatchesAnyDomain(result.URL, allowed) {
			continue
		}
		if len(blocked) > 0 && hostMatchesAnyDomain(result.URL, blocked) {
			continue
		}
		out = append(out, result)
	}
	return out
}
