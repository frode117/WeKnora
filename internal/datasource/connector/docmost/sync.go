package docmost

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	// checkpointEvery bounds how much progress a timeout can lose.
	checkpointEvery = 50

	maxTraversalDepth = 256
	maxTraversalPages = 200000

	// maxRecentPagesPerSpace caps one incremental window. Reaching it means the
	// change feed is no longer a cheap delta, so the space falls back to a full
	// scan instead of paging through the whole history.
	maxRecentPagesPerSpace = 4000

	// reconcileInterval is how often a read-only account (which cannot read the
	// trash) pays for a full page-ID scan to detect hard deletions.
	reconcileInterval = 24 * time.Hour

	// watermarkOverlap re-reads a small window before the last watermark.
	// Docmost's updatedAt can lag the actual edit, and the fingerprint check
	// makes the extra window free of re-embedding cost.
	watermarkOverlap = 10 * time.Minute

	// Deletion safety valves: a wiki that suddenly loses a large share of its
	// pages is far more likely to be a permission or listing failure.
	deletionDropPercent = 20
	deletionDropMinimum = 5

	maxTitleBytes = 200
)

type syncRun struct {
	ctx    context.Context
	client *client
	cfg    config
	h      datasource.StreamHandler
	cur    cursor
	spaces map[string]space
	// assets is nil when the data source opts out of image syncing; the
	// receiver methods handle a nil inliner by returning the body unchanged.
	assets *assetInliner

	seen    map[string]bool
	scanned int
	unsaved int
	changed int
	deleted int
	// emptyPages counts pages with no indexable body. They are skipped, not
	// failed; the count is logged once per run instead of per page.
	emptyPages int
}

func (c *Connector) runSync(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor,
	h datasource.StreamHandler, full bool,
) (*types.SyncCursor, error) {
	cfg, err := parseConfig(ds)
	if err != nil {
		return nil, err
	}
	roots, err := parseResourceIDs(ds.ResourceIDs)
	if err != nil {
		return nil, err
	}
	cur, err := prepareCursor(old, cfg.scope())
	if err != nil {
		return nil, err
	}
	cl := newClient(cfg)
	r := &syncRun{
		ctx: ctx, client: cl, cfg: cfg, h: h, cur: cur,
		seen: make(map[string]bool), unsaved: 1,
	}
	if cfg.inlineImages {
		r.assets = newAssetInliner(cl, cfg.maxInlineImageBytes)
	}
	defer r.client.http.CloseIdleConnections()

	spaces, err := r.client.listSpaces(ctx, cfg.includeArchived)
	if err != nil {
		return nil, r.abort(mapListingError(err))
	}
	r.spaces = make(map[string]space, len(spaces))
	for _, sp := range spaces {
		r.spaces[sp.ID] = sp
	}

	for _, id := range roots {
		sp, ok := r.spaces[id]
		if !ok {
			if err := r.dropSpace(id); err != nil {
				return nil, err
			}
			continue
		}
		if full {
			if err := r.syncSpaceFull(sp); err != nil {
				return nil, err
			}
			continue
		}
		if err := r.syncSpaceIncremental(sp); err != nil {
			return nil, err
		}
	}
	if err := r.checkpoint(); err != nil {
		return nil, err
	}
	logger.Infof(ctx, "[Docmost] sync finished full=%t changed=%d deleted=%d pages_listed=%d pages_without_body=%d",
		full, r.changed, r.deleted, r.scanned, r.emptyPages)
	return r.cur.toSyncCursor(), nil
}

func (r *syncRun) canceledOr(err error) error {
	if r.ctx.Err() != nil {
		return errors.Join(datasource.ErrSyncCanceled, r.ctx.Err())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(datasource.ErrSyncCanceled, err)
	}
	return err
}

// fatal separates "this page failed" from "the whole run cannot continue".
func (r *syncRun) fatal(err error) error {
	if errors.Is(err, datasource.ErrInvalidCredentials) {
		return r.abort(err)
	}
	if canceled := r.canceledOr(err); errors.Is(canceled, datasource.ErrSyncCanceled) {
		return canceled
	}
	return nil
}

