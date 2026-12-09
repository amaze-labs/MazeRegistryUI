// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Catalog sources: where Catalog takes the repository list from.
const (
	// CatalogSourceRegistry lists repositories with /v2/_catalog.
	CatalogSourceRegistry = "registry"
	// CatalogSourceGitHub lists container packages with the GitHub REST API.
	// GHCR does serve /v2/_catalog, but it returns every public package on
	// GHCR rather than those of the token's owners, which is useless to browse.
	CatalogSourceGitHub = "github"
)

const (
	githubAPIDefault = "https://api.github.com"
	githubAPIVersion = "2022-11-28"
	// maxGitHubPages bounds one listing at 100 pages of 100 packages.
	maxGitHubPages     = 100
	maxGitHubPageBytes = 8 << 20
	githubCatalogKey   = "catalog|github"
	githubListQuery    = "?package_type=container&per_page=100"
)

// githubLoginPattern is the shape of a GitHub user or organization name.
// Logins go into a URL path, so anything else is refused before a request.
var githubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

type githubPackage struct {
	Name  string `json:"name"`
	Owner struct {
		Login string `json:"login"`
	} `json:"owner"`
}

type githubAccount struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// githubCatalog serves one page of the GitHub-derived list. The whole list is
// built once per cache period; pages are cut from it with the same n/last
// cursor /v2/_catalog uses, so the caller cannot tell the difference.
func (c *client) githubCatalog(ctx context.Context, n int, last string) (*CatalogPage, error) {
	names, err := c.githubRepositories(ctx)
	if err != nil {
		return nil, err
	}
	start := sort.Search(len(names), func(i int) bool { return names[i] > last })
	end := min(start+n, len(names))
	page := &CatalogPage{Repositories: make([]Repository, 0, end-start)}
	for _, name := range names[start:end] {
		page.Repositories = append(page.Repositories, Repository{Name: name})
	}
	if end < len(names) {
		page.NextLast = names[end-1]
	}
	return page, nil
}

// githubRepositories returns every repository name the configured owners
// expose to the token, sorted and deduplicated. One owner failing — an
// organization enforcing SSO the token is not authorized for, say — is
// logged and skipped; only when nothing could be listed is it an error.
func (c *client) githubRepositories(ctx context.Context) ([]string, error) {
	if v, ok := c.cache.get(githubCatalogKey); ok {
		if names, ok := v.([]string); ok {
			return names, nil
		}
	}

	// skip decides whether a failed call costs one owner or the whole walk.
	// Only an answer that will be the same next time — the owner does not
	// exist, or the token may not read it — is skipped. A cancelled request,
	// a timeout, a 5xx or a rate limit fails the walk: a partial list cached
	// as complete would hide whole organizations for a cache period, where a
	// failed walk lets the server keep serving the previous list.
	var firstErr error
	skip := func(owner string, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrUnauthorized) {
			return err
		}
		c.log.Warn("registry: skipping GitHub owner", "registry", c.opts.Name, "owner", owner, "err", err)
		if firstErr == nil {
			firstErr = err
		}
		return nil
	}

	var paths []string
	if len(c.opts.CatalogOwners) == 0 {
		paths = append(paths, "/user/packages")
		orgs, err := githubList[githubAccount](ctx, c, "/user/orgs?per_page=100")
		if err != nil {
			if err := skip("(organizations)", err); err != nil {
				return nil, err
			}
		}
		for _, org := range orgs {
			if !githubLoginPattern.MatchString(org.Login) {
				c.log.Debug("registry: ignoring invalid GitHub login", "registry", c.opts.Name, "login", org.Login)
				continue
			}
			paths = append(paths, "/orgs/"+org.Login+"/packages")
		}
	} else {
		for _, owner := range c.opts.CatalogOwners {
			if !githubLoginPattern.MatchString(owner) {
				c.log.Warn("registry: skipping invalid GitHub owner", "registry", c.opts.Name, "owner", owner)
				continue
			}
			account, err := c.githubAccount(ctx, owner)
			if err != nil {
				if err := skip(owner, err); err != nil {
					return nil, err
				}
				continue
			}
			if account.Type == "Organization" {
				paths = append(paths, "/orgs/"+owner+"/packages")
			} else {
				paths = append(paths, "/users/"+owner+"/packages")
			}
		}
	}

	seen := make(map[string]bool)
	var names []string
	listed := 0
	for _, path := range paths {
		pkgs, err := githubList[githubPackage](ctx, c, path+githubListQuery)
		if err != nil {
			if err := skip(path, err); err != nil {
				return nil, err
			}
			continue
		}
		listed++
		for _, p := range pkgs {
			name := strings.ToLower(p.Owner.Login + "/" + p.Name)
			if err := validateRepository(name); err != nil {
				c.log.Debug("registry: ignoring GitHub package", "registry", c.opts.Name, "name", name, "err", err)
				continue
			}
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	if listed == 0 {
		if firstErr == nil {
			firstErr = errors.New("registry: no GitHub owner could be listed")
		}
		return nil, firstErr
	}

	sort.Strings(names)
	c.cache.set(githubCatalogKey, cacheScopeGlobal, names, c.opts.CacheTTL)
	return names, nil
}

// githubAccount tells a user from an organization, which list different
// endpoints.
func (c *client) githubAccount(ctx context.Context, login string) (githubAccount, error) {
	var account githubAccount
	body, _, err := c.githubGet(ctx, c.opts.GitHubAPI+"/users/"+login)
	if err != nil {
		return account, err
	}
	if err := json.Unmarshal(body, &account); err != nil {
		return account, fmt.Errorf("registry: decoding GitHub account %q: %w", login, err)
	}
	return account, nil
}

// githubList reads every page of a GitHub list endpoint, following the Link
// header — but only while it stays on the API host, since the token travels
// with each request.
func githubList[T any](ctx context.Context, c *client, path string) ([]T, error) {
	var out []T
	next := c.opts.GitHubAPI + path
	for page := 0; next != "" && page < maxGitHubPages; page++ {
		body, link, err := c.githubGet(ctx, next)
		if err != nil {
			return nil, err
		}
		var items []T
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, fmt.Errorf("registry: decoding %s: %w", sanitiseURL(next), err)
		}
		out = append(out, items...)
		next = c.githubNext(link)
	}
	return out, nil
}

