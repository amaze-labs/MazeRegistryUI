// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// newGitLabTestClient builds a client whose catalog comes from api, a fake
// GitLab, while the registry itself is reg. It has no credentials unless
// mutate adds them.
func newGitLabTestClient(t *testing.T, reg, api *fakeRegistry, mutate ...func(*Options)) *client {
	t.Helper()
	return newTestClient(t, reg, append([]func(*Options){func(o *Options) {
		o.CatalogSource = "gitlab"
		o.CatalogAPI = api.URL()
	}}, mutate...)...)
}

func withGitLabToken(o *Options) {
	o.Auth = AuthConfig{Type: "basic", Username: "ci-reader", Password: "pat-123"}
}

// glRepos answers a registry repository list with the given full paths, and
// a Link to next when it is not empty.
func glRepos(next string, paths ...string) http.HandlerFunc {
	type repo struct {
		Path string `json:"path"`
	}
	list := []repo{}
	for _, p := range paths {
		list = append(list, repo{p})
	}
	body, _ := json.Marshal(list)
	link := ""
	if next != "" {
		link = `<` + next + `>; rel="next"`
	}
	return jsonHandler(string(body), link)
}

func glStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"message":"` + http.StatusText(code) + `"}`))
	}
}

func TestGitLabCatalogGroupsAndProjects(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	reg.handle("/v2/_catalog", jsonHandler(`{"repositories":["should/not-appear"]}`, ""))
	api.handle("/api/v4/groups/team/registry/repositories", glRepos("", "team/api", "team/sub/web"))
	api.handle("/api/v4/groups/other/app/registry/repositories", glStatus(http.StatusNotFound))
	api.handle("/api/v4/projects/other/app/registry/repositories", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.EscapedPath(), "/projects/other%2Fapp/") {
			t.Errorf("project path sent as %s, want the full path as one escaped segment", r.URL.EscapedPath())
		}
		glRepos("", "other/app", "other/app/cache")(w, r)
	})

	c := newGitLabTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team", "other/app"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	want := []string{"other/app", "other/app/cache", "team/api", "team/sub/web"}
	if got := repoNames(page); !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	if n := reg.countPath("/v2/_catalog"); n != 0 {
		t.Errorf("the registry's /v2/_catalog was requested %d times, want 0", n)
	}
	for _, r := range api.snapshot() {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("%s Authorization = %q, want none without credentials", r.Path, got)
		}
	}
	if q := api.lastFor(t, "/api/v4/groups/team/registry/repositories").Query; q.Get("per_page") != "100" {
		t.Errorf("query = %v, want per_page=100", q)
	}
}

func TestGitLabCatalogAutomatic(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups", jsonHandler(`[{"full_path":"team"},{"full_path":"team/sub"}]`, ""))
	api.handle("/api/v4/projects", jsonHandler(`[{"path_with_namespace":"ci-reader/tool","container_registry_access_level":"enabled"},`+
		`{"path_with_namespace":"team/sub/x","container_registry_access_level":"enabled"},`+
		`{"path_with_namespace":"ci-reader/docs","container_registry_access_level":"disabled"}]`, ""))
	api.handle("/api/v4/groups/team/registry/repositories", glRepos("", "team/api", "team/sub/web"))
	api.handle("/api/v4/groups/team/sub/registry/repositories", glRepos("", "team/sub/web"))
	api.handle("/api/v4/projects/ci-reader/tool/registry/repositories", glRepos("", "ci-reader/tool"))

	c := newGitLabTestClient(t, reg, api, withGitLabToken)
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	want := []string{"ci-reader/tool", "team/api", "team/sub/web"}
	if got := repoNames(page); !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	for _, r := range api.snapshot() {
		if got := r.Header.Get("Authorization"); got != "Bearer pat-123" {
			t.Errorf("%s Authorization = %q, want the configured token", r.Path, got)
		}
	}
	if q := api.lastFor(t, "/api/v4/groups").Query; q.Get("min_access_level") != "10" {
		t.Errorf("groups query = %v, want min_access_level=10 (member groups only)", q)
	}
	if q := api.lastFor(t, "/api/v4/projects").Query; q.Get("owned") != "true" {
		t.Errorf("projects query = %v, want owned=true", q)
	}
	// The group endpoint already includes subgroups, and a project inside a
	// listed group is part of it: walking them again only costs requests.
	for _, p := range []string{
		"/api/v4/groups/team/sub/registry/repositories",
		"/api/v4/projects/team/sub/x/registry/repositories",
		"/api/v4/projects/ci-reader/docs/registry/repositories",
	} {
		if n := api.countPath(p); n != 0 {
			t.Errorf("%s was requested %d times, want 0", p, n)
		}
	}
}

func TestGitLabCatalogEmptyAccount(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups", jsonHandler(`[]`, ""))
	api.handle("/api/v4/projects", jsonHandler(`[]`, ""))

	c := newGitLabTestClient(t, reg, api, withGitLabToken)
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed for an account with nothing in it: %v", err)
	}
	if len(page.Repositories) != 0 {
		t.Errorf("Catalog = %v, want empty", repoNames(page))
	}
}

// GitLab explains a scope problem in "error"/"error_description", not in
// "message"; the reason must survive to the page.
func TestGitLabCatalogKeepsTheScopeError(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/team/registry/repositories", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"insufficient_scope","error_description":"The request requires higher privileges than provided by the access token."}`))
	})
	c := newGitLabTestClient(t, reg, api, withGitLabToken, func(o *Options) { o.CatalogOwners = []string{"team"} })
	_, err := c.Catalog(context.Background(), 100, "")
	var status *StatusError
	if !errors.As(err, &status) || !strings.Contains(status.Message, "insufficient_scope") {
		t.Fatalf("Catalog error = %v, want GitLab's insufficient_scope kept", err)
	}
}