func (r *syncRun) checkpoint() error {
	if err := r.canceledOr(nil); err != nil {
		return err
	}
	if err := r.h.Checkpoint(r.ctx, r.cur.toSyncCursor()); err != nil {
		return r.canceledOr(err)
	}
	r.unsaved = 0
	return nil
}

func (r *syncRun) mutated() error {
	r.unsaved++
	if r.unsaved >= checkpointEvery {
		return r.checkpoint()
	}
	return nil
}

// Source failures persist the progress already emitted; handler failures return
// directly and never advance the cursor past the unsuccessful operation.
func (r *syncRun) abort(err error) error {
	if canceled := r.canceledOr(err); errors.Is(canceled, datasource.ErrSyncCanceled) {
		return canceled
	}
	if r.unsaved > 0 {
		if checkpointErr := r.checkpoint(); checkpointErr != nil {
			return errors.Join(err, checkpointErr)
		}
	}
	return err
}

func (r *syncRun) emit(item types.FetchedItem) error {
	if err := r.canceledOr(nil); err != nil {
		return err
	}
	return r.canceledOr(r.h.Emit(r.ctx, item))
}

// dropSpace reports the pages of a selected space that disappeared from the
// space list. The listing is complete, so absence here is authoritative.
func (r *syncRun) dropSpace(spaceID string) error {
	known := r.cur.knownPages(spaceID)
	if len(known) == 0 {
		delete(r.cur.Spaces, spaceID)
		return nil
	}
	logger.Warnf(r.ctx, "[Docmost] space %s is no longer visible; reporting %d page(s) as deleted",
		spaceID, len(known))
	for _, id := range sortedKeys(known) {
		if err := r.emitDeleted(spaceID, id, known[id].Title); err != nil {
			return err
		}
		r.cur.space(spaceID).forget(id)
		if err := r.mutated(); err != nil {
			return err
		}
	}
	delete(r.cur.Spaces, spaceID)
	return r.checkpoint()
}

func (r *syncRun) syncSpaceFull(sp space) error {
	complete, err := r.walkSpace(sp, true)
	if err != nil {
		return err
	}
	if err := r.reconcileWith(sp, complete); err != nil {
		return err
	}
	sc := r.cur.space(sp.ID)
	sc.LastReconcile = time.Now().UTC().Format(time.RFC3339Nano)
	sc.Overflow = false
	return r.checkpoint()
}

func (r *syncRun) syncSpaceIncremental(sp space) error {
	sc := r.cur.space(sp.ID)
	watermark := parseDocmostTime(sc.Watermark)
	if watermark.IsZero() || sc.Overflow {
		logger.Infof(r.ctx, "[Docmost] space %s has no usable cursor; running a full scan", sp.ID)
		return r.syncSpaceFull(sp)
	}
	since := watermark.Add(-watermarkOverlap)
	scanned := 0
	err := r.client.recentPages(r.ctx, sp.ID, func(p page) bool {
		updated := p.updated()
		return !updated.IsZero() && !updated.After(since)
	}, func(p page) error {
		scanned++
		if scanned > maxRecentPagesPerSpace {
			return errRecentTooWide
		}
		if r.seen[p.ID] {
			return nil
		}
		return r.syncPage(sp, p, false)
	})
	if errors.Is(err, errRecentTooWide) {
		logger.Warnf(r.ctx, "[Docmost] space %s changed in more than %d pages; falling back to a full scan",
			sp.ID, maxRecentPagesPerSpace)
		return r.syncSpaceFull(sp)
	}
	if err != nil {
		return r.abort(mapListingError(err))
	}
	return r.reconcileIncremental(sp)
}

