// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amaze-labs/MazeRegistryUI/internal/registry"
)

func TestWalkCatalogFollowsThePagination(t *testing.T) {
	t.Parallel()

	pages := map[string]*registry.CatalogPage{
		"":  {Repositories: []registry.Repository{{Name: "a"}, {Name: "b"}}, NextLast: "b"},
		"b": {Repositories: []registry.Repository{{Name: "c"}}},
	}
	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, _ int, last string) (*registry.CatalogPage, error) {
		p, ok := pages[last]
		if !ok {
			return nil, fmt.Errorf("unexpected cursor %q", last)
		}
		return p, nil
	}

	got, err := walkCatalog(context.Background(), f, 10)
	if err != nil {
		t.Fatalf("walkCatalog failed: %v", err)
	}
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("walkCatalog = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("walkCatalog = %v, want %v", got, want)
		}
	}
}

// A registry that keeps returning a full page with the same cursor must not
// spin the walker forever.
func TestWalkCatalogTerminatesOnAStuckCursor(t *testing.T) {
	t.Parallel()

	var calls int
	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, _ int, _ string) (*registry.CatalogPage, error) {
		calls++
		if calls > 100 {
			return nil, errors.New("the walker never stopped")
		}
		return &registry.CatalogPage{
			Repositories: []registry.Repository{{Name: "a"}, {Name: "b"}},
			NextLast:     "b",
		}, nil
	}

	got, err := walkCatalog(context.Background(), f, 2)
	if err != nil {
		t.Fatalf("walkCatalog failed: %v", err)
	}
	if calls != 2 {
		t.Fatalf("the walker made %d requests, want 2: the second page repeats the cursor and must stop it", calls)
	}
	if len(got) != 2 {
		t.Fatalf("walkCatalog = %v, want each repository once although the page was served twice", got)
	}
}

// Repeated names do not count towards the entry cap, so something else has to
// end the walk when the cursor never settles.
func TestWalkCatalogTerminatesOnACursorThatNeverSettles(t *testing.T) {
	t.Parallel()

	page := []registry.Repository{{Name: "a"}, {Name: "b"}}
	for name, tc := range map[string]struct {
		repos  []registry.Repository
		cursor func(call int) string
		want   int
	}{
		"two cursors in turn, same names":     {page, func(n int) string { return []string{"x", "y"}[n%2] }, 2},
		"a new cursor each time, same names":  {page, strconv.Itoa, 2},
		"two cursors in turn, empty pages":    {nil, func(n int) string { return []string{"x", "y"}[n%2] }, 0},
		"a new cursor each time, empty pages": {nil, strconv.Itoa, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls int
			f := newFakeClient()
			f.CatalogFn = func(context.Context, int, string) (*registry.CatalogPage, error) {
				if calls++; calls > maxCatalogEntries {
					return nil, errors.New("the walker never stopped")
				}
				return &registry.CatalogPage{Repositories: tc.repos, NextLast: tc.cursor(calls)}, nil
			}
			got, err := walkCatalog(context.Background(), f, 2)
			if err != nil || len(got) != tc.want {
				t.Fatalf("walkCatalog = %v, %v after %d requests, want %d names", got, err, calls, tc.want)
			}
		})
	}
}

func TestWalkCatalogRespectsTheEntryCap(t *testing.T) {
	t.Parallel()

	// A registry with an unbounded catalog: every page is full and the cursor
	// keeps advancing.
	var n int
	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, size int, _ string) (*registry.CatalogPage, error) {
		page := &registry.CatalogPage{}
		for range size {
			n++
			page.Repositories = append(page.Repositories, registry.Repository{Name: fmt.Sprintf("r%08d", n)})
		}
		page.NextLast = page.Repositories[len(page.Repositories)-1].Name
		return page, nil
	}

	got, err := walkCatalog(context.Background(), f, 1000)
	if err != nil {
		t.Fatalf("walkCatalog failed: %v", err)
	}
	if len(got) != maxCatalogEntries {
		t.Fatalf("walkCatalog collected %d names, want it capped at %d", len(got), maxCatalogEntries)
	}
}

