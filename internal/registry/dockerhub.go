// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

// The Docker Hub catalog. registry-1.docker.io refuses /v2/_catalog to
// everyone, so the list comes from the Hub API instead: one paginated call per
// namespace. Public namespaces are listed anonymously; a username and personal
// access token add private repositories and, with no owners configured, the
// user's own namespace and organizations.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// CatalogSourceDockerHub lists repositories with the Docker Hub API.
const CatalogSourceDockerHub = "dockerhub"

const (
	dockerHubAPIDefault   = "https://hub.docker.com"
	dockerHubCatalogKey   = "catalog|dockerhub"
	maxDockerHubPages     = 100
	maxDockerHubPageBytes = 8 << 20
	// dockerHubTokenMargin renews an API token this long before it expires,
	// so one is never sent in its last seconds.
	dockerHubTokenMargin = time.Minute
	// dockerHubTokenFallback is how long a token is kept when its expiry
	// cannot be read. Docker Hub's last fifteen minutes.
	dockerHubTokenFallback = 5 * time.Minute
)

// dockerHubNamespacePattern is the shape Docker Hub accepts for a namespace.
// Namespaces go into a URL path, so anything else is refused before a request.
var dockerHubNamespacePattern = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)

// hubToken is the API token a personal access token is exchanged for.
type hubToken struct {
	mu      sync.Mutex
	value   string
	expires time.Time
}

type hubPage[T any] struct {
	Next    *string `json:"next"`
	Results []T     `json:"results"`
}

