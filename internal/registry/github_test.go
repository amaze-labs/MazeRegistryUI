// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// newGitHubTestClient builds a client whose catalog comes from api, a fake
// GitHub API, while the registry itself is reg.
func newGitHubTestClient(t *testing.T, reg, api *fakeRegistry, mutate ...func(*Options)) *client {
	t.Helper()
	return newTestClient(t, reg, append([]func(*Options){func(o *Options) {
		o.Auth = AuthConfig{Type: "bearer", Token: "pat-123"}
		o.CatalogSource = "github"
		o.CatalogAPI = api.URL()
	}}, mutate...)...)
}

func repoNames(page *CatalogPage) []string {
	out := make([]string, 0, len(page.Repositories))
	for _, r := range page.Repositories {
		out = append(out, r.Name)
	}
	return out
}

func TestGitHubCatalogAutomatic(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	reg.handle("/v2/_catalog", jsonHandler(`{"repositories":["should/not-appear"]}`, ""))
	api.handle("/user/packages", jsonHandler(`[{"name":"api","owner":{"login":"alice"}}]`, ""))
	api.handle("/user/orgs", jsonHandler(`[{"login":"team"}]`, ""))
	api.handle("/orgs/team/packages", jsonHandler(`[{"name":"web","owner":{"login":"team"}}]`, ""))

	c := newGitHubTestClient(t, reg, api)
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"alice/api", "team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	if page.NextLast != "" {
		t.Errorf("NextLast = %q, want empty", page.NextLast)
	}
	if n := reg.countPath("/v2/_catalog"); n != 0 {
		t.Errorf("the registry's /v2/_catalog was requested %d times, want 0", n)
	}
	for _, r := range api.snapshot() {
		if got := r.Header.Get("Authorization"); got != "Bearer pat-123" {
			t.Errorf("%s Authorization = %q, want the configured token", r.Path, got)
		}
		if got := r.Header.Get("X-GitHub-Api-Version"); got != "2022-11-28" {
			t.Errorf("%s X-GitHub-Api-Version = %q, want 2022-11-28", r.Path, got)
		}
	}
	q := api.lastFor(t, "/user/packages").Query
	if q.Get("package_type") != "container" || q.Get("per_page") != "100" {
		t.Errorf("/user/packages query = %v, want package_type=container&per_page=100", q)
	}
}

func TestGitHubCatalogExplicitOwners(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/users/team", jsonHandler(`{"login":"team","type":"Organization"}`, ""))
	api.handle("/users/alice", jsonHandler(`{"login":"alice","type":"User"}`, ""))
	api.handle("/orgs/team/packages", jsonHandler(`[{"name":"web","owner":{"login":"team"}}]`, ""))
	api.handle("/users/alice/packages", jsonHandler(`[{"name":"api","owner":{"login":"alice"}}]`, ""))

	c := newGitHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team", "alice"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"alice/api", "team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	for _, p := range []string{"/user/orgs", "/user/packages"} {
		if n := api.countPath(p); n != 0 {
			t.Errorf("%s requested %d times with explicit owners, want 0", p, n)
		}
	}
}

func TestGitHubCatalogFollowsLinkPagination(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/user/packages", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = io.WriteString(w, `[{"name":"two","owner":{"login":"alice"}}]`)
			return
		}
		w.Header().Set("Link", `<`+api.URL()+`/user/packages?package_type=container&per_page=100&page=2>; rel="next"`)
		_, _ = io.WriteString(w, `[{"name":"one","owner":{"login":"alice"}}]`)
	})
	api.handle("/user/orgs", jsonHandler(`[]`, ""))

	page, err := newGitHubTestClient(t, reg, api).Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"alice/one", "alice/two"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v (both pages)", got, want)
	}
}

func TestGitHubCatalogIgnoresForeignNextLink(t *testing.T) {
	t.Parallel()

	reg, api, elsewhere := newFakeRegistry(t), newFakeRegistry(t), newFakeRegistry(t)
	elsewhere.handle("/user/packages", jsonHandler(`[{"name":"stolen","owner":{"login":"alice"}}]`, ""))
	api.handle("/user/packages", jsonHandler(`[{"name":"one","owner":{"login":"alice"}}]`,
		`<`+elsewhere.URL()+`/user/packages?page=2>; rel="next"`))
	api.handle("/user/orgs", jsonHandler(`[]`, ""))

	page, err := newGitHubTestClient(t, reg, api).Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"alice/one"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	if n := elsewhere.total(); n != 0 {
		t.Fatalf("a next link to another host was followed (%d requests): the token would have left the API host", n)
	}
}