func TestWalkCatalogDefaultsThePageSize(t *testing.T) {
	t.Parallel()

	var asked int
	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, size int, _ string) (*registry.CatalogPage, error) {
		asked = size
		return &registry.CatalogPage{}, nil
	}
	if _, err := walkCatalog(context.Background(), f, 0); err != nil {
		t.Fatalf("walkCatalog failed: %v", err)
	}
	if asked != 100 {
		t.Fatalf("walkCatalog asked for a page of %d, want the default of 100", asked)
	}
}

func TestWalkCatalogPropagatesErrors(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.CatalogFn = func(context.Context, int, string) (*registry.CatalogPage, error) {
		return nil, registry.ErrUnauthorized
	}
	if _, err := walkCatalog(context.Background(), f, 10); !errors.Is(err, registry.ErrUnauthorized) {
		t.Fatalf("walkCatalog error = %v, want ErrUnauthorized", err)
	}
}

func TestCatalogCacheSortsAndCaches(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.Repos = []string{"z", "a", "m"}
	c := newCatalogCache(nil)

	got, err := c.List(context.Background(), "local", f, 10, time.Minute)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(got) != 3 || got[0] != "a" || got[2] != "z" {
		t.Fatalf("List = %v, want it sorted", got)
	}

	if _, err := c.List(context.Background(), "local", f, 10, time.Minute); err != nil {
		t.Fatalf("second List failed: %v", err)
	}
	if f.CatalogCalls != 1 {
		t.Fatalf("the catalog was walked %d times, want 1 inside the TTL", f.CatalogCalls)
	}
}

func TestCatalogCacheRefreshesAfterTheTTL(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.Repos = []string{"a"}
	c := newCatalogCache(nil)
	ctx := context.Background()

	if _, err := c.List(ctx, "local", f, 10, 0); err != nil {
		t.Fatalf("List failed: %v", err)
	}
	// A zero TTL means every call is a refresh.
	if _, err := c.List(ctx, "local", f, 10, 0); err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if f.CatalogCalls != 2 {
		t.Fatalf("the catalog was walked %d times, want 2 with a zero TTL", f.CatalogCalls)
	}
}

func TestCatalogCacheServesStaleOnFailure(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.Repos = []string{"a", "b"}
	c := newCatalogCache(nil)
	ctx := context.Background()

	if _, err := c.List(ctx, "local", f, 10, time.Minute); err != nil {
		t.Fatalf("the warm-up List failed: %v", err)
	}
	f.CatalogFn = func(context.Context, int, string) (*registry.CatalogPage, error) {
		return nil, errors.New("registry unreachable")
	}

	got, err := c.List(ctx, "local", f, 10, 0)
	if err != nil {
		t.Fatalf("List returned an error instead of the stale list: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("List = %v, want the two cached names", got)
	}
}

// failAfterWarmUp fills c for "local" from f, then makes f fail and moves the
// clock past ttl, so the next List is a refresh that falls back to the stale
// list. It returns the clock, for the test to move on.
func failAfterWarmUp(t *testing.T, c *catalogCache, f *fakeClient, ttl time.Duration) *time.Time {
	t.Helper()
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return clock }

	f.Repos = []string{"a", "b"}
	if _, err := c.List(context.Background(), "local", f, 10, ttl); err != nil {
		t.Fatalf("the warm-up List failed: %v", err)
	}
	f.CatalogFn = func(context.Context, int, string) (*registry.CatalogPage, error) {
		return nil, errors.New("registry unreachable")
	}
	clock = clock.Add(ttl + time.Second)
	return &clock
}