type hubRepository struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// dockerHubRepositories returns every repository of the configured
// namespaces — or, with none configured, of the user and its organizations —
// sorted and deduplicated, with the same skip rules as GitHub (ownerWalk).
func (c *client) dockerHubRepositories(ctx context.Context) ([]string, error) {
	if v, ok := c.cache.get(dockerHubCatalogKey); ok {
		if names, ok := v.([]string); ok {
			return names, nil
		}
	}

	walk := &ownerWalk{ctx: ctx, c: c, source: "Docker Hub"}
	namespaces := c.opts.CatalogOwners
	if len(namespaces) == 0 {
		var err error
		if namespaces, err = c.dockerHubOwnNamespaces(ctx); err != nil {
			return nil, err
		}
	}

	seen := make(map[string]bool)
	var names []string
	listed := 0
	for _, ns := range namespaces {
		if !dockerHubNamespacePattern.MatchString(ns) {
			c.log.Warn("registry: skipping invalid Docker Hub namespace", "registry", c.opts.Name, "owner", ns)
			continue
		}
		repos, err := hubList[hubRepository](ctx, c, "/v2/namespaces/"+ns+"/repositories?page_size=100")
		var login *hubLoginError
		switch {
		case errors.As(err, &login):
			// About the credential, not this namespace: trying the next one
			// would only repeat the failed login.
			return nil, login.err
		case err != nil && len(repos) > 0 && !c.hubAuthenticated() && errors.Is(err, ErrUnauthorized):
			// Anonymous clients only get the first 100 entries; the next page
			// answers 403. A truncated namespace beats a missing one.
			c.log.Warn("registry: Docker Hub lists only the first 100 repositories of a namespace without credentials",
				"registry", c.opts.Name, "owner", ns, "listed", len(repos))
		case err != nil:
			if err := walk.skip(ns, err); err != nil {
				return nil, err
			}
			continue
		}
		listed++
		for _, r := range repos {
			name := strings.ToLower(r.Namespace + "/" + r.Name)
			if err := validateRepository(name); err != nil {
				c.log.Debug("registry: ignoring Docker Hub repository", "registry", c.opts.Name, "name", name, "err", err)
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
	c.cache.set(dockerHubCatalogKey, cacheScopeGlobal, names, c.opts.CacheTTL)
	return names, nil
}

// dockerHubOwnNamespaces is the user's namespace plus its organizations'.
// It needs credentials: the configuration refuses a dockerhub catalog with
// neither owners nor a password.
func (c *client) dockerHubOwnNamespaces(ctx context.Context) ([]string, error) {
	body, err := c.hubGet(ctx, c.opts.CatalogAPI+"/v2/user/")
	if err != nil {
		return nil, err
	}
	var user struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return nil, fmt.Errorf("registry: decoding the Docker Hub user: %w", err)
	}
	namespaces := []string{strings.ToLower(user.Username)}

	orgs, err := hubList[struct {
		Orgname string `json:"orgname"`
	}](ctx, c, "/v2/user/orgs/?page_size=100")
	if err != nil {
		return nil, err
	}
	for _, org := range orgs {
		if org.Orgname == "" {
			c.log.Warn("registry: Docker Hub listed an organization without a name", "registry", c.opts.Name)
			continue
		}
		namespaces = append(namespaces, strings.ToLower(org.Orgname))
	}
	return namespaces, nil
}

// hubList reads every page of a Docker Hub list endpoint, following the
// "next" URL only while it stays on the API host. On an error it also returns
// the entries of the pages read before it.
func hubList[T any](ctx context.Context, c *client, path string) ([]T, error) {
	var out []T
	next := c.opts.CatalogAPI + path
	for page := 0; next != "" && page < maxDockerHubPages; page++ {
		body, err := c.hubGet(ctx, next)
		if err != nil {
			return out, err
		}
		var doc hubPage[T]
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, fmt.Errorf("registry: decoding %s: %w", sanitiseURL(next), err)
		}
		out = append(out, doc.Results...)
		next = ""
		if doc.Next != nil {
			next = c.apiNext(*doc.Next)
		}
	}
	if next != "" {
		c.log.Warn("registry: Docker Hub listing truncated", "registry", c.opts.Name, "url", sanitiseURL(next), "pages", maxDockerHubPages)
	}
	return out, nil
}

// hubLoginError marks a failed exchange of the PAT for an API token: it is
// about the credential, so it ends a walk instead of skipping one namespace.
type hubLoginError struct{ err error }

func (e *hubLoginError) Error() string { return e.err.Error() }
func (e *hubLoginError) Unwrap() error { return e.err }

// hubGet performs one GET against the Docker Hub API, authenticated when
// credentials are configured. A cached token the API rejects — the PAT was
// rotated, or the clock is behind its exp — is dropped and the request
// retried once with a fresh one.
func (c *client) hubGet(ctx context.Context, rawURL string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("registry: building Docker Hub request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.opts.UserAgent)
		token, err := c.hubAPIToken(ctx)
		if err != nil {
			return nil, &hubLoginError{err: err}
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		body, err := c.hubDo(req, rawURL)
		var status *StatusError
		if token != "" && attempt == 0 && errors.As(err, &status) && status.StatusCode == http.StatusUnauthorized {
			c.dropHubToken(token)
			continue
		}
		return body, err
	}
}

// dropHubToken forgets token, unless another request already replaced it.
func (c *client) dropHubToken(token string) {
	c.hub.mu.Lock()
	defer c.hub.mu.Unlock()
	if c.hub.value == token {
		c.hub.value = ""
	}
}

func (c *client) hubDo(req *http.Request, rawURL string) ([]byte, error) {
	resp, err := c.api.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry: Docker Hub request to %s: %w", sanitiseURL(rawURL), err)
	}
	defer drain(resp)
	if err := apiStatus(resp, rawURL); err != nil {
		return nil, err
	}
	body, err := readLimited(resp.Body, maxDockerHubPageBytes)
	if err != nil {
		return nil, fmt.Errorf("registry: reading %s: %w", sanitiseURL(rawURL), err)
	}
	return body, nil
}

// hubAPIToken returns the API token for the configured username and personal
// access token, exchanging them when there is no valid one; "" without
// credentials.
func (c *client) hubAPIToken(ctx context.Context) (string, error) {
	if !c.hubAuthenticated() {
		return "", nil
	}
	c.hub.mu.Lock()
	defer c.hub.mu.Unlock()
	if c.hub.value != "" && time.Now().Before(c.hub.expires) {
		return c.hub.value, nil
	}

	payload, err := json.Marshal(map[string]string{
		"identifier": c.opts.Auth.Username,
		"secret":     c.opts.Auth.Password,
	})
	if err != nil {
		return "", fmt.Errorf("registry: encoding the Docker Hub login: %w", err)
	}
	rawURL := c.opts.CatalogAPI + "/v2/auth/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("registry: building Docker Hub login: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.opts.UserAgent)
	body, err := c.hubDo(req, rawURL)
	if err != nil {
		return "", err
	}
	var doc struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.AccessToken == "" {
		return "", fmt.Errorf("registry: Docker Hub login returned no access token")
	}
	c.hub.value = doc.AccessToken
	c.hub.expires = jwtExpiry(doc.AccessToken, time.Now().Add(dockerHubTokenFallback)).Add(-dockerHubTokenMargin)
	return c.hub.value, nil
}

// hubAuthenticated reports whether the Hub API is called with credentials.
func (c *client) hubAuthenticated() bool {
	return strings.EqualFold(c.opts.Auth.Type, "basic") && c.opts.Auth.Username != "" && c.opts.Auth.Password != ""
}

// jwtExpiry reads the exp claim of a JWT without verifying it — the token is
// only ever sent back to the service that issued it — or returns fallback.
func jwtExpiry(token string, fallback time.Time) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return fallback
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return fallback
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return fallback
	}
	return time.Unix(claims.Exp, 0)
}
