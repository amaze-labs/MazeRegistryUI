// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amaze-labs/MazeRegistryUI/internal/registry"
)

// maxCatalogEntries bounds how much of a very large catalog is held in memory.
// Registries bigger than this are still browsable; the listing is simply
// truncated, which is preferable to an unbounded allocation.
const maxCatalogEntries = 50000

// catalogWalkPageSize is the page size used to build the index: the largest
// the client asks for. The index is in memory either way, and the UI page
// size (50 by default) would turn a large catalog into a thousand requests.
const catalogWalkPageSize = 1000

// catalogRetryBackoff is the longest a failed refresh waits before the next
// one, while the previous list is served. Without it every page view would
// walk an upstream that is down or rate-limiting us; with it a transient
// failure still recovers quickly. A cache_ttl shorter than this wins.
const catalogRetryBackoff = 30 * time.Second

// catalogCache holds the full repository list per registry so filtering and
// pagination happen in memory. The Distribution API has no search endpoint, so
// the alternative is re-walking every catalog page on each keystroke.
type catalogCache struct {
	mu      sync.Mutex
	entries map[string]*catalogEntry
	log     *slog.Logger
	now     func() time.Time // the clock, replaced by tests
}

type catalogEntry struct {
	// load guards the fetch so a burst of requests triggers one walk, not many.
	load  sync.Mutex
	repos []string
	at    time.Time
	err   error
	// retryAt holds off the next refresh after one failed and the stale list
	// was served instead; zero when the last refresh succeeded.
	retryAt time.Time
	// tints maps each namespace to its palette slot. Guarded by
	// catalogCache.mu rather than load, so a page can read a colour while a
	// refresh is walking the catalog.
	tints map[string]string
}

// newCatalogCache returns an empty cache; a nil log discards its warnings.
func newCatalogCache(log *slog.Logger) *catalogCache {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &catalogCache{entries: make(map[string]*catalogEntry), log: log, now: time.Now}
}

func (c *catalogCache) entry(id string) *catalogEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[id]
	if !ok {
		e = &catalogEntry{}
		c.entries[id] = e
	}
	return e
}

// List returns the cached repository list, refreshing it when older than ttl.
// The catalog is walked catalogWalkPageSize entries at a time; pageSize is the
// fallback for a registry that refuses pages that large.
func (c *catalogCache) List(ctx context.Context, id string, client registry.Client, pageSize int, ttl time.Duration) ([]string, error) {
	e := c.entry(id)
	e.load.Lock()
	defer e.load.Unlock()

	now := c.now()
	if !e.at.IsZero() && now.Sub(e.at) < ttl {
		return e.repos, e.err
	}
	if e.repos != nil && now.Before(e.retryAt) {
		return e.repos, nil
	}

	repos, err := walkCatalog(ctx, client, catalogWalkPageSize)
	if pageSizeRejected(err) && pageSize < catalogWalkPageSize {
		// A Distribution whose catalog.maxentries is below the walk size
		// answers 400 rather than clamping; the configured UI page size is
		// the operator's way to fit under it.
		repos, err = walkCatalog(ctx, client, pageSize)
	}
	// Stamp the result when the walk ends: a slow walk must not eat into the
	// TTL or the back-off it starts.
	now = c.now()
	if err != nil && ctx.Err() != nil {
		// The visitor left, which says nothing about the registry: caching it
		// would show "context canceled" to everyone else. The next request walks.
		if e.repos != nil {
			return e.repos, nil
		}
		return nil, err
	}
	if err != nil {
		// Serve a stale list rather than an error page when we have one: a
		// momentarily unreachable registry should not blank the screen.
		if e.repos != nil {
			wait := min(ttl, catalogRetryBackoff)
			e.retryAt = now.Add(wait)
			c.log.Warn("catalog refresh failed, serving the previous list",
				"registry", id, "err", err, "retry_in", wait)
			return e.repos, nil
		}
		c.log.Warn("catalog listing failed", "registry", id, "err", err, "retry_in", ttl)
		e.at, e.err, e.repos = now, err, nil
		return nil, err
	}

	sort.Strings(repos)
	e.repos, e.err, e.at, e.retryAt = repos, nil, now, time.Time{}
	tints := assignTints(repos)
	c.mu.Lock()
	e.tints = tints
	c.mu.Unlock()
	return repos, nil
}

