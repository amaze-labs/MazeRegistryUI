// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newHubTestClient builds a client whose catalog comes from api, a fake
// Docker Hub API, while the registry itself is reg. It has no credentials
// unless mutate adds them.
func newHubTestClient(t *testing.T, reg, api *fakeRegistry, mutate ...func(*Options)) *client {
	t.Helper()
	return newTestClient(t, reg, append([]func(*Options){func(o *Options) {
		o.CatalogSource = "dockerhub"
		o.CatalogAPI = api.URL()
	}}, mutate...)...)
}

func withHubCredentials(o *Options) {
	o.Auth = AuthConfig{Type: "basic", Username: "ci-reader", Password: "pat-123"}
}

// hubJWT is a token shaped like Docker Hub's: only the exp claim matters.
func hubJWT(exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	payload, _ := json.Marshal(map[string]any{"exp": exp.Unix(), "sub": "x"})
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(payload) + ".sig"
}

// hubTokenHandler answers the PAT exchange when the body carries the
// expected credentials, and counts the exchanges.
func hubTokenHandler(t *testing.T, token string, calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("token exchange method = %s, want POST", r.Method)
		}
		var body struct{ Identifier, Secret string }
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil || body.Identifier != "ci-reader" || body.Secret != "pat-123" {
			t.Errorf("token exchange body = %s, want the configured username and password", raw)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q}`, token)
	}
}

func hubRepos(next string, repos ...string) http.HandlerFunc {
	type repo struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	}
	doc := struct {
		Next    *string `json:"next"`
		Results []repo  `json:"results"`
	}{Results: []repo{}}
	if next != "" {
		doc.Next = &next
	}
	for _, r := range repos {
		ns, name, _ := strings.Cut(r, "/")
		doc.Results = append(doc.Results, repo{ns, name})
	}
	body, _ := json.Marshal(doc)
	return jsonHandler(string(body), "")
}

func TestDockerHubCatalogPublicNamespacesNeedNoCredentials(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	reg.handle("/v2/_catalog", jsonHandler(`{"repositories":["should/not-appear"]}`, ""))
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))
	api.handle("/v2/namespaces/library/repositories", hubRepos("", "library/alpine", "library/busybox"))

	c := newHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team", "library"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"library/alpine", "library/busybox", "team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	if n := reg.countPath("/v2/_catalog"); n != 0 {
		t.Errorf("the registry's /v2/_catalog was requested %d times, want 0", n)
	}
	if n := api.countPath("/v2/auth/token"); n != 0 {
		t.Errorf("a token was exchanged %d times without credentials, want 0", n)
	}
	for _, r := range api.snapshot() {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("%s Authorization = %q, want none without credentials", r.Path, got)
		}
	}
	if q := api.lastFor(t, "/v2/namespaces/team/repositories").Query; q.Get("page_size") != "100" {
		t.Errorf("query = %v, want page_size=100", q)
	}
}

func TestDockerHubCatalogAutomatic(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	token := hubJWT(time.Now().Add(15 * time.Minute))
	var exchanges atomic.Int32
	api.handle("/v2/auth/token", hubTokenHandler(t, token, &exchanges))
	api.handle("/v2/user/", jsonHandler(`{"username":"ci-reader","type":"User"}`, ""))
	api.handle("/v2/user/orgs/", jsonHandler(`{"count":1,"next":null,"results":[{"orgname":"team"}]}`, ""))
	api.handle("/v2/namespaces/ci-reader/repositories", hubRepos("", "ci-reader/api"))
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))

	c := newHubTestClient(t, reg, api, withHubCredentials)
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"ci-reader/api", "team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	if n := exchanges.Load(); n != 1 {
		t.Errorf("the PAT was exchanged %d times, want 1", n)
	}
	for _, r := range api.snapshot() {
		if r.Path == "/v2/auth/token" {
			continue
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("%s Authorization = %q, want the exchanged token", r.Path, got)
		}
	}
}

func TestDockerHubCatalogReusesTheTokenUntilItExpires(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ttl  time.Duration
		want int32
	}{
		{"valid token is reused", 15 * time.Minute, 1},
		{"token about to expire is renewed", 30 * time.Second, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg, api := newFakeRegistry(t), newFakeRegistry(t)
			var exchanges atomic.Int32
			api.handle("/v2/auth/token", hubTokenHandler(t, hubJWT(time.Now().Add(tc.ttl)), &exchanges))
			api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))

			c := newHubTestClient(t, reg, api, withHubCredentials, func(o *Options) {
				o.CatalogOwners = []string{"team"}
				o.CacheTTL = time.Nanosecond // every Catalog call lists again
			})
			for range 2 {
				time.Sleep(time.Millisecond)
				if _, err := c.Catalog(context.Background(), 100, ""); err != nil {
					t.Fatalf("Catalog failed: %v", err)
				}
			}
			if n := api.countPath("/v2/namespaces/team/repositories"); n != 2 {
				t.Fatalf("the namespace was listed %d times, want 2", n)
			}
			if n := exchanges.Load(); n != tc.want {
				t.Errorf("the PAT was exchanged %d times, want %d", n, tc.want)
			}
		})
	}
}

func TestDockerHubCatalogFollowsNext(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/namespaces/team/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			hubRepos("https://elsewhere.example.com/v2/namespaces/team/repositories?page=3", "team/b")(w, r)
			return
		}
		hubRepos(api.URL()+"/v2/namespaces/team/repositories?page=2&page_size=100", "team/a")(w, r)
	})

	c := newHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"team/a", "team/b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	if n := api.countPath("/v2/namespaces/team/repositories"); n != 2 {
		t.Errorf("the namespace was requested %d times, want 2: the next link to another host must not be followed", n)
	}
}

func TestDockerHubCatalogBadCredentials(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"incorrect username or password","errinfo":{}}`)
	})
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))

	c := newHubTestClient(t, reg, api, withHubCredentials, func(o *Options) { o.CatalogOwners = []string{"team"} })
	_, err := c.Catalog(context.Background(), 100, "")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Catalog error = %v, want ErrUnauthorized", err)
	}
	var status *StatusError
	if !errors.As(err, &status) || status.Message != "incorrect username or password" {
		t.Errorf("Catalog error = %v, want Docker Hub's message kept", err)
	}
	if n := api.countPath("/v2/namespaces/team/repositories"); n != 0 {
		t.Errorf("the namespace was listed %d times after a failed exchange, want 0", n)
	}
}

