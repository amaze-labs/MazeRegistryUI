// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

// The GitLab catalog. GitLab reserves /v2/_catalog to instance administrators,
// so the list comes from the GitLab REST API instead: the registry
// repositories of each configured group or project, or of every group the
// token's user belongs to plus the user's own projects.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// CatalogSourceGitLab lists repositories with the GitLab REST API.
const CatalogSourceGitLab = "gitlab"

const (
	gitlabCatalogKey   = "catalog|gitlab"
	maxGitLabPages     = 100
	maxGitLabPageBytes = 8 << 20
)

// gitlabPathPattern is the shape of a GitLab group or project full path.
// Paths go into a URL (as one escaped segment), so anything else is refused
// before a request.
var gitlabPathPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$`)

type gitlabRepository struct {
	Path string `json:"path"`
}

// gitlabOwner is one group or project to list. kind is "groups", "projects",
// or "" when a configured path may be either: a group is tried first.
type gitlabOwner struct {
	kind string
	path string
}

// gitlabRepositories returns every registry repository of the configured
// owners — or, with none configured, of the user's groups and own projects —
// sorted and deduplicated, with the same skip rules as GitHub (ownerWalk).
func (c *client) gitlabRepositories(ctx context.Context) ([]string, error) {
	if v, ok := c.cache.get(gitlabCatalogKey); ok {
		if names, ok := v.([]string); ok {
			return names, nil
		}
	}

	var owners []gitlabOwner
	if len(c.opts.CatalogOwners) == 0 {
		var err error
		if owners, err = c.gitlabOwnOwners(ctx); err != nil {
			return nil, err
		}
		if len(owners) == 0 {
			// An account with no groups and no projects: an empty catalog,
			// not an error.
			names := []string{}
			c.cache.set(gitlabCatalogKey, cacheScopeGlobal, names, c.opts.CacheTTL)
			return names, nil
		}
	} else {
		for _, p := range c.opts.CatalogOwners {
			owners = append(owners, gitlabOwner{path: p})
		}
	}

	walk := &ownerWalk{ctx: ctx, c: c, source: "GitLab"}
	seen := make(map[string]bool)
	var names []string
	listed := 0
	for _, owner := range owners {
		if !gitlabPathPattern.MatchString(owner.path) {
			c.log.Warn("registry: skipping invalid GitLab path", "registry", c.opts.Name, "owner", owner.path)
			continue
		}
		repos, err := c.gitlabOwnerRepositories(ctx, owner)
		if err != nil {
			if err := walk.skip(owner.path, err); err != nil {
				return nil, err
			}
			continue
		}
		listed++
		for _, r := range repos {
			name := strings.ToLower(r.Path)
			if err := validateRepository(name); err != nil {
				c.log.Debug("registry: ignoring GitLab repository", "registry", c.opts.Name, "name", name, "err", err)
				continue
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	if listed == 0 {
		return nil, walk.failure()
	}

	sort.Strings(names)
	c.cache.set(gitlabCatalogKey, cacheScopeGlobal, names, c.opts.CacheTTL)
	return names, nil
}

// gitlabOwnerRepositories lists one owner's registry repositories. A path of
// unknown kind is tried as a group, then — only if no such group exists — as
// a project; a group the user may not read (403) is not retried.
func (c *client) gitlabOwnerRepositories(ctx context.Context, owner gitlabOwner) ([]gitlabRepository, error) {
	list := func(kind string) ([]gitlabRepository, error) {
		return gitlabList[gitlabRepository](ctx, c, "/api/v4/"+kind+"/"+url.PathEscape(owner.path)+"/registry/repositories?per_page=100")
	}
	if owner.kind != "" {
		return list(owner.kind)
	}
	repos, err := list("groups")
	if errors.Is(err, ErrNotFound) {
		return list("projects")
	}
	return repos, err
}

// gitlabOwnOwners is every group the token's user is a member of plus the
// projects it owns, without what a listed group already covers.
func (c *client) gitlabOwnOwners(ctx context.Context) ([]gitlabOwner, error) {
	groups, err := gitlabList[struct {
		FullPath string `json:"full_path"`
	}](ctx, c, "/api/v4/groups?min_access_level=10&per_page=100")
	if err != nil {
		return nil, err
	}
	projects, err := gitlabList[struct {
		Path     string `json:"path_with_namespace"`
		Registry string `json:"container_registry_access_level"`
	}](ctx, c, "/api/v4/projects?owned=true&per_page=100")
	if err != nil {
		return nil, err
	}

	// A group's list already includes its subgroups and their projects, so
	// only the outermost groups are walked, and owned projects only outside
	// them. Sorting puts every group before its subgroups.
	sort.Slice(groups, func(i, j int) bool { return groups[i].FullPath < groups[j].FullPath })
	var owners []gitlabOwner
	var listed []string
	within := func(path string) bool {
		for _, g := range listed {
			if strings.HasPrefix(path, g+"/") {
				return true
			}
		}
		return false
	}
	for _, g := range groups {
		if g.FullPath == "" || within(g.FullPath) {
			continue
		}
		listed = append(listed, g.FullPath)
		owners = append(owners, gitlabOwner{kind: "groups", path: g.FullPath})
	}
	for _, p := range projects {
		if p.Path == "" || p.Registry == "disabled" || within(p.Path) {
			continue
		}
		owners = append(owners, gitlabOwner{kind: "projects", path: p.Path})
	}
	return owners, nil
}

// gitlabList reads every page of a GitLab list endpoint. The next page is the
// same URL with X-Next-Page, which stays on the API host by construction;
// GitLab builds its Link header from its own external_url, which behind a
// proxy may name another host or scheme. A Link that cannot be followed, or
// the page cap, fails the list: truncated, it would be cached as complete.
func gitlabList[T any](ctx context.Context, c *client, path string) ([]T, error) {
	var out []T
	next := c.opts.CatalogAPI + path
	for page := 0; next != ""; page++ {
		if page == maxGitLabPages {
			return nil, fmt.Errorf("registry: %s has more than %d pages", sanitiseURL(next), maxGitLabPages)
		}
		current := next
		body, header, err := c.gitlabGet(ctx, current)
		if err != nil {
			return nil, err
		}
		var items []T
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, fmt.Errorf("registry: decoding %s: %w", sanitiseURL(current), err)
		}
		out = append(out, items...)
		if next, err = c.gitlabNext(current, header); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// gitlabNext is the URL of the page after current, "" on the last page.
func (c *client) gitlabNext(current string, header http.Header) (string, error) {
	if n, err := strconv.Atoi(header.Get("X-Next-Page")); err == nil && n > 0 {
		u, err := url.Parse(current)
		if err != nil {
			return "", fmt.Errorf("registry: parsing %s: %w", sanitiseURL(current), err)
		}
		q := u.Query()
		q.Set("page", strconv.Itoa(n))
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	for _, link := range splitLinkHeader(header.Get("Link")) {
		target, params := parseLink(link)
		if target == "" || !hasRel(params["rel"], "next") {
			continue
		}
		if next := c.apiNext(target); next != "" {
			return next, nil
		}
		return "", fmt.Errorf("registry: %s links its next page to another host or scheme; check that catalog.api_url matches GitLab's external_url", sanitiseURL(current))
	}
	return "", nil
}

// gitlabGet performs one GET against the GitLab API, with the registry's
// token when there is one.
func (c *client) gitlabGet(ctx context.Context, rawURL string) (body []byte, header http.Header, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("registry: building GitLab request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.opts.UserAgent)
	if token := c.apiToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.api.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("registry: GitLab request to %s: %w", sanitiseURL(rawURL), err)
	}
	defer drain(resp)
	if err := apiStatus(resp, rawURL); err != nil {
		return nil, nil, err
	}
	body, err = readLimited(resp.Body, maxGitLabPageBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("registry: reading %s: %w", sanitiseURL(rawURL), err)
	}
	return body, resp.Header, nil
}
