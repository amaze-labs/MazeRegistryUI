// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	neturl "net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/amaze-labs/MazeRegistryUI/internal/config"
	"github.com/amaze-labs/MazeRegistryUI/internal/registry"
	"github.com/amaze-labs/MazeRegistryUI/internal/version"
)

// tagCountLimit caps the tag lookup behind a catalog row's counter. Beyond it
// the row shows "N+" rather than walking a repository with thousands of tags.
const tagCountLimit = 1000

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":     "ok",
		"version":    version.Version,
		"commit":     version.Commit,
		"registries": len(s.cfg.Registries),
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, joinPath(s.cfg.Server.BasePath, "/r/"+s.cfg.Default().ID), http.StatusFound)
}

// --- catalog -----------------------------------------------------------

type repoRow struct {
	Name      string
	Namespace string
	Short     string
	Href      string
	RowURL    string
	Tint      string
	// PullBase is "host/repo", completed with ":tag" in the browser once the
	// row knows which tag it describes.
	PullBase string
}

// repoGroup is one namespace section of the grouped catalog. A small registry
// renders every group open with its rows inline; a large one renders closed
// groups whose rows load the first time they are opened.
type repoGroup struct {
	Name    string
	Label   string
	Count   int
	Tint    string
	Open    bool
	Rows    []repoRow
	RowsURL string
}

// nsChip is a namespace filter in the catalog toolbar.
type nsChip struct {
	Label  string
	Count  int
	Tint   string
	Href   string
	Active bool
}

type catalogPage struct {
	Layout
	Repos      []repoRow
	Groups     []repoGroup
	Grouped    bool
	Flat       bool
	Namespace  string
	Chips      []nsChip
	ChipsMore  int
	AllNS      []nsChip
	AllHref    string
	ViewHref   string
	Total      int
	Registry   int
	Namespaces int
	Shown      int
	HasMore    bool
	MoreURL    string
	Err        string
	ErrTitle   string
}

// maxChips caps the namespace chips; the rest are reachable through the filter.
const maxChips = 6

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	page := s.buildCatalog(r, reg, client)
	page.Layout = s.layout(r, reg, reg.Name)
	page.Layout.Query = r.URL.Query().Get("q")
	s.render(w, r, "catalog", page)
}

// handleCatalogRows answers the search box, the "load more" button and the
// first opening of a collapsed namespace group.
func (s *Server) handleCatalogRows(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	page := s.buildCatalog(r, reg, client)
	page.Layout = s.layout(r, reg, reg.Name)
	page.Layout.Query = r.URL.Query().Get("q")

	// Keep the address bar in step with the filter so the view is shareable.
	// A group opening or its "load more" carries no q and must not touch it.
	if q := r.URL.Query(); r.Header.Get("HX-Request") != "" && q.Has("q") {
		target := joinPath(s.cfg.Server.BasePath, "/r/"+reg.ID)
		if v := q.Get("q"); v != "" {
			target += "?q=" + urlQueryEscape(v)
		}
		w.Header().Set("HX-Push-Url", target)
	}
	// The search box replaces the whole body (groups or list); "load more"
	// and a group's first opening only append rows.
	if r.URL.Query().Get("part") == "body" || page.Grouped {
		s.renderPartial(w, r, "catalog_body", page)
		return
	}
	s.renderPartial(w, r, "catalog_rows", page)
}