func TestCatalogCacheBacksOffAfterAFailedRefresh(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		ttl     time.Duration
		backOff time.Duration
	}{
		{"long ttl waits the back-off", time.Hour, catalogRetryBackoff},
		{"short ttl waits the ttl", 10 * time.Second, 10 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeClient()
			c := newCatalogCache(nil)
			clock := failAfterWarmUp(t, c, f, tc.ttl)
			ctx := context.Background()

			for range 3 {
				got, err := c.List(ctx, "local", f, 10, tc.ttl)
				if err != nil || len(got) != 2 {
					t.Fatalf("List = %v, %v, want the stale list", got, err)
				}
			}
			if f.CatalogCalls != 2 {
				t.Fatalf("the catalog was walked %d times, want 2: the warm-up and one failed refresh", f.CatalogCalls)
			}

			*clock = clock.Add(tc.backOff - 2*time.Second)
			if _, err := c.List(ctx, "local", f, 10, tc.ttl); err != nil {
				t.Fatalf("List failed: %v", err)
			}
			if f.CatalogCalls != 2 {
				t.Fatalf("the catalog was walked %d times before the back-off passed, want 2", f.CatalogCalls)
			}

			*clock = clock.Add(2 * time.Second)
			f.CatalogFn = nil
			f.Repos = []string{"a", "b", "c"}
			got, err := c.List(ctx, "local", f, 10, tc.ttl)
			if err != nil || len(got) != 3 {
				t.Fatalf("List = %v, %v, want the refreshed list once the back-off passed", got, err)
			}
			if f.CatalogCalls != 3 {
				t.Fatalf("the catalog was walked %d times, want 3", f.CatalogCalls)
			}
		})
	}
}

func TestCatalogCacheInvalidateSkipsTheBackOff(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	c := newCatalogCache(nil)
	failAfterWarmUp(t, c, f, time.Minute)
	ctx := context.Background()

	if _, err := c.List(ctx, "local", f, 10, time.Minute); err != nil {
		t.Fatalf("List failed: %v", err)
	}
	c.Invalidate("local")
	if _, err := c.List(ctx, "local", f, 10, time.Minute); err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if f.CatalogCalls != 3 {
		t.Fatalf("the catalog was walked %d times, want 3: an invalidation refreshes at once", f.CatalogCalls)
	}
}

func TestCatalogCacheLogsAFailedRefresh(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	f := newFakeClient()
	c := newCatalogCache(slog.New(slog.NewTextHandler(&buf, nil)))
	failAfterWarmUp(t, c, f, time.Minute)

	if _, err := c.List(context.Background(), "local", f, 10, time.Minute); err != nil {
		t.Fatalf("List failed: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"level=WARN", "registry=local", "registry unreachable", "retry_in=30s"} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q does not contain %q", out, want)
		}
	}
}

func TestCatalogCacheReportsFailureWithNothingCached(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.CatalogFn = func(context.Context, int, string) (*registry.CatalogPage, error) {
		return nil, errors.New("registry unreachable")
	}
	c := newCatalogCache(nil)
	if _, err := c.List(context.Background(), "local", f, 10, time.Minute); err == nil {
		t.Fatal("List succeeded with nothing cached and an unreachable registry")
	}
}

func TestCatalogCacheInvalidate(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.Repos = []string{"a"}
	c := newCatalogCache(nil)
	ctx := context.Background()

	if _, err := c.List(ctx, "local", f, 10, time.Minute); err != nil {
		t.Fatalf("List failed: %v", err)
	}
	c.Invalidate("local")
	if _, err := c.List(ctx, "local", f, 10, time.Minute); err != nil {
		t.Fatalf("List after Invalidate failed: %v", err)
	}
	if f.CatalogCalls != 2 {
		t.Fatalf("the catalog was walked %d times, want 2 after an invalidation", f.CatalogCalls)
	}
}

func TestCatalogCacheKeepsRegistriesApart(t *testing.T) {
	t.Parallel()

	a, b := newFakeClient(), newFakeClient()
	a.Repos = []string{"from-a"}
	b.Repos = []string{"from-b"}
	c := newCatalogCache(nil)
	ctx := context.Background()

	gotA, err := c.List(ctx, "a", a, 10, time.Minute)
	if err != nil {
		t.Fatalf("List(a) failed: %v", err)
	}
	gotB, err := c.List(ctx, "b", b, 10, time.Minute)
	if err != nil {
		t.Fatalf("List(b) failed: %v", err)
	}
	if gotA[0] != "from-a" || gotB[0] != "from-b" {
		t.Fatalf("the two registries share a cache entry: %v / %v", gotA, gotB)
	}
}