func TestGitHubCatalogSkipsFailingOwner(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/user/packages", jsonHandler(`[{"name":"api","owner":{"login":"alice"}}]`, ""))
	api.handle("/user/orgs", jsonHandler(`[{"login":"sso-org"}]`, ""))
	api.handle("/orgs/sso-org/packages", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"Resource protected by organization SAML enforcement."}`)
	})

	page, err := newGitHubTestClient(t, reg, api).Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v (one failing organization must not fail the catalog)", err)
	}
	if got, want := repoNames(page), []string{"alice/api"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
}

func TestGitHubCatalogAllFail(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handleFallback(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
	})

	_, err := newGitHubTestClient(t, reg, api).Catalog(context.Background(), 100, "")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Catalog error = %v, want ErrUnauthorized", err)
	}
	var status *StatusError
	if !errors.As(err, &status) || status.Message != "Bad credentials" {
		t.Fatalf("Catalog error = %v, want GitHub's message carried in the StatusError", err)
	}
}

func TestGitHubCatalogLowercasesNames(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/user/packages", jsonHandler(`[{"name":"Api","owner":{"login":"Alice"}}]`, ""))
	api.handle("/user/orgs", jsonHandler(`[{"login":"My-Org"}]`, ""))
	api.handle("/orgs/My-Org/packages", jsonHandler(`[{"name":"web","owner":{"login":"My-Org"}},{"name":"bad name","owner":{"login":"My-Org"}}]`, ""))

	page, err := newGitHubTestClient(t, reg, api).Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"alice/api", "my-org/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v (lower-cased, invalid names dropped)", got, want)
	}
}

func TestGitHubCatalogRejectsInvalidLogins(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/user/packages", jsonHandler(`[]`, ""))
	api.handle("/user/orgs", jsonHandler(`[{"login":"../x"},{"login":"a/b"},{"login":"team"}]`, ""))
	api.handle("/orgs/team/packages", jsonHandler(`[{"name":"web","owner":{"login":"team"}}]`, ""))

	if _, err := newGitHubTestClient(t, reg, api).Catalog(context.Background(), 100, ""); err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	for _, r := range api.snapshot() {
		switch r.Path {
		case "/user/packages", "/user/orgs", "/orgs/team/packages":
		default:
			t.Errorf("unexpected request to %s: an invalid login reached a URL", r.Path)
		}
	}
}

func TestGitHubCatalogPagesInMemory(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/user/packages", jsonHandler(`[{"name":"c","owner":{"login":"alice"}},{"name":"a","owner":{"login":"alice"}},{"name":"b","owner":{"login":"alice"}}]`, ""))
	api.handle("/user/orgs", jsonHandler(`[]`, ""))

	c := newGitHubTestClient(t, reg, api)
	first, err := c.Catalog(context.Background(), 2, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(first), []string{"alice/a", "alice/b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first page = %v, want %v", got, want)
	}
	if first.NextLast != "alice/b" {
		t.Fatalf("NextLast = %q, want alice/b", first.NextLast)
	}
	calls := api.total()

	second, err := c.Catalog(context.Background(), 2, first.NextLast)
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(second), []string{"alice/c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("second page = %v, want %v", got, want)
	}
	if second.NextLast != "" {
		t.Errorf("NextLast = %q on the last page, want empty", second.NextLast)
	}
	if api.total() != calls {
		t.Errorf("the second page made %d API requests, want 0: the list is cached", api.total()-calls)
	}
}

func TestNewRejectsUnknownCatalogSource(t *testing.T) {
	t.Parallel()

	_, err := New(Options{BaseURL: "https://registry.example.com", CatalogSource: "bitbucket"})
	if err == nil {
		t.Fatal("New accepted an unknown catalog source")
	}
}

func TestGitHubTokenFromBasicPassword(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/user/packages", jsonHandler(`[]`, ""))
	api.handle("/user/orgs", jsonHandler(`[]`, ""))

	c := newGitHubTestClient(t, reg, api, func(o *Options) {
		o.Auth = AuthConfig{Type: "basic", Username: "alice", Password: "pat-basic"}
	})
	if _, err := c.Catalog(context.Background(), 100, ""); err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got := api.lastFor(t, "/user/packages").Header.Get("Authorization"); got != "Bearer pat-basic" {
		t.Fatalf("Authorization = %q, want the basic password as a bearer token", got)
	}
}

func TestGitHubCatalogVerifiesTLSEvenWhenRegistryIsInsecure(t *testing.T) {
	t.Parallel()

	var sawToken atomic.Bool
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawToken.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(api.Close)

	reg := newFakeRegistry(t)
	c := newTestClient(t, reg, func(o *Options) {
		o.Insecure = true // for the registry only
		o.Auth = AuthConfig{Type: "bearer", Token: "pat-123"}
		o.CatalogSource = "github"
		o.CatalogAPI = api.URL
	})
	if _, err := c.Catalog(context.Background(), 100, ""); err == nil {
		t.Fatal("Catalog trusted a self-signed GitHub API because the registry is insecure")
	}
	if sawToken.Load() {
		t.Fatal("the token reached an API host whose certificate was not verified")
	}
}

// twoOwnerAPI serves the token's user and one organization, team, whose
// listing is answered by teamHandler.
func twoOwnerAPI(t *testing.T, teamHandler http.HandlerFunc) *fakeRegistry {
	t.Helper()
	api := newFakeRegistry(t)
	api.handle("/user/packages", jsonHandler(`[{"name":"api","owner":{"login":"alice"}}]`, ""))
	api.handle("/user/orgs", jsonHandler(`[{"login":"team"}]`, ""))
	api.handle("/orgs/team/packages", teamHandler)
	return api
}

func TestGitHubCatalogCancelledWalkIsNotCached(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	var cancelled atomic.Bool
	api := twoOwnerAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if cancelled.CompareAndSwap(false, true) {
			cancel() // the visitor closes the tab mid-walk
			<-r.Context().Done()
			return
		}
		jsonHandler(`[{"name":"web","owner":{"login":"team"}}]`, "")(w, r)
	})
	c := newGitHubTestClient(t, newFakeRegistry(t), api)

	if _, err := c.Catalog(ctx, 100, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Catalog with a cancelled context = %v, want context.Canceled", err)
	}
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"alice/api", "team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog after a cancelled walk = %v, want %v: a partial list was cached", got, want)
	}
}

func TestGitHubCatalogTransientOwnerErrorFailsTheWalk(t *testing.T) {
	t.Parallel()

	for name, h := range map[string]http.HandlerFunc{
		"bad gateway": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"rate limited": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"API rate limit exceeded"}`)
		},
		"secondary rate limit": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusForbidden)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newGitHubTestClient(t, newFakeRegistry(t), twoOwnerAPI(t, h))
			if page, err := c.Catalog(context.Background(), 100, ""); err == nil {
				t.Fatalf("Catalog = %v with no error: a passing failure on one owner must not pass for a complete list", repoNames(page))
			}
		})
	}
}