// Tint is the palette slot of a namespace on a registry. Slots are handed out
// in alphabetical namespace order, so up to eight namespaces never share a
// colour — hashing alone collides far too early (five namespaces in eight
// slots already give even odds of a clash). The price is that a new
// namespace can shift the colours after it, which is the lesser evil. Before
// the catalog has been listed once, the hash stands in.
func (c *catalogCache) Tint(id, ns string) string {
	c.mu.Lock()
	var t string
	if e := c.entries[id]; e != nil && e.tints != nil {
		t = e.tints[ns]
	}
	c.mu.Unlock()
	if t == "" {
		t = nsTint(ns)
	}
	return t
}

func assignTints(repos []string) map[string]string {
	out := map[string]string{}
	i := 0
	for _, r := range repos { // already sorted, so namespaces arrive in order
		ns, _ := splitRepo(r)
		if _, ok := out[ns]; ok {
			continue
		}
		if ns == "" {
			out[ns] = "tn"
			continue
		}
		out[ns] = "t" + string(rune('0'+i%tintCount))
		i++
	}
	return out
}

// Invalidate drops the cached list, used after a deletion.
func (c *catalogCache) Invalidate(id string) {
	e := c.entry(id)
	e.load.Lock()
	defer e.load.Unlock()
	e.at, e.retryAt = time.Time{}, time.Time{}
}

// walkCatalog follows the pagination cursor to the end of the catalog.
//
// A short page without a cursor is the end for a registry that follows the
// spec, but a registry that serves fewer entries than asked and sends no Link
// header looks exactly the same. So such a page is followed by one more
// request after its last item: an empty answer settles it, and so does an
// error or an answer that ignored the cursor (it starts with a name already
// collected) — the walk then ends where it would have ended anyway. A probe
// cut short because the caller left settles nothing, and is an error.
//
// The cursor comes from the registry, so it does not get to decide how long the
// walk lasts: a cursor seen before, a page of nothing but known names, or
// maxCatalogEntries pages end it too.
func walkCatalog(ctx context.Context, client registry.Client, pageSize int) ([]string, error) {
	if pageSize <= 0 {
		pageSize = 100
	}
	var (
		all     []string
		seen    = make(map[string]bool)
		cursors = make(map[string]bool)
		last    string
		probing bool
	)
	for range maxCatalogEntries {
		page, err := client.Catalog(ctx, pageSize, last)
		if err != nil {
			if probing && ctx.Err() == nil {
				return all, nil
			}
			return nil, err
		}
		if probing && (len(page.Repositories) == 0 || seen[page.Repositories[0].Name]) {
			return all, nil
		}
		known := len(all)
		for _, r := range page.Repositories {
			if seen[r.Name] {
				continue // a registry that ignores the cursor repeats itself
			}
			seen[r.Name] = true
			all = append(all, r.Name)
			if len(all) >= maxCatalogEntries {
				return all, nil
			}
		}
		if len(page.Repositories) > 0 && len(all) == known {
			return all, nil
		}
		switch {
		case page.NextLast != "" && !cursors[page.NextLast]:
			cursors[page.NextLast] = true
			last, probing = page.NextLast, false
		case page.NextLast == "" && len(page.Repositories) > 0 && len(page.Repositories) < pageSize:
			last, probing = page.Repositories[len(page.Repositories)-1].Name, true
		default:
			return all, nil
		}
	}
	return all, nil
}

// pageSizeRejected reports a registry refusing the requested page size.
func pageSizeRejected(err error) bool {
	var status *registry.StatusError
	return errors.As(err, &status) && status.StatusCode == http.StatusBadRequest
}

// filterRepos narrows the list to those containing every whitespace-separated
// term, case-insensitively. Multiple terms behave as AND, which is how people
// actually narrow down "team backend api".
func filterRepos(repos []string, query string) []string {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return repos
	}
	out := make([]string, 0, len(repos))
	for _, r := range repos {
		lower := strings.ToLower(r)
		match := true
		for _, t := range terms {
			if !strings.Contains(lower, t) {
				match = false
				break
			}
		}
		if match {
			out = append(out, r)
		}
	}
	return out
}