// walkSpace enumerates every page below a space, depth first. With fetch=false
// it only collects IDs, which is what the periodic reconciliation needs.
func (r *syncRun) walkSpace(sp space, fetch bool) (map[string]bool, error) {
	complete := make(map[string]bool)
	type frame struct {
		id    string
		depth int
	}
	stack := []frame{{id: "", depth: 0}}
	for len(stack) > 0 {
		if err := r.canceledOr(nil); err != nil {
			return nil, err
		}
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if current.depth > maxTraversalDepth {
			return nil, r.abort(invalidResponse())
		}
		pages, err := r.client.listChildPages(r.ctx, sp.ID, current.id)
		if err != nil {
			return nil, r.abort(mapListingError(err))
		}
		r.scanned += len(pages)
		if r.scanned > maxTraversalPages {
			return nil, r.abort(invalidResponse())
		}
		// Push children in reverse so the stack pops them in document order.
		for i := len(pages) - 1; i >= 0; i-- {
			p := pages[i]
			if complete[p.ID] {
				continue
			}
			complete[p.ID] = true
			if fetch {
				if err := r.syncPage(sp, p, true); err != nil {
					return nil, err
				}
			}
			if p.HasChildren {
				stack = append(stack, frame{id: p.ID, depth: current.depth + 1})
			}
		}
	}
	return complete, nil
}

func (r *syncRun) syncPage(sp space, p page, full bool) error {
	if err := r.canceledOr(nil); err != nil {
		return err
	}
	if r.seen[p.ID] {
		return nil
	}
	r.seen[p.ID] = true

	content, err := r.renderContent(p.ID)
	if err != nil {
		if errors.Is(err, errEmptyPage) {
			return r.skipEmptyPage(sp, p)
		}
		if fatal := r.fatal(err); fatal != nil {
			return fatal
		}
		if emitErr := r.emit(r.failureItem(sp, p, err)); emitErr != nil {
			if errors.Is(emitErr, datasource.ErrItemIngestFailed) {
				return r.markFailed(sp, p)
			}
			return emitErr
		}
		return r.markFailed(sp, p)
	}

	fingerprint := pageFingerprint(p.title(), content)
	if rec, known := r.cur.space(sp.ID).record(p.ID); known && rec.Hash == fingerprint && !full {
		// Same title and body: nothing to re-embed. The overlap window and the
		// unreliable updatedAt would otherwise recreate this page every round.
		datasource.RecordUnchangedItem(r.h)
		r.remember(sp, p, fingerprint)
		return r.mutated()
	}
	if err := r.emit(r.pageItem(sp, p, content)); err != nil {
		if errors.Is(err, datasource.ErrItemIngestFailed) {
			return r.markFailed(sp, p)
		}
		return err
	}
	r.remember(sp, p, fingerprint)
	r.changed++
	return r.mutated()
}

// skipEmptyPage handles a page with no indexable body: a container page that
// only lists its children, or a blank page. It is not a sync failure, so the
// run stays green and the page is reported as skipped rather than failed.
//
// A page that used to have a body and now renders empty must not keep its stale
// document in the knowledge base, so it is emitted as a deletion first. The
// empty fingerprint is then recorded, which keeps incremental runs from
// re-fetching the page while letting a later edit (new updatedAt) pick it up.
func (r *syncRun) skipEmptyPage(sp space, p page) error {
	sc := r.cur.space(sp.ID)
	if rec, known := sc.record(p.ID); known && rec.Hash != "" {
		if err := r.emitDeleted(sp.ID, p.ID, p.title()); err != nil {
			if errors.Is(err, datasource.ErrItemIngestFailed) {
				return r.markFailed(sp, p)
			}
			return err
		}
		sc.forget(p.ID)
	}
	datasource.RecordEmptyPage(r.h)
	r.emptyPages++
	r.remember(sp, p, pageFingerprint(p.title(), ""))
	return r.mutated()
}

