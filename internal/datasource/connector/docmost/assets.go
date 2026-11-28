package docmost

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/Tencent/WeKnora/internal/logger"
)

const (
	// maxPageImages mirrors the downstream docparser cap (maxRemoteImages): a
	// page carrying more data URI images loses the excess there, which would
	// leave the base64 blob in the stored Markdown forever. The budget covers
	// data URIs already present in the body plus the ones this file generates.
	maxPageImages = 30
	// maxPageInlineBytes caps the total size of the data URIs one page carries,
	// so an image-heavy page cannot balloon the sync payload.
	maxPageInlineBytes = 50 << 20
	// imageDownloadConcurrency bounds in-flight downloads per page.
	imageDownloadConcurrency = 4
	// imageCacheBytes bounds the cross-page attachment cache. Docmost copies
	// attachments when a page is duplicated, but the same page tree is often
	// synced twice per run; the cache is dropped whole when it would overflow.
	imageCacheBytes = 64 << 20

	minAttachmentIDLen = 8
	maxAttachmentIDLen = 64
	maxFileNameLen     = 255
)

// markdownImageRe matches a Markdown inline image and captures its src. The
// connector escapes spaces and parentheses, so the src never contains them in
// locally rendered bodies; server-rendered Markdown may quote the URL instead.
var markdownImageRe = regexp.MustCompile(`!\[([^\]]*)\]\(\s*<?([^()\s<>]+)>?\s*\)`)

// imageRef is one image occurrence in a page body. start/end delimit the src
// inside the Markdown so the rewrite can replace only the URL.
type imageRef struct {
	key      string // attachment id, used for de-duplication
	fileName string
	start    int
	end      int
}

// assetInliner replaces Docmost attachment references with inline data URIs.
// Persistence and provider:// rewriting are left to the downstream docparser
// image pipeline; the inliner performs the one step that pipeline cannot do on
// its own: an authenticated fetch of a private attachment.
type assetInliner struct {
	client   *client
	maxBytes int

	mu          sync.Mutex
	cache       map[string]string
	cachedBytes int
}

func newAssetInliner(c *client, maxBytes int) *assetInliner {
	if maxBytes <= 0 || maxBytes > maxImageBytes {
		maxBytes = maxImageBytes
	}
	return &assetInliner{client: c, maxBytes: maxBytes, cache: make(map[string]string, 16)}
}

// inline returns body with same-origin attachment images replaced by data URIs.
// It is best-effort: an image that is skipped, fails to download, or falls past
// the page budget keeps its original src, and image problems never fail the
// page.
func (a *assetInliner) inline(ctx context.Context, body string) string {
	if a == nil || a.client == nil || !strings.Contains(body, "![") {
		return body
	}
	available := maxPageImages - countDataURIImages(body)
	if available <= 0 {
		return body
	}
	refs := a.collect(body, available)
	if len(refs) == 0 {
		return body
	}
	uris := a.fetch(ctx, refs)
	if len(uris) == 0 {
		return body
	}
	return a.rewrite(body, refs, uris, available)
}

// collect returns image occurrences that look like a Docmost attachment, in
// document order and capped at the remaining page budget.
func (a *assetInliner) collect(body string, budget int) []imageRef {
	matches := markdownImageRe.FindAllStringSubmatchIndex(body, -1)
	refs := make([]imageRef, 0, len(matches))
	for _, m := range matches {
		if len(refs) >= budget {
			break
		}
		key, name, ok := a.parseRef(body[m[4]:m[5]])
		if !ok {
			continue
		}
		refs = append(refs, imageRef{key: key, fileName: name, start: m[4], end: m[5]})
	}
	return refs
}

// parseRef maps an image src onto a Docmost attachment. Relative paths,
// protocol-relative URLs and absolute same-origin URLs are accepted; every
// other host or scheme is left untouched, so the connector never sends its
// bearer token to a third party.
func (a *assetInliner) parseRef(src string) (string, string, bool) {
	s := strings.TrimSpace(src)
	if s == "" {
		return "", "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "attachment:") ||
		strings.HasPrefix(lower, "provider://") {
		return "", "", false
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", false
	}
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return "", "", false
	}
	if u.Host != "" && !a.client.sameOrigin(u) {
		return "", "", false
	}
	// Deployments may mount Docmost below a path prefix; accept both the
	// prefixed and the origin-rooted form of the attachment path.
	const marker = "/api/files/"
	idx := strings.Index(u.Path, marker)
	if idx < 0 {
		return "", "", false
	}
	id, name, found := strings.Cut(u.Path[idx+len(marker):], "/")
	if !found || !validAttachmentID(id) || !validFileName(name) {
		return "", "", false
	}
	decoded, err := url.PathUnescape(name)
	if err != nil || !validFileName(decoded) {
		return "", "", false
	}
	return id, decoded, true
}