func TestDockerHubCatalogSkipsAMissingNamespace(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/namespaces/gone/repositories", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))

	c := newHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"gone", "team"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
}

func TestDockerHubCatalogRateLimitFailsTheWalk(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/namespaces/busy/repositories", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))

	c := newHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"team", "busy"} })
	if _, err := c.Catalog(context.Background(), 100, ""); err == nil {
		t.Fatal("Catalog succeeded with a rate-limited namespace, want the walk to fail")
	}
}

func TestDockerHubCatalogRejectsInvalidNamespaces(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web", "team/Bad Name"))

	c := newHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"../x", "Team", "team"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"team/web"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want %v", got, want)
	}
	for _, r := range api.snapshot() {
		if r.Path != "/v2/namespaces/team/repositories" {
			t.Errorf("unexpected request to %s", r.Path)
		}
	}
}

func TestNewDefaultsTheDockerHubAPI(t *testing.T) {
	t.Parallel()

	cl, err := New(Options{BaseURL: "https://registry-1.docker.io", CatalogSource: "dockerhub"})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if got := cl.(*client).opts.CatalogAPI; got != "https://hub.docker.com" {
		t.Errorf("CatalogAPI = %q, want https://hub.docker.com", got)
	}
}

// Docker Hub serves anonymous clients only the first 100 entries of a list:
// the next page answers 403 "pagination offset too large for anonymous
// requests". That truncates the namespace; it must not drop it.
func TestDockerHubCatalogKeepsWhatAnonymousPagingReached(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/namespaces/library/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"pagination offset too large for anonymous requests; sign in to page further","errinfo":{}}`)
			return
		}
		hubRepos(api.URL()+"/v2/namespaces/library/repositories?page=2&page_size=100", "library/alpine")(w, r)
	})

	c := newHubTestClient(t, reg, api, func(o *Options) { o.CatalogOwners = []string{"library"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got, want := repoNames(page), []string{"library/alpine"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Catalog = %v, want the first page kept", got)
	}
}

// A token Docker Hub stops accepting before its exp — the PAT was rotated, or
// the clock is behind — is dropped and the request retried once with a fresh
// one, rather than failing every refresh until the cached token expires.
func TestDockerHubCatalogRenewsARejectedToken(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	var exchanges atomic.Int32
	tokens := []string{hubJWT(time.Now().Add(time.Hour)), hubJWT(time.Now().Add(2 * time.Hour))}
	api.handle("/v2/auth/token", func(w http.ResponseWriter, r *http.Request) {
		n := exchanges.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q}`, tokens[min(int(n), 2)-1])
	})
	api.handle("/v2/namespaces/team/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tokens[1] {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		hubRepos("", "team/web")(w, r)
	})

	c := newHubTestClient(t, reg, api, withHubCredentials, func(o *Options) { o.CatalogOwners = []string{"team"} })
	page, err := c.Catalog(context.Background(), 100, "")
	if err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if got := repoNames(page); !reflect.DeepEqual(got, []string{"team/web"}) {
		t.Fatalf("Catalog = %v, want team/web", got)
	}
	if n := exchanges.Load(); n != 2 {
		t.Errorf("the PAT was exchanged %d times, want 2: the rejected token renewed once", n)
	}
}

