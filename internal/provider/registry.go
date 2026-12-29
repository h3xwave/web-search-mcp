package provider

// Registry stores search and fetch implementations behind capability-specific
// interfaces. It keeps provider discovery in one place so the router does not
// need to know concrete provider names or maintain parallel maps.
type Registry struct {
	searchers map[string]Searcher
	fetchers  map[string]Fetcher
	providers []Provider
}

// NewRegistry builds a registry from the providers supplied by the application.
func NewRegistry(searchers []Searcher, fetchers []Fetcher) *Registry {
	r := &Registry{
		searchers: make(map[string]Searcher, len(searchers)),
		fetchers:  make(map[string]Fetcher, len(fetchers)),
	}
	seen := make(map[string]struct{}, len(searchers)+len(fetchers))
	for _, searcher := range searchers {
		r.searchers[searcher.Name()] = searcher
		if _, ok := seen[searcher.Name()]; !ok {
			r.providers = append(r.providers, searcher)
			seen[searcher.Name()] = struct{}{}
		}
	}
	for _, fetcher := range fetchers {
		r.fetchers[fetcher.Name()] = fetcher
		if _, ok := seen[fetcher.Name()]; !ok {
			r.providers = append(r.providers, fetcher)
			seen[fetcher.Name()] = struct{}{}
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
