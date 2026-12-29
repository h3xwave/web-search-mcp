package provider

import (
	"context"
	"strings"
	"testing"
)

type registryTestProvider struct {
	name string
}

func (p registryTestProvider) Name() string     { return p.name }
func (p registryTestProvider) Configured() bool { return true }
func (p registryTestProvider) Status() ProviderStatus {
	return ProviderStatus{Name: p.name, Configured: true}
}
func (p registryTestProvider) Search(context.Context, SearchRequest) (*SearchResponse, error) {
	return nil, nil
}
func (p registryTestProvider) Fetch(context.Context, FetchRequest) (*FetchResponse, error) {
	return nil, nil
}

func TestRegistrySeparatesCapabilitiesAndPreservesOrder(t *testing.T) {
	shared := registryTestProvider{name: "shared"}
	local := registryTestProvider{name: "local"}
	registry := NewRegistry(
		[]Searcher{shared},
		[]Fetcher{shared, local},
	)

	if got, ok := registry.Searcher("shared"); !ok || got.Name() != "shared" {
		t.Fatalf("expected shared searcher, got %v, %v", got, ok)
	}
	if got, ok := registry.Fetcher("shared"); !ok || got.Name() != "shared" {
		t.Fatalf("expected shared fetcher, got %v, %v", got, ok)
	}

	providers := registry.Providers()
	if len(providers) != 2 || providers[0].Name() != "shared" || providers[1].Name() != "local" {
		t.Fatalf("unexpected provider order: %+v", providers)
	}
}

func TestRegistryCapabilityNamesPreserveRegistrationOrder(t *testing.T) {
	registry := NewRegistry(
		[]Searcher{registryTestProvider{name: "custom-search"}, registryTestProvider{name: "shared"}},
		[]Fetcher{registryTestProvider{name: "shared"}, registryTestProvider{name: "custom-fetch"}},
	)

	searchNames := registry.SearcherNames()
	if got, want := strings.Join(searchNames, ","), "custom-search,shared"; got != want {
		t.Fatalf("unexpected search capability names: got %q want %q", got, want)
	}
	fetchNames := registry.FetcherNames()
	if got, want := strings.Join(fetchNames, ","), "shared,custom-fetch"; got != want {
		t.Fatalf("unexpected fetch capability names: got %q want %q", got, want)
	}

	searchNames[0] = "mutated"
	if got := registry.SearcherNames()[0]; got != "custom-search" {
		t.Fatalf("registry capability names leaked internal slice: %q", got)
	}
}