// A burst of concurrent requests must collapse into one walk, not one per
// caller.
func TestCatalogCacheCollapsesConcurrentLoads(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	var mu sync.Mutex
	calls := 0

	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, _ int, last string) (*registry.CatalogPage, error) {
		if last != "" {
			return &registry.CatalogPage{}, nil // nothing after the first page
		}
		mu.Lock()
		calls++
		mu.Unlock()
		once.Do(func() { close(started) })
		<-release
		return &registry.CatalogPage{Repositories: []registry.Repository{{Name: "a"}}}, nil
	}

	c := newCatalogCache(nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.List(context.Background(), "local", f, 10, time.Minute)
		}()
	}
	<-started
	close(release)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("the catalog was walked %d times for 8 concurrent readers, want 1", calls)
	}
}

func TestServerConcurrentRequests(t *testing.T) {
	t.Parallel()

	s, fakes := newTestServer(t, testConfigYAML)
	f := fakes["local"]
	f.Repos = []string{"app", "team/api"}
	f.TagList["app"] = []string{"latest", "v1"}
	f.Imgs["app:latest"] = sampleImage("app", "latest")

	paths := []string{
		"/", "/healthz", "/r/local", "/r/local?q=app",
		"/r/local/repo/app", "/r/local/image/app?ref=latest",
		"/x/catalog/local", "/x/tags/local/app", "/x/tag/local/app?t=latest",
		"/x/reporow/local/app", "/x/health/local",
	}

	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := get(t, s, paths[i%len(paths)])
			if rec.Code >= 500 {
				t.Errorf("GET %s = %d", paths[i%len(paths)], rec.Code)
			}
		}(i)
	}
	wg.Wait()
}

func TestAcquireHonoursCancellation(t *testing.T) {
	t.Parallel()

	s, _ := newTestServer(t, testConfigYAML)

	// Fill the per-registry limiter.
	releases := make([]func(), 0, perRegistryConcurrency)
	for range perRegistryConcurrency {
		release, ok := s.acquire(context.Background(), "local")
		if !ok {
			t.Fatal("acquire failed while the limiter still had room")
		}
		releases = append(releases, release)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := s.acquire(ctx, "local"); ok {
		t.Fatal("acquire succeeded on a cancelled context with the limiter full")
	}

	for _, release := range releases {
		release()
	}
	if _, ok := s.acquire(context.Background(), "local"); !ok {
		t.Fatal("acquire failed after every slot was released")
	}
}

func TestAcquireUnknownRegistryIsUnlimited(t *testing.T) {
	t.Parallel()

	s, _ := newTestServer(t, testConfigYAML)
	release, ok := s.acquire(context.Background(), "ghost")
	if !ok {
		t.Fatal("acquire on an unknown registry failed, want it to be a no-op")
	}
	release()
}

func TestHealthCacheExpiry(t *testing.T) {
	t.Parallel()

	h := newHealthCache()
	h.ttl = time.Millisecond
	h.set("local", healthState{State: "ok"})
	if _, ok := h.get("local"); !ok {
		t.Fatal("the entry is missing immediately after it was set")
	}

	// Age the entry instead of sleeping.
	h.mu.Lock()
	st := h.state["local"]
	st.At = time.Now().Add(-time.Hour)
	h.state["local"] = st
	h.mu.Unlock()

	if _, ok := h.get("local"); ok {
		t.Fatal("an entry older than the TTL was served")
	}
	if _, ok := h.get("unknown"); ok {
		t.Fatal("get on an unknown registry reported a hit")
	}
}

func TestRandomTokenAndAssetToken(t *testing.T) {
	t.Parallel()

	a, b := randomToken(), randomToken()
	if a == b {
		t.Fatal("randomToken returned the same value twice")
	}
	if len(a) != 32 {
		t.Fatalf("randomToken returned %d characters, want 32 hex characters", len(a))
	}
	if assetToken() == "" {
		t.Fatal("assetToken is empty; static assets would lose their cache-busting parameter")
	}
}

func TestNewNonceIsUnique(t *testing.T) {
	t.Parallel()

	seen := make(map[string]bool, 64)
	for range 64 {
		n := newNonce()
		if n == "" {
			t.Fatal("newNonce returned an empty string")
		}
		if seen[n] {
			t.Fatalf("newNonce returned %q twice", n)
		}
		seen[n] = true
	}
}

func TestRunServesAndShutsDown(t *testing.T) {
	t.Parallel()

	raw := strings.Replace(testConfigYAML, `  addr: ":0"`, `  addr: "127.0.0.1:0"`, 1)
	s, _ := newTestServer(t, raw)

	// Listen ourselves so the port is known, then hand the address to Run.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port failed: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("releasing the port failed: %v", err)
	}
	s.cfg.Server.Addr = addr

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	// Poll until the listener is up rather than sleeping a fixed interval.
	var resp *http.Response
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = http.Get("http://" + addr + "/healthz")
		if err == nil {
			break
		}
	}
	if err != nil {
		cancel()
		t.Fatalf("the server never accepted a connection on %s: %v", addr, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after a clean shutdown, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s of the context being cancelled")
	}
}