func (s *Server) buildCatalog(r *http.Request, reg config.Registry, client registry.Client) *catalogPage {
	qv := r.URL.Query()
	q := qv.Get("q")
	ns := qv.Get("ns")
	offset := intParam(r, "o", 0)
	limit := s.cfg.UI.CatalogPageSize
	bp := s.cfg.Server.BasePath
	base := joinPath(bp, "/r/"+reg.ID)

	page := &catalogPage{Namespace: ns, Flat: qv.Get("view") == "flat", AllHref: base}
	all, err := s.catalog.List(r.Context(), reg.ID, client, s.cfg.UI.CatalogPageSize, reg.CacheTTL)
	if err != nil {
		page.ErrTitle, page.Err = catalogError(err, reg.Catalog.Source)
		return page
	}
	page.Registry = len(all)

	// Every namespace feeds the side rail on a desktop; the first few are
	// also the chips that stand in for the rail on a phone.
	counts := namespaceCounts(all)
	page.Namespaces = len(counts)
	for _, c := range counts {
		label := c.Name
		if label == "" {
			label = "(root)"
		}
		page.AllNS = append(page.AllNS, nsChip{
			Label:  label,
			Count:  c.Count,
			Tint:   s.catalog.Tint(reg.ID, c.Name),
			Href:   base + "?ns=" + urlQueryEscape(c.Name),
			Active: qv.Has("ns") && ns == c.Name,
		})
	}
	page.Chips = page.AllNS
	if len(page.Chips) > maxChips {
		page.Chips = page.Chips[:maxChips]
		page.ChipsMore = len(page.AllNS) - maxChips
	}
	if page.Flat {
		page.ViewHref = base
	} else {
		page.ViewHref = base + "?view=flat"
	}

	// Grouped is the default overview. A filter, a namespace or the flat
	// toggle all turn it into a plain, paginated list.
	// A registry with a single namespace has nothing to group, so it gets the
	// plain list straight away.
	if q == "" && !qv.Has("ns") && !page.Flat && len(counts) > 1 {
		page.Grouped = true
		page.Total = len(all)
		open := len(all) <= limit
		byNS := map[string][]string{}
		for _, name := range all {
			n, _ := splitRepo(name)
			byNS[n] = append(byNS[n], name)
		}
		// Groups follow the namespace order of the index (alphabetical), not
		// the chip order (by size): an overview is scanned, not ranked.
		names := make([]string, 0, len(byNS))
		for n := range byNS {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			g := repoGroup{Name: n, Label: n, Count: len(byNS[n]), Tint: s.catalog.Tint(reg.ID, n), Open: open}
			if n == "" {
				g.Label = "(root)"
			}
			if open {
				for _, name := range byNS[n] {
					g.Rows = append(g.Rows, s.repoRowFor(reg, name))
				}
			} else {
				g.RowsURL = fmt.Sprintf("%s/x/catalog/%s?ns=%s", bp, reg.ID, urlQueryEscape(n))
			}
			page.Groups = append(page.Groups, g)
		}
		page.Shown = len(all)
		return page
	}

	matched := filterRepos(all, q)
	if qv.Has("ns") {
		inNS := matched[:0:0]
		for _, name := range matched {
			if n, _ := splitRepo(name); n == ns {
				inNS = append(inNS, name)
			}
		}
		matched = inNS
	}
	page.Total = len(matched)

	if offset > len(matched) {
		offset = len(matched)
	}
	end := min(offset+limit, len(matched))
	page.Shown = end
	page.HasMore = end < len(matched)

	page.Repos = make([]repoRow, 0, end-offset)
	for _, name := range matched[offset:end] {
		page.Repos = append(page.Repos, s.repoRowFor(reg, name))
	}

	if page.HasMore {
		page.MoreURL = fmt.Sprintf("%s/x/catalog/%s?o=%d&q=%s", bp, reg.ID, end, urlQueryEscape(q))
		if qv.Has("ns") {
			page.MoreURL += "&ns=" + urlQueryEscape(ns)
		}
		if page.Flat {
			page.MoreURL += "&view=flat"
		}
	}
	return page
}

func (s *Server) repoRowFor(reg config.Registry, name string) repoRow {
	ns, short := splitRepo(name)
	bp := s.cfg.Server.BasePath
	return repoRow{
		Name:      name,
		Namespace: ns,
		Short:     short,
		Href:      joinPath(bp, "/r/"+reg.ID+"/repo/"+name),
		RowURL:    joinPath(bp, "/x/reporow/"+reg.ID+"/"+name),
		Tint:      s.catalog.Tint(reg.ID, ns),
		PullBase:  reg.PullTarget() + "/" + name,
	}
}

// --- live search -------------------------------------------------------

// jumpLimit caps the live search results; the footer links to the full,
// filtered catalog for the rest.
const jumpLimit = 8

type jumpItem struct {
	Href string
	Tint string
	Segs []nameSeg
}

type jumpResults struct {
	Items   []jumpItem
	Query   string
	Total   int
	AllHref string
	Err     string
}

// handleJump answers the search box in the top bar as the user types: the
// first matches from the in-memory catalog index, so it costs no registry
// call once the catalog has been listed.
func (s *Server) handleJump(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	res := jumpResults{Query: q}
	if q == "" {
		s.renderPartial(w, r, "jump_results", res)
		return
	}
	all, err := s.catalog.List(r.Context(), reg.ID, client, s.cfg.UI.CatalogPageSize, reg.CacheTTL)
	if err != nil {
		_, res.Err = catalogError(err, reg.Catalog.Source)
		s.renderPartial(w, r, "jump_results", res)
		return
	}
	matched := filterRepos(all, q)
	res.Total = len(matched)
	res.AllHref = joinPath(s.cfg.Server.BasePath, "/r/"+reg.ID) + "?q=" + urlQueryEscape(q)
	terms := strings.Fields(strings.ToLower(q))
	for _, name := range matched[:min(jumpLimit, len(matched))] {
		ns, _ := splitRepo(name)
		res.Items = append(res.Items, jumpItem{
			Href: joinPath(s.cfg.Server.BasePath, "/r/"+reg.ID+"/repo/"+name),
			Tint: s.catalog.Tint(reg.ID, ns),
			Segs: markName(name, terms),
		})
	}
	s.renderPartial(w, r, "jump_results", res)
}