// githubGet performs one authenticated GET against the GitHub API.
func (c *client) githubGet(ctx context.Context, rawURL string) (body []byte, link string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("registry: building GitHub request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	req.Header.Set("User-Agent", c.opts.UserAgent)
	if token := c.githubToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.gh.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("registry: GitHub request to %s: %w", sanitiseURL(rawURL), err)
	}
	defer drain(resp)
	if err := githubStatus(resp, rawURL); err != nil {
		return nil, "", err
	}
	body, err = readLimited(resp.Body, maxGitHubPageBytes)
	if err != nil {
		return nil, "", fmt.Errorf("registry: reading %s: %w", sanitiseURL(rawURL), err)
	}
	return body, resp.Header.Get("Link"), nil
}

// githubStatus maps a non-2xx GitHub answer onto this package's errors,
// keeping GitHub's own message ("Bad credentials", "Resource protected by
// organization SAML enforcement") so the log and the page can show it. A rate
// limit is neither "not found" nor "unauthorized": it passes, and must not be
// mistaken for an owner the token may not read.
func githubStatus(resp *http.Response, rawURL string) error {
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	var doc struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &doc)
	status := &StatusError{
		Method:     http.MethodGet,
		URL:        sanitiseURL(rawURL),
		StatusCode: resp.StatusCode,
		Message:    strings.TrimSpace(doc.Message),
	}
	rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""))
	switch {
	case rateLimited:
		return status
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s: %w", status, ErrNotFound)
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return &authError{cause: status}
	default:
		return status
	}
}

// githubNext returns the rel="next" target of a Link header when it points at
// the configured API host, and "" otherwise.
func (c *client) githubNext(header string) string {
	base, err := url.Parse(c.opts.GitHubAPI)
	if err != nil {
		return ""
	}
	for _, link := range splitLinkHeader(header) {
		target, params := parseLink(link)
		if target == "" || !hasRel(params["rel"], "next") {
			continue
		}
		u, err := url.Parse(target)
		if err != nil {
			continue
		}
		u = base.ResolveReference(u)
		if u.Scheme != base.Scheme || u.Host != base.Host {
			c.log.Warn("registry: ignoring GitHub next link to another host", "registry", c.opts.Name, "link", sanitiseURL(u.String()))
			return ""
		}
		return u.String()
	}
	return ""
}

// githubToken is the credential GitHub accepts: the bearer token, or the
// password of a basic configuration (a PAT used as a registry password).
func (c *client) githubToken() string {
	if strings.EqualFold(c.opts.Auth.Type, "bearer") {
		return c.opts.Auth.Token
	}
	return c.opts.Auth.Password
}