func TestRunReportsAListenFailure(t *testing.T) {
	t.Parallel()

	s, _ := newTestServer(t, testConfigYAML)
	s.cfg.Server.Addr = "127.0.0.1:not-a-port"

	err := s.Run(context.Background())
	if err == nil {
		t.Fatal("Run succeeded with an unusable listen address")
	}
}

func TestAccessLogRecordsTheStatus(t *testing.T) {
	t.Parallel()

	raw := strings.Replace(testConfigYAML, `  addr: ":0"`, "  addr: \":0\"\n  access_log: true", 1)
	s, _ := newTestServer(t, raw)

	var buf bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// An explicit WriteHeader, so the recorder has something to capture.
	assertStatus(t, get(t, s, "/r/ghost"), http.StatusNotFound)

	line := buf.String()
	for _, want := range []string{"status=404", "path=/r/ghost", "method=GET", "bytes="} {
		assertContains(t, line, want, "the access log line")
	}

	// Static assets are deliberately not logged.
	buf.Reset()
	get(t, s, "/static/app.css")
	if buf.Len() != 0 {
		t.Errorf("a static asset produced an access log line: %s", buf.String())
	}
}

// A registry that serves fewer entries than asked and no Link header looks
// exactly like one that has run out. One more request after the last item
// tells the two apart.
func TestWalkCatalogProbesAShortPageWithoutCursor(t *testing.T) {
	t.Parallel()

	pages := map[string][]string{"": {"a", "b"}, "b": {"c", "d"}, "d": nil}
	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, _ int, last string) (*registry.CatalogPage, error) {
		names, ok := pages[last]
		if !ok {
			return nil, fmt.Errorf("unexpected cursor %q", last)
		}
		page := &registry.CatalogPage{}
		for _, n := range names {
			page.Repositories = append(page.Repositories, registry.Repository{Name: n})
		}
		return page, nil // capped at two, never a cursor
	}

	got, err := walkCatalog(context.Background(), f, 10)
	if err != nil {
		t.Fatalf("walkCatalog failed: %v", err)
	}
	if strings.Join(got, ",") != "a,b,c,d" {
		t.Fatalf("walkCatalog = %v, want a,b,c,d: a short page without a cursor was taken for the end", got)
	}
}

func TestWalkCatalogStopsWhenTheProbeIgnoresTheCursor(t *testing.T) {
	t.Parallel()

	var calls int
	f := newFakeClient()
	f.CatalogFn = func(context.Context, int, string) (*registry.CatalogPage, error) {
		calls++
		return &registry.CatalogPage{Repositories: []registry.Repository{{Name: "a"}, {Name: "b"}}}, nil
	}

	got, err := walkCatalog(context.Background(), f, 10)
	if err != nil {
		t.Fatalf("walkCatalog failed: %v", err)
	}
	if strings.Join(got, ",") != "a,b" || calls != 2 {
		t.Fatalf("walkCatalog = %v after %d calls, want a,b after 2 (one probe, answer ignored)", got, calls)
	}
}