// A failed login is about the credential, not about one namespace: it ends
// the walk after one attempt instead of being retried per namespace.
func TestDockerHubCatalogFailedLoginEndsTheWalk(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	c := newHubTestClient(t, reg, api, withHubCredentials, func(o *Options) { o.CatalogOwners = []string{"a1", "b2", "c3"} })
	if _, err := c.Catalog(context.Background(), 100, ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Catalog error = %v, want ErrUnauthorized", err)
	}
	if n := api.countPath("/v2/auth/token"); n != 1 {
		t.Errorf("the login was attempted %d times, want 1", n)
	}
}

// The login carries the PAT in its body, which Go replays on a 307/308: a
// redirect must not take it anywhere.
func TestDockerHubLoginDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	reg, api, elsewhere := newFakeRegistry(t), newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/auth/token", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL()+"/v2/auth/token", http.StatusTemporaryRedirect)
	})
	c := newHubTestClient(t, reg, api, withHubCredentials, func(o *Options) { o.CatalogOwners = []string{"team"} })
	if _, err := c.Catalog(context.Background(), 100, ""); err == nil {
		t.Fatal("Catalog succeeded through a redirected login")
	}
	if n := elsewhere.total(); n != 0 {
		t.Errorf("the redirect target received %d requests, want 0", n)
	}
}

func TestDockerHubCredentialsNeedBasicAuth(t *testing.T) {
	t.Parallel()

	reg, api := newFakeRegistry(t), newFakeRegistry(t)
	api.handle("/v2/namespaces/team/repositories", hubRepos("", "team/web"))
	c := newHubTestClient(t, reg, api, func(o *Options) {
		o.Auth = AuthConfig{Type: "none", Username: "ci-reader", Password: "pat-123"}
		o.CatalogOwners = []string{"team"}
	})
	if _, err := c.Catalog(context.Background(), 100, ""); err != nil {
		t.Fatalf("Catalog failed: %v", err)
	}
	if n := api.countPath("/v2/auth/token"); n != 0 {
		t.Errorf("logged in %d times with auth.type none, want 0", n)
	}
}

func TestTruncatedDockerHubListingIsLogged(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"next":"` + srv.URL + r.URL.Path + `","results":[{"name":"app"}]}`))
	}))
	t.Cleanup(srv.Close)

	var log strings.Builder
	c := newTestClient(t, newFakeRegistry(t), func(o *Options) { o.CatalogSource, o.CatalogAPI = CatalogSourceDockerHub, srv.URL })
	c.log = slog.New(slog.NewTextHandler(&log, nil))
	items, err := hubList[hubRepository](context.Background(), c, "/v2/x")
	if err != nil || len(items) != maxDockerHubPages {
		t.Fatalf("listing = %d items, %v, want the first %d pages", len(items), err, maxDockerHubPages)
	}
	if !strings.Contains(log.String(), "truncated") {
		t.Fatalf("log = %q, want a warning that the listing is truncated", log.String())
	}
}