// repoRowFull is a catalog row once its details have been looked up.
type repoRowFull struct {
	repoRow
	Count  string
	Extra  int
	Latest string
	Sum    *registry.TagSummary
	Strip  *stripView
	Err    string
	// SumErr says why Latest could not be read; the tag count still stands.
	SumErr string
}

// handleRepoRow resolves the details of one catalog row: the tag count, the
// newest tag and its size, platforms, age and layer composition. Rows load as
// they scroll into view, through the same per-registry semaphore as tag rows,
// and every lookup after the first is answered by the client cache (the tag's
// manifest is stored under its digest, so the Image call below is a hit).
func (s *Server) handleRepoRow(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	repo := r.PathValue("repo")
	row := repoRowFull{repoRow: s.repoRowFor(reg, repo)}

	release, acquired := s.acquire(r.Context(), reg.ID)
	if !acquired {
		return
	}
	defer release()

	tags, err := client.Tags(r.Context(), repo, tagCountLimit, "")
	if err != nil {
		row.Err = s.explain(r, reg, err)
		s.renderPartial(w, r, "repo_row", row)
		return
	}
	row.Count = strconv.Itoa(len(tags.Tags))
	if tags.NextLast != "" {
		row.Count += "+"
	}
	row.Latest = pickLatest(tags.Tags)
	if row.Latest == "" {
		s.renderPartial(w, r, "repo_row", row)
		return
	}
	row.Extra = len(tags.Tags) - 1
	row.Sum = client.TagSummary(r.Context(), repo, row.Latest)
	if row.Sum.Err != nil {
		row.SumErr = s.explain(r, reg, row.Sum.Err)
	}
	if row.Sum.Err == nil && row.Sum.Digest != "" {
		if img, err := client.Image(r.Context(), repo, row.Sum.Digest, true); err == nil {
			row.Strip = stripFromLayers(imageLayers(img))
		}
	}
	s.renderPartial(w, r, "repo_row", row)
}

// --- repository --------------------------------------------------------

type tagRowView struct {
	Tag        string
	Href       string
	SummaryURL string
	// Kind is release, pre or moving; it drives the filter chips.
	Kind  string
	Sum   *registry.TagSummary
	Strip *stripView
	// Err says why the tag could not be read; the row is still shown.
	Err string
}

type repoPage struct {
	Layout
	Repo      string
	Namespace string
	Short     string
	Tint      string
	Tags      []tagRowView
	// Continued is set on the pages after the first, where no tags means the
	// end of the list rather than an empty repository.
	Continued bool
	TagCount  int
	Releases  int
	Pre       int
	Moving    int
	HasMore   bool
	MoreURL   string
	PullBase  string
	FirstTag  string
	ShowPull  bool
	Err       string
}

func (s *Server) handleRepository(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	repo := r.PathValue("repo")
	ns, short := splitRepo(repo)

	page := &repoPage{Repo: repo, Namespace: ns, Short: short, Tint: s.catalog.Tint(reg.ID, ns),
		PullBase: reg.PullTarget() + "/" + repo, ShowPull: s.cfg.UI.ShowPullCommand}
	page.Layout = s.layout(r, reg, repo)
	page.Crumbs = []Crumb{
		{Label: reg.Name, Href: joinPath(s.cfg.Server.BasePath, "/r/"+reg.ID)},
		{Label: repo},
	}

	tags, err := client.Tags(r.Context(), repo, s.cfg.UI.TagPageSize, r.URL.Query().Get("last"))
	if err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			s.renderError(w, r, reg, http.StatusNotFound, "No such repository",
				fmt.Sprintf("%q does not exist on %s, or every tag has been removed.", repo, reg.Name))
			return
		}
		page.Err = s.explain(r, reg, err)
		s.render(w, r, "repository", page)
		return
	}

	s.fillTagRows(page, reg, repo, tags)
	s.render(w, r, "repository", page)
}

// handleTagRows appends the next page of tags.
func (s *Server) handleTagRows(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	repo := r.PathValue("repo")

	tags, err := client.Tags(r.Context(), repo, s.cfg.UI.TagPageSize, r.URL.Query().Get("last"))
	if err != nil {
		http.Error(w, s.explain(r, reg, err), http.StatusBadGateway)
		return
	}
	page := &repoPage{Repo: repo, Continued: true}
	s.fillTagRows(page, reg, repo, tags)
	s.renderPartial(w, r, "tag_rows", page)
}

