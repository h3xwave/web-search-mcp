package provider

// Registry stores search and fetch implementations behind capability-specific
// interfaces. It keeps provider discovery in one place so the router does not
// need to know concrete provider names or maintain parallel maps.
type Registry struct {
	searchers     map[string]Searcher
	fetchers      map[string]Fetcher
	searcherNames []string
	fetcherNames  []string
	providers     []Provider
}

// NewRegistry builds a registry from the providers supplied by the application.
func NewRegistry(searchers []Searcher, fetchers []Fetcher) *Registry {
	r := &Registry{
		searchers: make(map[string]Searcher, len(searchers)),
		fetchers:  make(map[string]Fetcher, len(fetchers)),
	}
	seen := make(map[string]struct{}, len(searchers)+len(fetchers))
	for _, searcher := range searchers {
		name := searcher.Name()
		if _, ok := r.searchers[name]; !ok {
			r.searcherNames = append(r.searcherNames, name)
		}
		r.searchers[name] = searcher
		if _, ok := seen[name]; !ok {
			r.providers = append(r.providers, searcher)
			seen[name] = struct{}{}
		}
	}
	for _, fetcher := range fetchers {
		name := fetcher.Name()
		if _, ok := r.fetchers[name]; !ok {
			r.fetcherNames = append(r.fetcherNames, name)
		}
		r.fetchers[name] = fetcher
		if _, ok := seen[name]; !ok {
			r.providers = append(r.providers, fetcher)
			seen[name] = struct{}{}
		}
	}
	return r
}

// Searcher returns a registered search implementation by name.
func (r *Registry) Searcher(name string) (Searcher, bool) {
	searcher, ok := r.searchers[name]
	return searcher, ok
}

// Fetcher returns a registered fetch implementation by name.
func (r *Registry) Fetcher(name string) (Fetcher, bool) {
	fetcher, ok := r.fetchers[name]
	return fetcher, ok
}

// SearcherNames returns registered search capability names in deterministic registration order.
func (r *Registry) SearcherNames() []string {
	return append([]string(nil), r.searcherNames...)
}

// FetcherNames returns registered fetch capability names in deterministic registration order.
func (r *Registry) FetcherNames() []string {
	return append([]string(nil), r.fetcherNames...)
}

// Searchers returns configured search implementations in the requested order.
func (r *Registry) Searchers(order []string) []Searcher {
	out := make([]Searcher, 0, len(order))
	for _, name := range order {
		if searcher, ok := r.searchers[name]; ok && searcher.Configured() {
			out = append(out, searcher)
		}
	}
	return out
}

// Fetchers returns configured fetch implementations in the requested order.
func (r *Registry) Fetchers(order []string) []Fetcher {
	out := make([]Fetcher, 0, len(order))
	for _, name := range order {
		if fetcher, ok := r.fetchers[name]; ok && fetcher.Configured() {
			out = append(out, fetcher)
		}
	}
	return out
}

// Providers returns all registered providers in deterministic registration order.
func (r *Registry) Providers() []Provider {
	return append([]Provider(nil), r.providers...)
}