func TestGitHubCatalogMissingOwnerIsSkipped(t *testing.T) {
	t.Parallel()

	api := newFakeRegistry(t)
	api.handle("/users/team", jsonHandler(`{"login":"team","type":"Organization"}`, ""))
	api.handle("/orgs/team/packages", jsonHandler(`[{"name":"web","owner":{"login":"team"}}]`, ""))
	// /users/gone falls through to the fake's 404.
	c := newGitHubTestClient(t, newFakeRegistry(t), api, func(o *Options) { o.CatalogOwners = []string{"team", "gone"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v (an owner that does not exist is skipped)", err)
	}
	if got, want := repoNames(page), []string{"team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
}

func TestTruncatedGitHubListingIsLogged(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<`+srv.URL+r.URL.Path+`>; rel="next"`)
		_, _ = w.Write([]byte(`[{"name":"app"}]`))
	}))
	t.Cleanup(srv.Close)

	var log strings.Builder
	c := newTestClient(t, newFakeRegistry(t), func(o *Options) { o.CatalogSource, o.CatalogAPI = CatalogSourceGitHub, srv.URL })
	c.log = slog.New(slog.NewTextHandler(&log, nil))
	items, err := githubList[githubPackage](context.Background(), c, "/user/packages")
	if err != nil || len(items) != maxGitHubPages {
		t.Fatalf("listing = %d items, %v, want the first %d pages", len(items), err, maxGitHubPages)
	}
	if !strings.Contains(log.String(), "truncated") {
		t.Fatalf("log = %q, want a warning that the listing is truncated", log.String())
	}
}