func (s *Server) fillTagRows(page *repoPage, reg config.Registry, repo string, tags *registry.TagPage) {
	bp := s.cfg.Server.BasePath
	page.TagCount = len(tags.Tags)
	page.Tags = make([]tagRowView, 0, len(tags.Tags))
	for _, tag := range tags.Tags {
		kind := tagKind(tag)
		switch kind {
		case "release":
			page.Releases++
		case "pre":
			page.Pre++
		default:
			page.Moving++
		}
		page.Tags = append(page.Tags, tagRowView{
			Tag:        tag,
			Kind:       kind,
			Href:       fmt.Sprintf("%s/r/%s/image/%s?ref=%s", bp, reg.ID, repo, urlQueryEscape(tag)),
			SummaryURL: fmt.Sprintf("%s/x/tag/%s/%s?t=%s", bp, reg.ID, repo, urlQueryEscape(tag)),
		})
	}
	if len(tags.Tags) > 0 {
		page.FirstTag = pickLatest(tags.Tags)
	}
	if tags.NextLast != "" {
		page.HasMore = true
		page.MoreURL = fmt.Sprintf("%s/x/tags/%s/%s?last=%s", bp, reg.ID, repo, urlQueryEscape(tags.NextLast))
	}
}

// handleTagRow resolves one tag. Rows load lazily as they scroll into view, so
// a repository with hundreds of tags renders immediately and only pays for
// what is actually looked at.
func (s *Server) handleTagRow(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	repo := r.PathValue("repo")
	tag := r.URL.Query().Get("t")

	release, acquired := s.acquire(r.Context(), reg.ID)
	if !acquired {
		return
	}
	defer release()

	sum := client.TagSummary(r.Context(), repo, tag)
	view := tagRowView{
		Tag:  tag,
		Kind: tagKind(tag),
		Href: fmt.Sprintf("%s/r/%s/image/%s?ref=%s", s.cfg.Server.BasePath, reg.ID, repo, urlQueryEscape(tag)),
		Sum:  sum,
	}
	if sum.Err != nil {
		view.Err = s.explain(r, reg, sum.Err)
	}
	// The summary already pulled this manifest into the cache under its
	// digest, so resolving the layers here costs no extra round trip.
	if sum.Err == nil && sum.Digest != "" {
		if img, err := client.Image(r.Context(), repo, sum.Digest, true); err == nil {
			view.Strip = stripFromLayers(imageLayers(img))
		}
	}
	s.renderPartial(w, r, "tag_row", view)
}

// --- image -------------------------------------------------------------

type layerView struct {
	Index     int
	Digest    string
	MediaType string
	Command   string
	Size      int64
	Hot       bool
	// Top marks the single largest layer, drawn in the accent colour.
	Top  bool
	Grow float64
	// Share is the layer's percentage of the image, rounded for display.
	Share int
	// Label is set on segments wide enough to carry their own caption.
	Label bool
}

type childView struct {
	Platform    string
	Digest      string
	Size        int64
	Href        string
	Attestation bool
}

type imagePage struct {
	Layout
	Repo       string
	Namespace  string
	Short      string
	Ref        string
	Img        *registry.Image
	Cfg        *registry.ImageConfig
	Created    time.Time
	Platforms  []string
	Layers     []layerView
	LayerCSS   template.CSS
	LayerBytes int64
	// LayersFrom names the platform the layer breakdown belongs to. An index
	// has no layers of its own, so a representative child stands in for it.
	LayersFrom   string
	Children     []childView
	Env          []KV
	Labels       []KV
	Annotations  []KV
	RawManifest  string
	PullCommand  string
	PullByDigest string
	Tint         string
	ShowPull     bool
	CanDelete    bool
	CSRF         string
}

func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	repo := r.PathValue("repo")
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		ref = "latest"
	}

	img, err := client.Image(r.Context(), repo, ref, true)
	if err != nil {
		switch {
		case errors.Is(err, registry.ErrNotFound):
			s.renderError(w, r, reg, http.StatusNotFound, "No such image",
				fmt.Sprintf("%s:%s does not exist on %s.", repo, ref, reg.Name))
		case errors.Is(err, registry.ErrUnsupported):
			s.renderError(w, r, reg, http.StatusUnsupportedMediaType, "Unsupported manifest",
				"This image uses the legacy Docker schema 1 manifest format, which this UI does not read. Re-push it with a current build tool.")
		default:
			s.renderError(w, r, reg, http.StatusBadGateway, "Cannot read this image", s.explain(r, reg, err))
		}
		return
	}

	page := s.buildImagePage(reg, repo, ref, img)
	page.Layout = s.layout(r, reg, repo+":"+ref)
	page.Crumbs = []Crumb{
		{Label: reg.Name, Href: joinPath(s.cfg.Server.BasePath, "/r/"+reg.ID)},
		{Label: repo, Href: joinPath(s.cfg.Server.BasePath, "/r/"+reg.ID+"/repo/"+repo)},
		{Label: ref},
	}
	s.render(w, r, "image", page)
}