// The next page is the same URL with X-Next-Page: it stays on the API host
// even when GitLab's external_url makes the Link point elsewhere.
func TestGitLabCatalogPagesWithXNextPage(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/team/registry/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			glRepos("", "team/b")(w, r)
			return
		}
		w.Header().Set("X-Next-Page", "2")
		glRepos("http://gitlab.internal.example.com/api/v4/groups/team/registry/repositories?page=2", "team/a")(w, r)
	})
	c := newGitLabTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got := repoNames(page); !reflect.DeepEqual(got, []string{"team/a", "team/b"}) {
		t.Fatalf("Catalog = %v, want both pages", got)
	}
}

func TestGitLabCatalogSkipsAGroupItCannotRead(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/public-org/registry/repositories", glStatus(http.StatusForbidden))
	api.handle("/api/v4/groups/team/registry/repositories", glRepos("", "team/api"))

	c := newGitLabTestClient(t, reg, api, withGitLabToken, func(o *Options) { o.CatalogOwners = []string{"public-org", "team"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got := repoNames(page); !reflect.DeepEqual(got, []string{"team/api"}) {
		t.Fatalf("Catalog = %v, want team/api", got)
	}
	if n := api.countPath("/api/v4/projects/public-org/registry/repositories"); n != 0 {
		t.Errorf("a forbidden group was retried as a project %d times, want 0", n)
	}
}

func TestGitLabCatalogNothingListed(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/gone/registry/repositories", glStatus(http.StatusNotFound))
	api.handle("/api/v4/projects/gone/registry/repositories", glStatus(http.StatusNotFound))

	c := newGitLabTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"gone"} })
	if _, err := c.Catalog(context.Background(), 100, ""); err == nil {
		t.Fatal("Catalog succeeded with nothing listable")
	}
}

func TestGitLabCatalogFollowsLinkPagination(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/team/registry/repositories", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "2":
			glRepos("https://elsewhere.example.com/api/v4/groups/team/registry/repositories?page=3", "team/b")(w, r)
		default:
			glRepos(api.URL()+"/api/v4/groups/team/registry/repositories?page=2&per_page=100", "team/a")(w, r)
		}
	})

	c := newGitLabTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team"} })
	// Page 2 links to another host: not followed, and the walk fails rather
	// than caching a truncated list as complete.
	if _, err := c.Catalog(context.Background(), 100, ""); err == nil {
		t.Fatal("Catalog succeeded with a refused next link, want the walk to fail")
	}
	if n := api.countPath("/api/v4/groups/team/registry/repositories"); n != 2 {
		t.Errorf("requested %d times, want 2: a next link to another host must not be followed", n)
	}
}

func TestGitLabCatalogRateLimitFailsTheWalk(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/team/registry/repositories", glRepos("", "team/api"))
	api.handle("/api/v4/groups/busy/registry/repositories", glStatus(http.StatusTooManyRequests))

	c := newGitLabTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team", "busy"} })
	if _, err := c.Catalog(context.Background(), 100, ""); err == nil {
		t.Fatal("Catalog succeeded with a rate-limited owner, want the walk to fail")
	}
}

func TestGitLabCatalogRejectsInvalidPaths(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/api/v4/groups/team/registry/repositories", glRepos("", "team/api", "team/Bad Name"))

	c := newGitLabTestClient(t, reg, api, func(o *Options) {
		o.CatalogOwners = []string{"../x", "a//b", "team/", "team"}
	})
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got := repoNames(page); !reflect.DeepEqual(got, []string{"team/api"}) {
		t.Fatalf("Catalog = %v, want team/api", got)
	}
	for _, r := range api.snapshot() {
		if r.Path != "/api/v4/groups/team/registry/repositories" {
			t.Errorf("unexpected request to %s", r.Path)
		}
	}
}

// There is no default GitLab: a self-managed registry whose api_url was
// forgotten would otherwise send its token to gitlab.com.
func TestNewRequiresTheGitLabAPI(t *testing.T) {
	t.Parallel()

	if _, err := New(Options{BaseURL: "https://registry.example.com", CatalogSource: "gitlab"}); err == nil {
		t.Fatal("New accepted a gitlab catalog without an API URL")
	}
}