func validAttachmentID(id string) bool {
	if len(id) < minAttachmentIDLen || len(id) > maxAttachmentIDLen {
		return false
	}
	for _, r := range id {
		if r > unicode.MaxASCII || !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// validFileName keeps one attachment name inside a single URL path segment.
func validFileName(name string) bool {
	if name == "" || len(name) > maxFileNameLen || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	return true
}

// fetch downloads the unique attachments of one page, reusing the cross-page
// cache. The returned map is keyed by attachment id and already trimmed to the
// page's inline byte budget.
func (a *assetInliner) fetch(ctx context.Context, refs []imageRef) map[string]string {
	uris := make(map[string]string, len(refs))
	inlineBytes := 0
	pending := make([]imageRef, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if _, dup := seen[ref.key]; dup {
			continue
		}
		seen[ref.key] = struct{}{}
		if uri, ok := a.cached(ref.key); ok {
			if inlineBytes+len(uri) <= maxPageInlineBytes {
				uris[ref.key] = uri
				inlineBytes += len(uri)
			} else {
				logImageSkip(ctx, ref.key, errImagePageFull)
			}
			continue
		}
		pending = append(pending, ref)
	}
	if len(pending) == 0 {
		return uris
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, imageDownloadConcurrency)
	for _, ref := range pending {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(ref imageRef) {
			defer wg.Done()
			defer func() { <-sem }()
			data, mime, err := a.client.downloadImage(ctx, ref.key, ref.fileName)
			if err != nil {
				logImageSkip(ctx, ref.key, err)
				return
			}
			if len(data) > a.maxBytes {
				logImageSkip(ctx, ref.key, errImageTooLarge)
				return
			}
			uri := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
			mu.Lock()
			if inlineBytes+len(uri) > maxPageInlineBytes {
				mu.Unlock()
				logImageSkip(ctx, ref.key, errImagePageFull)
				return
			}
			inlineBytes += len(uri)
			uris[ref.key] = uri
			mu.Unlock()
			a.remember(ref.key, uri)
		}(ref)
	}
	wg.Wait()
	return uris
}

// rewrite substitutes the src of every inlined occurrence, leaving skipped
// occurrences byte-for-byte intact.
func (a *assetInliner) rewrite(body string, refs []imageRef, uris map[string]string, available int) string {
	var b strings.Builder
	b.Grow(len(body))
	cursor := 0
	inlined, inlinedBytes := 0, 0
	for _, ref := range refs {
		uri := uris[ref.key]
		if uri == "" || inlined >= available || inlinedBytes+len(uri) > maxPageInlineBytes {
			continue
		}
		b.WriteString(body[cursor:ref.start])
		b.WriteString(uri)
		cursor = ref.end
		inlined++
		inlinedBytes += len(uri)
	}
	if inlined == 0 {
		return body
	}
	b.WriteString(body[cursor:])
	return b.String()
}

func (a *assetInliner) cached(key string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	uri, ok := a.cache[key]
	return uri, ok
}

func (a *assetInliner) remember(key, uri string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cachedBytes+len(uri) > imageCacheBytes {
		a.cache = make(map[string]string, 16)
		a.cachedBytes = 0
	}
	a.cache[key] = uri
	a.cachedBytes += len(uri)
}

// countDataURIImages counts data URI images already in the body: they consume
// the same downstream per-page budget as the ones this file generates.
func countDataURIImages(body string) int {
	return strings.Count(strings.ToLower(body), "data:image/")
}

// logImageSkip records a redacted warning: the attachment id is a UUID, and the
// error carries no page content or credentials.
func logImageSkip(ctx context.Context, id string, err error) {
	reason := "download_failed"
	switch {
	case errors.Is(err, errImageTooLarge):
		reason = "oversize"
	case errors.Is(err, errImageNotImage):
		reason = "not_an_image"
	case errors.Is(err, errImageRedirect):
		reason = "cross_origin_redirect"
	case errors.Is(err, errImagePageFull):
		reason = "page_budget"
	}
	logger.Warnf(ctx, "[Docmost] image %s skipped reason=%s", id, reason)
}