func (s *Server) buildImagePage(reg config.Registry, repo, ref string, img *registry.Image) *imagePage {
	ns, short := splitRepo(repo)
	page := &imagePage{
		Repo:      repo,
		Namespace: ns,
		Short:     short,
		Ref:       ref,
		Tint:      s.catalog.Tint(reg.ID, ns),
		Img:       img,
		Cfg:       img.Config,
		ShowPull:  s.cfg.UI.ShowPullCommand,
		CanDelete: reg.DeleteEnabled,
		CSRF:      s.csrf,
	}

	if img.Config != nil {
		page.Created = img.Config.Created
		page.Env = splitEnv(img.Config.Env)
		page.Labels = sortedKV(img.Config.Labels)
	}

	// An index carries no layers of its own. Falling back to a representative
	// platform keeps the layer breakdown available for multi-arch images,
	// which are the common case rather than the exception.
	layers := img.Layers
	if len(layers) == 0 && img.IsIndex {
		if child := representativeChild(img); child != nil {
			layers = child.Resolved.Layers
			if plat, ok := childPlatform(child); ok {
				page.LayersFrom = plat.String()
			}
			if page.Cfg == nil {
				page.Cfg = child.Resolved.Config
				if page.Cfg != nil {
					page.Env = splitEnv(page.Cfg.Env)
					page.Labels = sortedKV(page.Cfg.Labels)
				}
			}
		}
	}

	page.Layers = layerViews(layers)
	page.LayerCSS = layerCSS(page.Layers)
	for _, l := range layers {
		page.LayerBytes += l.Size
	}

	bp := s.cfg.Server.BasePath
	seen := map[string]bool{}
	for i := range img.Children {
		c := &img.Children[i]
		plat := "unknown"
		attestation := false
		if p, ok := childPlatform(c); ok {
			plat = p.String()
			attestation = isAttestation(p)
		}
		size := c.SizeTotal
		if size == 0 {
			size = c.Size
		}
		page.Children = append(page.Children, childView{
			Platform:    plat,
			Digest:      c.Digest,
			Size:        size,
			Href:        fmt.Sprintf("%s/r/%s/image/%s?ref=%s", bp, reg.ID, repo, urlQueryEscape(c.Digest)),
			Attestation: attestation,
		})
		if !attestation && !seen[plat] {
			seen[plat] = true
			page.Platforms = append(page.Platforms, plat)
		}
		// An index carries no creation date of its own; borrow the first
		// resolved child's so the page can still show one.
		if page.Created.IsZero() && c.Resolved != nil && c.Resolved.Config != nil {
			page.Created = c.Resolved.Config.Created
		}
	}
	if len(page.Platforms) == 0 && img.Config != nil && img.Config.OS != "" {
		page.Platforms = []string{registry.Platform{
			OS: img.Config.OS, Architecture: img.Config.Architecture, Variant: img.Config.Variant,
		}.String()}
	}

	page.Annotations = sortedKV(img.Annotations)
	page.RawManifest = prettyJSON(img.RawManifest)
	page.PullCommand = pullCommand(reg.PullTarget(), repo, ref)
	page.PullByDigest = pullCommand(reg.PullTarget(), repo, img.Digest)
	return page
}

// layerViews turns layers into bar segments. Segments are sized by share of
// the total, and the three largest are highlighted because they are where any
// meaningful size reduction has to come from.
func layerViews(layers []registry.Layer) []layerView {
	if len(layers) == 0 {
		return nil
	}
	var total int64
	for _, l := range layers {
		total += l.Size
	}

	ranked := make([]int, len(layers))
	for i := range ranked {
		ranked[i] = i
	}
	sort.SliceStable(ranked, func(a, b int) bool { return layers[ranked[a]].Size > layers[ranked[b]].Size })
	hot := make(map[int]bool, 3)
	for i, idx := range ranked {
		if i >= 3 {
			break
		}
		if total > 0 && float64(layers[idx].Size)/float64(total) > 0.05 {
			hot[idx] = true
		}
	}

	out := make([]layerView, 0, len(layers))
	for i, l := range layers {
		grow := 1.0
		if total > 0 {
			grow = float64(l.Size) / float64(total) * 1000
		}
		out = append(out, layerView{
			Index:     i + 1,
			Digest:    l.Digest,
			MediaType: l.MediaType,
			Command:   l.Command,
			Size:      l.Size,
			Hot:       hot[i],
			Top:       i == ranked[0] && hot[i],
			Grow:      grow,
			Share:     int(grow/10 + 0.5),
			Label:     grow >= 120,
		})
	}
	return out
}