func TestCatalogListFallsBackWhenThePageSizeIsRejected(t *testing.T) {
	t.Parallel()

	var sizes []int
	f := newFakeClient()
	f.CatalogFn = func(_ context.Context, n int, _ string) (*registry.CatalogPage, error) {
		sizes = append(sizes, n)
		if n > 50 { // a Distribution with catalog.maxentries: 50
			return nil, &registry.StatusError{Method: "GET", URL: "/v2/_catalog", StatusCode: 400, Code: "PAGINATION_NUMBER_INVALID"}
		}
		return &registry.CatalogPage{Repositories: []registry.Repository{{Name: "team/api"}}}, nil
	}

	got, err := newCatalogCache(nil).List(context.Background(), "local", f, 50, time.Minute)
	if err != nil {
		t.Fatalf("List failed: %v (a rejected page size must fall back to ui.catalog_page_size)", err)
	}
	if len(got) != 1 || sizes[0] != catalogWalkPageSize || sizes[1] != 50 {
		t.Fatalf("List = %v with page sizes %v, want team/api asked at %d then 50", got, sizes, catalogWalkPageSize)
	}
}

// --- cancelled requests -------------------------------------------------------

// ctxAwareCatalog answers like a healthy registry, unless the request was
// abandoned.
func ctxAwareCatalog(names ...string) func(context.Context, int, string) (*registry.CatalogPage, error) {
	return func(ctx context.Context, _ int, last string) (*registry.CatalogPage, error) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("registry: GET: %w", err)
		}
		page := &registry.CatalogPage{}
		if last == "" {
			for _, n := range names {
				page.Repositories = append(page.Repositories, registry.Repository{Name: n})
			}
		}
		return page, nil
	}
}

func cancelledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestCatalogCacheDoesNotKeepACancelledFirstWalk(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.CatalogFn = ctxAwareCatalog("team/api")
	c := newCatalogCache(nil)

	if _, err := c.List(cancelledContext(), "local", f, 10, time.Hour); err == nil {
		t.Fatal("List succeeded on a cancelled context")
	}
	got, err := c.List(context.Background(), "local", f, 10, time.Hour)
	if err != nil || len(got) != 1 {
		t.Fatalf("List after an abandoned request = %v, %v, want the catalog", got, err)
	}
}

func TestCatalogCacheDoesNotBackOffAfterACancelledRefresh(t *testing.T) {
	t.Parallel()

	f := newFakeClient()
	f.CatalogFn = ctxAwareCatalog("a")
	c := newCatalogCache(nil)
	now := time.Now()
	c.now = func() time.Time { return now }
	if _, err := c.List(context.Background(), "local", f, 10, time.Minute); err != nil {
		t.Fatalf("the warm-up List failed: %v", err)
	}

	f.CatalogFn = ctxAwareCatalog("a", "b")
	now = now.Add(2 * time.Minute)
	if got, err := c.List(cancelledContext(), "local", f, 10, time.Minute); err != nil || len(got) != 1 {
		t.Fatalf("List on a cancelled refresh = %v, %v, want the stale list", got, err)
	}
	got, err := c.List(context.Background(), "local", f, 10, time.Minute)
	if err != nil || len(got) != 2 {
		t.Fatalf("List = %v, %v, want a refresh right after the abandoned one", got, err)
	}
}

func TestWalkCatalogCancelledProbeIsNotTheEnd(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	f := newFakeClient()
	f.CatalogFn = func(ctx context.Context, _ int, last string) (*registry.CatalogPage, error) {
		if last != "" {
			cancel()
			return nil, ctx.Err()
		}
		return &registry.CatalogPage{Repositories: []registry.Repository{{Name: "a"}}}, nil
	}
	if got, err := walkCatalog(ctx, f, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("walkCatalog = %v, %v, want context.Canceled: the list may be incomplete", got, err)
	}
}
