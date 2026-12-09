// SPDX-License-Identifier: AGPL-3.0-or-later

package registry

// Plumbing shared by the catalog sources that list repositories through a
// provider's own API (GitHub, Docker Hub) instead of /v2/_catalog.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// listedCatalog serves one page of a list built from a provider's API. The
// whole list is built once per cache period; pages are cut from it with the
// same n/last cursor /v2/_catalog uses, so the caller cannot tell the
// difference.
func listedCatalog(ctx context.Context, n int, last string, list func(context.Context) ([]string, error)) (*CatalogPage, error) {
	names, err := list(ctx)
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

// apiStatus maps a non-2xx answer from a catalog source's API onto this
// package's errors, keeping the API's own message ("Bad credentials",
// "Resource protected by organization SAML enforcement") so the log and the
// page can show it. A rate limit is neither "not found" nor "unauthorized": it
// passes, and must not be mistaken for an owner the credential may not read.
func apiStatus(resp *http.Response, rawURL string) error {
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	var doc struct {
		Message     string `json:"message"`
		Error       string `json:"error"` // OAuth-style answers (GitLab's insufficient_scope)
		Description string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &doc)
	if doc.Message == "" && doc.Error != "" {
		doc.Message = doc.Error
		if doc.Description != "" {
			doc.Message += ": " + doc.Description
		}
	}
	status := &StatusError{
		Method:     requestMethod(resp),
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

func requestMethod(resp *http.Response) string {
	if resp.Request != nil {
		return resp.Request.Method
	}
	return http.MethodGet
}

// linkNext returns the rel="next" target of a Link header when it stays on
// the API host (apiNext), and "" otherwise.
func (c *client) linkNext(header string) string {
	for _, link := range splitLinkHeader(header) {
		target, params := parseLink(link)
		if target == "" || !hasRel(params["rel"], "next") {
			continue
		}
		return c.apiNext(target)
	}
	return ""
}

// apiToken is the registry's credential as an API token (GitHub, GitLab): the
// bearer token, or the password of a basic configuration (a PAT used as a
// registry password).
func (c *client) apiToken() string {
	if strings.EqualFold(c.opts.Auth.Type, "bearer") {
		return c.opts.Auth.Token
	}
	return c.opts.Auth.Password
}

// apiNext resolves a pagination link against the API base and returns it
// only when it stays on the API host, since the credential travels with each
// request; "" otherwise.
func (c *client) apiNext(target string) string {
	base, err := url.Parse(c.opts.CatalogAPI)
	if err != nil || target == "" {
		return ""
	}
	u, err := url.Parse(target)
	if err != nil {
		return ""
	}
	u = base.ResolveReference(u)
	if u.Scheme != base.Scheme || u.Host != base.Host {
		c.log.Warn("registry: ignoring next link to another host", "registry", c.opts.Name, "link", sanitiseURL(u.String()))
		return ""
	}
	return u.String()
}

// ownerWalk decides whether a failed call costs one owner or the whole walk.
// Only an answer that will be the same next time — the owner does not exist,
// or the credential may not read it — is skipped, with a warning. A cancelled
// request, a timeout, a 5xx or a rate limit fails the walk: a partial list
// cached as complete would hide whole organizations for a cache period, where
// a failed walk lets the server keep serving the previous list.
type ownerWalk struct {
	ctx      context.Context
	c        *client
	source   string // for the log: "GitHub", "Docker Hub"
	firstErr error
}

// skip returns nil when the owner can be skipped, or the error that ends the
// walk.
func (w *ownerWalk) skip(owner string, err error) error {
	if ctxErr := w.ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrUnauthorized) {
		return err
	}
	w.c.log.Warn("registry: skipping "+w.source+" owner", "registry", w.c.opts.Name, "owner", owner, "err", err)
	if w.firstErr == nil {
		w.firstErr = err
	}
	return nil
}

// failure is the error of a walk that listed nothing: the first skipped
// owner's, which says why.
func (w *ownerWalk) failure() error {
	if w.firstErr != nil {
		return w.firstErr
	}
	return fmt.Errorf("registry: no %s owner could be listed", w.source)
}