// layerCSS renders the segment widths as a stylesheet. They cannot be style
// attributes: the Content-Security-Policy forbids those, and a nonce only
// authorises a <style> element. Values are formatted floats, so nothing
// attacker-controlled reaches the CSS.
func layerCSS(layers []layerView) template.CSS {
	if len(layers) == 0 {
		return ""
	}
	var b strings.Builder
	for _, l := range layers {
		fmt.Fprintf(&b, ".layerbar__seg[data-layer=\"%d\"]{flex-grow:%.4f}", l.Index, l.Grow)
		// The share bar in the layer table: a width, floored so a 0.1 %
		// layer still shows a sliver rather than nothing.
		fmt.Fprintf(&b, ".share[data-layer=\"%d\"] .share__fill{width:%.2f%%}", l.Index, max(l.Grow/10, 0.8))
	}
	return template.CSS(b.String())
}

// childPlatform is the platform of an index child: the one its descriptor
// names or, for an index pushed without them, the one in the child's config.
func childPlatform(c *registry.IndexChild) (p registry.Platform, known bool) {
	if c.Platform != nil {
		return *c.Platform, true
	}
	if c.Resolved != nil && c.Resolved.Config != nil && c.Resolved.Config.OS != "" {
		cfg := c.Resolved.Config
		return registry.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant}, true
	}
	return registry.Platform{}, false
}

func isAttestation(p registry.Platform) bool {
	return p.OS == "unknown" || p.Architecture == "unknown"
}

// representativeChild picks the platform whose layers stand in for an index.
// linux/amd64 is preferred because it is what most readers are comparing
// against; otherwise the first child that resolved and is not an attestation.
func representativeChild(img *registry.Image) *registry.IndexChild {
	var fallback *registry.IndexChild
	for i := range img.Children {
		c := &img.Children[i]
		plat, known := childPlatform(c)
		if c.Resolved == nil || len(c.Resolved.Layers) == 0 || !known || isAttestation(plat) {
			continue
		}
		if plat.OS == "linux" && plat.Architecture == "amd64" {
			return c
		}
		if fallback == nil {
			fallback = c
		}
	}
	return fallback
}

// --- delete ------------------------------------------------------------

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	if !reg.DeleteEnabled {
		s.renderError(w, r, reg, http.StatusForbidden, "Deletion is disabled",
			fmt.Sprintf("%s is configured read-only. Set delete_enabled on this registry to allow it.", reg.Name))
		return
	}
	if !sameOriginPost(r, s.csrf) {
		s.renderError(w, r, reg, http.StatusForbidden, "Request rejected",
			"This form did not come from the current page. Reload and try again.")
		return
	}

	repo := r.PostFormValue("repo")
	digest := r.PostFormValue("digest")
	if repo == "" || digest == "" {
		s.renderError(w, r, reg, http.StatusBadRequest, "Incomplete request",
			"The delete request was missing the repository or the digest.")
		return
	}

	if err := client.DeleteManifest(r.Context(), repo, digest); err != nil {
		s.renderError(w, r, reg, http.StatusBadGateway, "Delete failed", s.explain(r, reg, err))
		return
	}
	s.catalog.Invalidate(reg.ID)
	s.log.Info("manifest deleted", "registry", reg.ID, "repo", repo, "digest", digest)

	http.Redirect(w, r, joinPath(s.cfg.Server.BasePath,
		fmt.Sprintf("/r/%s/repo/%s", reg.ID, repo)), http.StatusSeeOther)
}

// --- small endpoints ---------------------------------------------------

func (s *Server) handleRegistryHealth(w http.ResponseWriter, r *http.Request) {
	reg, client, ok := s.lookup(w, r)
	if !ok {
		return
	}
	st, cached := s.health.get(reg.ID)
	if !cached {
		if err := client.Ping(r.Context()); err != nil {
			st = healthState{State: "down", Message: s.explain(r, reg, err)}
		} else {
			st = healthState{State: "ok", Message: "Reachable"}
		}
		// A probe the visitor abandoned says nothing about the registry.
		if r.Context().Err() == nil {
			s.health.set(reg.ID, st)
		}
	}
	s.renderPartial(w, r, "health_dot", st)
}

func (s *Server) handleTheme(w http.ResponseWriter, r *http.Request) {
	to := r.PostFormValue("to")
	if to != "light" && to != "dark" {
		to = "dark"
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "mrui_theme",
		Value:    to,
		Path:     orSlash(s.cfg.Server.BasePath),
		MaxAge:   int((365 * 24 * time.Hour).Seconds()),
		HttpOnly: true, // only the server reads it
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, s.safeReturn(r.PostFormValue("return")), http.StatusSeeOther)
}