// markFailed keeps the page untracked (or with an empty fingerprint) so a later
// round retries it, without ever letting the watermark skip past it.
func (r *syncRun) markFailed(sp space, p page) error {
	sc := r.cur.space(sp.ID)
	if rec, known := sc.record(p.ID); known {
		rec.Hash = ""
		sc.Pages[p.ID] = rec
		return r.mutated()
	}
	sc.remember(p.ID, pageRecord{Title: truncateTitle(p.title()), Parent: p.ParentPageID})
	return r.mutated()
}

func (r *syncRun) remember(sp space, p page, fingerprint string) {
	sc := r.cur.space(sp.ID)
	if !sc.remember(p.ID, pageRecord{
		Hash: fingerprint, Title: truncateTitle(p.title()), Parent: p.ParentPageID,
	}) {
		logger.Warnf(r.ctx, "[Docmost] space %s exceeded %d tracked pages; the next round rebuilds from a full scan",
			sp.ID, maxCursorPages)
	}
	sc.advance(p.updated())
}

// reconcileIncremental uses the trash listing when the account can read it and
// falls back to a periodic full ID scan otherwise. Hard deletions never appear
// in the change feed, so one of the two must run.
func (r *syncRun) reconcileIncremental(sp space) error {
	sc := r.cur.space(sp.ID)
	if len(sc.Pages) == 0 {
		sc.LastReconcile = time.Now().UTC().Format(time.RFC3339Nano)
		return r.checkpoint()
	}
	if sc.TrashCapable || !sc.TrashProbed {
		trashed, err := r.client.listTrashPageIDs(r.ctx, sp.ID)
		if err == nil {
			sc.TrashProbed, sc.TrashCapable = true, true
			return r.applyTrash(sp, trashed)
		}
		if !errors.Is(err, errTrashForbidden) {
			return r.abort(err)
		}
		sc.TrashProbed, sc.TrashCapable = true, false
		logger.Infof(r.ctx,
			"[Docmost] space %s: the account cannot list the trash; relying on periodic ID reconciliation", sp.ID)
	}
	last := parseDocmostTime(sc.LastReconcile)
	if !last.IsZero() && time.Since(last) < reconcileInterval {
		return nil
	}
	return r.reconcileByIDWalk(sp)
}

// applyTrash removes pages that Docmost reports as trashed. The trash listing is
// authoritative, so no drop-ratio guard is needed: every removal matches a page
// the source itself marked deleted.
func (r *syncRun) applyTrash(sp space, trashed []page) error {
	if len(trashed) == 0 {
		sc := r.cur.space(sp.ID)
		sc.LastReconcile = time.Now().UTC().Format(time.RFC3339Nano)
		return r.checkpoint()
	}
	byID := make(map[string]page, len(trashed))
	for _, p := range trashed {
		byID[p.ID] = p
	}
	known := r.cur.knownPages(sp.ID)
	removed := 0
	for _, id := range sortedKeys(known) {
		p, ok := byID[id]
		if !ok {
			continue
		}
		title := known[id].Title
		if title == "" {
			title = p.title()
		}
		if err := r.emitDeleted(sp.ID, id, title); err != nil {
			return err
		}
		r.cur.space(sp.ID).forget(id)
		removed++
		if err := r.mutated(); err != nil {
			return err
		}
	}
	sc := r.cur.space(sp.ID)
	sc.LastReconcile = time.Now().UTC().Format(time.RFC3339Nano)
	if removed > 0 {
		logger.Infof(r.ctx, "[Docmost] space %s: %d trashed page(s) reported as deleted", sp.ID, removed)
	}
	return r.checkpoint()
}

func (r *syncRun) reconcileByIDWalk(sp space) error {
	complete, err := r.walkSpace(sp, false)
	if err != nil {
		return err
	}
	if err := r.reconcileWith(sp, complete); err != nil {
		return err
	}
	sc := r.cur.space(sp.ID)
	sc.LastReconcile = time.Now().UTC().Format(time.RFC3339Nano)
	sc.Overflow = false
	return r.checkpoint()
}