// safeReturn keeps the theme toggle from being turned into an open redirect.
func (s *Server) safeReturn(p string) string {
	fallback := joinPath(s.cfg.Server.BasePath, "/r/"+s.cfg.Default().ID)
	if p == "" || !strings.HasPrefix(p, "/") {
		return fallback
	}
	// Anything that a browser could read as protocol-relative leaves the
	// origin. Two rules from the WHATWG URL spec make this wider than a "//"
	// check: a backslash counts as a slash in a special scheme, and tab, CR
	// and LF are stripped before parsing — so "/\evil.com" and "/\tevil.com"
	// both become "//evil.com". Control characters have no business in a
	// same-origin path anyway, so reject the lot.
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' || p[i] < 0x20 || p[i] == 0x7f {
			return fallback
		}
	}
	if len(p) > 1 && p[1] == '/' {
		return fallback
	}
	if bp := s.cfg.Server.BasePath; bp != "" && !strings.HasPrefix(p, bp+"/") {
		return fallback
	}
	return p
}

// --- shared helpers ----------------------------------------------------

type errorPage struct {
	Layout
	Code     int
	Headline string
	Detail   string
}

// lookup resolves the registry id in the path, writing an error page when it
// does not exist.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request) (config.Registry, registry.Client, bool) {
	rid := r.PathValue("rid")
	reg, found := s.cfg.Registry(rid)
	if !found {
		s.renderError(w, r, s.cfg.Default(), http.StatusNotFound, "No such registry",
			fmt.Sprintf("%q is not configured. Pick one from the registry menu.", rid))
		return config.Registry{}, nil, false
	}
	return reg, s.clients[rid], true
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, reg config.Registry, code int, headline, detail string) {
	page := &errorPage{Code: code, Headline: headline, Detail: detail}
	page.Layout = s.layout(r, reg, headline)
	w.WriteHeader(code)
	s.render(w, r, "error", page)
}

func (s *Server) layout(r *http.Request, current config.Registry, title string) Layout {
	theme, themeAuto := s.theme(r)
	l := Layout{
		Title:       title + " · " + s.cfg.UI.Title,
		UITitle:     s.cfg.UI.Title,
		BasePath:    s.cfg.Server.BasePath,
		Theme:       theme,
		ThemeAuto:   themeAuto,
		Asset:       s.asset,
		Version:     version.Version,
		Source:      version.Source,
		FooterNote:  s.cfg.UI.FooterNote,
		CurrentPath: joinPath(s.cfg.Server.BasePath, r.URL.RequestURI()),
		Nonce:       nonceFrom(r.Context()),
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// The theme toggle returns with a GET, which a POST route refuses.
		l.CurrentPath = joinPath(s.cfg.Server.BasePath, "/r/"+current.ID)
	}
	if title == s.cfg.UI.Title {
		l.Title = s.cfg.UI.Title
	}

	l.Registries = make([]RegistryOption, 0, len(s.cfg.Registries))
	for i, reg := range s.cfg.Registries {
		opt := RegistryOption{
			ID:          reg.ID,
			Name:        reg.Name,
			Host:        reg.PullTarget(),
			Description: reg.Description,
			Delete:      reg.DeleteEnabled,
			Active:      reg.ID == current.ID,
			State:       "unknown",
			HealthDelay: i * 120,
		}
		if st, ok := s.health.get(reg.ID); ok {
			opt.State, opt.Message = st.State, st.Message
		}
		l.Registries = append(l.Registries, opt)
		if opt.Active {
			l.Current = opt
		}
	}
	return l
}

// theme resolves the server-side theme hint. The cookie wins; otherwise the
// configured default decides. auto reports that neither did: the client script
// follows the system preference, and dark stands in without scripting.
func (s *Server) theme(r *http.Request) (theme string, auto bool) {
	if c, err := r.Cookie("mrui_theme"); err == nil {
		if c.Value == "dark" || c.Value == "light" {
			return c.Value, false
		}
	}
	if s.cfg.UI.Theme == "auto" {
		return "dark", true
	}
	return s.cfg.UI.Theme, false
}

// catalogUnauthorized explains a 401 on the catalog. It is usually not the
// credentials: Docker Hub and GitLab refuse to list repositories to anyone
// but an administrator, while the same credentials read every repository.
const catalogUnauthorized = "The registry refused to list its repositories with the configured credentials; " +
	"some registries never allow listing. Repository and image pages still work by URL."