// reconcileWith reports pages known to the cursor but absent from a complete
// listing. Anything less than a complete listing is discarded rather than
// interpreted as deletion.
func (r *syncRun) reconcileWith(sp space, complete map[string]bool) error {
	known := r.cur.knownPages(sp.ID)
	if len(known) == 0 {
		return nil
	}
	missing := make([]string, 0, 8)
	for id := range known {
		if !complete[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if len(complete) == 0 {
		logger.Warnf(r.ctx,
			"[Docmost] space %s listed no pages while %d are tracked; skipping deletion reconciliation",
			sp.ID, len(known))
		return nil
	}
	if len(missing) >= deletionDropMinimum && len(missing)*100 > len(known)*deletionDropPercent {
		logger.Warnf(r.ctx,
			"[Docmost] space %s would lose %d of %d tracked pages; skipping deletion reconciliation",
			sp.ID, len(missing), len(known))
		return nil
	}
	sort.Strings(missing)
	for _, id := range missing {
		if err := r.emitDeleted(sp.ID, id, known[id].Title); err != nil {
			return err
		}
		r.cur.space(sp.ID).forget(id)
		if err := r.mutated(); err != nil {
			return err
		}
	}
	return r.checkpoint()
}

func (r *syncRun) emitDeleted(spaceID, pageID, title string) error {
	item := types.FetchedItem{
		ExternalID: pageID, Title: title, IsDeleted: true, SourceResourceID: spaceID,
		Metadata: map[string]string{
			"channel": types.ChannelDocmost, "source_type": "docmost",
			"docmost_space_id": spaceID,
		},
	}
	if err := r.emit(item); err != nil {
		return err
	}
	r.deleted++
	return nil
}

// renderContent obtains the page body in Markdown and, unless the data source
// opted out, replaces private attachment images with inline data URIs so the
// downstream pipeline can store and describe them. Inlining is best-effort: a
// failed image keeps its original src and never fails the page.
func (r *syncRun) renderContent(pageID string) (string, error) {
	body, err := r.fetchContent(pageID)
	if err != nil {
		return "", err
	}
	return r.assets.inline(r.ctx, body), nil
}

// fetchContent obtains the page body in Markdown. The default path asks Docmost
// to render Markdown itself, which needs no export permission and writes no
// export audit entry; a build that ignores the format parameter returns
// ProseMirror JSON, which is converted locally.
func (r *syncRun) fetchContent(pageID string) (string, error) {
	switch r.cfg.parseMode {
	case parseModeExport:
		body, err := r.client.exportPage(r.ctx, pageID)
		if err != nil {
			return "", err
		}
		text := strings.TrimSpace(string(body))
		if text == "" {
			return "", errEmptyPage
		}
		return ensureTrailingNewline(text), nil
	case parseModeLocal:
		info, err := r.client.pageInfo(r.ctx, pageID, "json")
		if err != nil {
			return "", err
		}
		return renderPageMarkdown(info.Content)
	default:
		info, err := r.client.pageInfo(r.ctx, pageID, "markdown")
		if err != nil {
			return "", err
		}
		markdown, isMarkdown := info.markdownString()
		if !isMarkdown {
			return renderPageMarkdown(info.Content)
		}
		if strings.TrimSpace(markdown) != "" {
			return ensureTrailingNewline(markdown), nil
		}
		// The server serialized no Markdown. That is the normal answer for a
		// container page that only holds a child-page index, but the serializer
		// can also drop node types it does not understand, so re-read the
		// ProseMirror body and render it locally. A body with no text at all
		// still ends as errEmptyPage, which the sync records as a skip.
		raw, jsonErr := r.client.pageInfo(r.ctx, pageID, "json")
		if jsonErr != nil {
			return "", jsonErr
		}
		return renderPageMarkdown(raw.Content)
	}
}

func ensureTrailingNewline(text string) string {
	if strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

func (r *syncRun) failureItem(sp space, p page, err error) types.FetchedItem {
	code := fetchReason(err)
	// Deliberately no URL and no content: the datasource service treats an item
	// that only carries a URL as a web page to download, which would index the
	// Docmost app shell instead of the page body.
	return types.FetchedItem{
		ExternalID: p.ID, Title: p.title(), SourceResourceID: sp.ID,
		UpdatedAt: p.updated(),
		Metadata: map[string]string{
			"channel": types.ChannelDocmost, "source_type": "docmost",
			"docmost_space_id": sp.ID, "docmost_space_name": sp.displayName(),
			"docmost_page_id": p.ID,
			"error":           reasonText[code], "error_reason": reasonText[code],
			"error_reason_code": code,
		},
	}
}

func (r *syncRun) pageItem(sp space, p page, content string) types.FetchedItem {
	return types.FetchedItem{
		ExternalID:       p.ID,
		Title:            p.title(),
		Content:          []byte(content),
		ContentType:      "text/markdown",
		FileName:         r.fileName(sp, p),
		URL:              pageURL(r.cfg.baseURL, sp, p),
		UpdatedAt:        p.updated(),
		SourceResourceID: sp.ID,
		Metadata: map[string]string{
			"channel":                 types.ChannelDocmost,
			"source_type":             "docmost",
			"docmost_space_id":        sp.ID,
			"docmost_space_name":      sp.displayName(),
			"docmost_page_id":         p.ID,
			"docmost_slug_id":         p.SlugID,
			"docmost_parent_id":       p.ParentPageID,
			"docmost_page_path":       strings.Join(append(r.ancestorTitles(sp, p), p.title()), "/"),
			"docmost_last_updated_by": p.LastUpdatedByID,
			"source_created_at":       formatSourceTime(p.created()),
			"source_updated_at":       formatSourceTime(p.updated()),
		},
	}
}

func pageURL(baseURL string, sp space, p page) string {
	slug := sp.Slug
	if p.Space != nil && strings.TrimSpace(p.Space.Slug) != "" {
		slug = p.Space.Slug
	}
	if strings.TrimSpace(slug) == "" || strings.TrimSpace(p.SlugID) == "" {
		return ""
	}
	return strings.TrimRight(baseURL, "/") + "/s/" + slug + "/p/" + p.SlugID
}

func (r *syncRun) fileName(sp space, p page) string {
	name := datasource.SanitizeFileName(p.title()) + ".md"
	switch r.cfg.folderMode {
	case folderModeSpace:
		return datasource.SanitizeFileName(sp.displayName()) + "/" + name
	case folderModeTree:
		return strings.Join(append(r.ancestorTitles(sp, p), name), "/")
	default:
		return name
	}
}

// ancestorTitles resolves the parent chain from cursor titles, which the walk
// fills in document order. A missing or cyclic ancestor degrades to a shorter
// path instead of failing the page.
func (r *syncRun) ancestorTitles(sp space, p page) []string {
	sc := r.cur.space(sp.ID)
	chain := make([]string, 0, 4)
	parent := p.ParentPageID
	seen := map[string]bool{p.ID: true}
	for depth := 0; parent != "" && depth < 64; depth++ {
		rec, ok := sc.record(parent)
		if !ok || strings.TrimSpace(rec.Title) == "" || seen[parent] {
			break
		}
		seen[parent] = true
		chain = append([]string{datasource.SanitizeFileName(rec.Title)}, chain...)
		parent = rec.Parent
	}
	return append([]string{datasource.SanitizeFileName(sp.displayName())}, chain...)
}

func pageFingerprint(title, content string) string {
	digest := sha256.New()
	digest.Write([]byte(title))
	digest.Write([]byte{0})
	digest.Write([]byte(content))
	return fmt.Sprintf("%x", digest.Sum(nil))[:16]
}

func formatSourceTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func truncateTitle(title string) string {
	if len(title) <= maxTitleBytes {
		return title
	}
	trimmed := title[:maxTitleBytes]
	for len(trimmed) > 0 && !utf8.ValidString(trimmed) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	return trimmed
}

func sortedKeys(records map[string]pageRecord) []string {
	out := make([]string, 0, len(records))
	for id := range records {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