// catalogError is the banner title and message for a failed catalog listing.
// With the GitHub source a 401 or 403 is about the token — expired, revoked,
// or missing a scope — so it says so, with GitHub's own explanation.
func catalogError(err error, source string) (title, msg string) {
	if !errors.Is(err, registry.ErrUnauthorized) {
		return "Cannot reach this registry", friendlyError(err)
	}
	// With an API source a 401 IS about the credential, and the API says why.
	reason := ""
	var status *registry.StatusError
	if errors.As(err, &status) && status.Message != "" {
		reason = " (" + status.Message + ")"
	}
	switch source {
	case registry.CatalogSourceGitHub:
		return "GitHub rejected the token", "GitHub rejected the configured token" + reason +
			". Check that it is valid and has read:packages, plus read:org to list organizations."
	case registry.CatalogSourceDockerHub:
		if status == nil || !strings.HasSuffix(status.URL, "/v2/auth/token") {
			return "Docker Hub refused the listing", "Docker Hub refused to list the configured namespaces" + reason +
				". Repository and image pages still work by URL."
		}
		return "Docker Hub rejected the credentials", "Docker Hub rejected the configured username and personal access token" + reason +
			". Check that the token is valid and not expired, and that the username is the token's owner."
	case registry.CatalogSourceGitLab:
		return "GitLab refused the listing", "GitLab refused to list the registry repositories" + reason +
			". Check that the token has read_api, and that its user is a member of each group: GitLab lists a group's repositories to its members only (name public projects instead)."
	default:
		return "Cannot list this registry", catalogUnauthorized
	}
}

// explain is friendlyError for a failure met while serving r. The page leaves
// out addresses and causes, so the whole error goes to the log — except for a
// 404, which is an answer, and for a visitor who left.
func (s *Server) explain(r *http.Request, reg config.Registry, err error) string {
	if r.Context().Err() == nil && !errors.Is(err, registry.ErrNotFound) {
		s.log.Warn("registry request failed", "registry", reg.ID, "path", r.URL.Path, "err", err)
	}
	return friendlyError(err)
}

// address matches a URL inside an error message.
var address = regexp.MustCompile(`https?://[^\s"]*[^\s":,.]`)

// friendlyError turns a client error into something an operator can act on,
// without leaking credentials or internal URLs.
func friendlyError(err error) string {
	var (
		status  *registry.StatusError
		timeout net.Error
		dns     *net.DNSError
		cert    *tls.CertificateVerificationError
		request *neturl.Error
	)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, registry.ErrUnauthorized):
		return "The registry rejected the configured credentials."
	case errors.Is(err, registry.ErrNotFound):
		return "The registry returned 404 for this request."
	case errors.Is(err, registry.ErrDeleteDenied):
		// Only reached with delete_enabled set here, so it is the registry's 405.
		return "Deletion is disabled on the registry itself. Distribution needs REGISTRY_STORAGE_DELETE_ENABLED=true and a restart."
	case errors.As(err, &status):
		msg := fmt.Sprintf("The server answered %d %s", status.StatusCode, http.StatusText(status.StatusCode))
		if status.Message != "" {
			msg += ": " + address.ReplaceAllString(strings.TrimSuffix(status.Message, "."), "(address hidden)")
		}
		return msg + "."
	case errors.As(err, &timeout) && timeout.Timeout():
		return "The registry did not answer in time."
	case errors.As(err, &dns):
		return "The registry's host name could not be resolved."
	case errors.As(err, &cert):
		return "The registry's TLS certificate could not be verified."
	case errors.As(err, &request):
		return "The registry could not be reached."
	default:
		return address.ReplaceAllString(err.Error(), "(address hidden)")
	}
}

func splitRepo(name string) (namespace, short string) {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		return name[:i], name[i+1:]
	}
	return "", name
}

func pullCommand(host, repo, ref string) string {
	if strings.HasPrefix(ref, "sha256:") {
		return fmt.Sprintf("docker pull %s/%s@%s", host, repo, ref)
	}
	return fmt.Sprintf("docker pull %s/%s:%s", host, repo, ref)
}

// splitEnv turns KEY=value strings into pairs, keeping registry order because
// later entries override earlier ones.
func splitEnv(env []string) []KV {
	out := make([]KV, 0, len(env))
	for _, e := range env {
		k, v, found := strings.Cut(e, "=")
		if !found {
			out = append(out, KV{Key: e})
			continue
		}
		out = append(out, KV{Key: k, Value: v})
	}
	return out
}

func sortedKV(m map[string]string) []KV {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]KV, 0, len(keys))
	for _, k := range keys {
		out = append(out, KV{Key: k, Value: m[k]})
	}
	return out
}

func prettyJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return string(raw)
	}
	return buf.String()
}

func intParam(r *http.Request, name string, def int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func orSlash(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// urlQueryEscape is url.QueryEscape with spaces as %20 rather than +, which
// reads better in a shared link.
func urlQueryEscape(s string) string {
	return strings.ReplaceAll(neturl.QueryEscape(s), "+", "%20")
}
