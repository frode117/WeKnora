package docmost

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Tencent/WeKnora/internal/datasource"
)

var (
	errInvalidResponse = errors.New("docmost returned an invalid or incomplete response")
	errSSRFBlocked     = errors.New("docmost request blocked by the SSRF policy")
	errTooLarge        = errors.New("docmost response exceeds the size limit")
	errEmptyPage       = errors.New("docmost page has no readable body")
	errMFARequired     = errors.New("docmost account requires MFA and cannot be used by the connector")
	errTrashForbidden  = errors.New("docmost account cannot list trashed pages")
	errRecentTooWide   = errors.New("docmost change window is larger than the incremental budget")

	// Image download failures never fail a page: the occurrence keeps its
	// original Markdown src, so a transient image problem cannot change the
	// page fingerprint and force a needless re-embedding.
	errImageTooLarge = errors.New("docmost image exceeds the size limit")
	errImageNotImage = errors.New("docmost attachment is not an image")
	errImagePageFull = errors.New("docmost page image budget exhausted")
	errImageRedirect = errors.New("docmost image redirect left the configured base URL")
)

// Stable, translatable reason codes stored on failed items. Raw status codes and
// response bodies stay in server logs and never reach the API.
const (
	reasonAuthFailed       = "docmost_auth_failed"
	reasonPermissionDenied = "docmost_permission_denied"
	reasonNotFound         = "docmost_not_found"
	reasonRateLimited      = "docmost_rate_limited"
	reasonServerError      = "docmost_server_error"
	reasonPageTooLarge     = "docmost_page_too_large"
	reasonInvalidResponse  = "docmost_invalid_response"
	reasonEmptyPage        = "docmost_empty_page"
	reasonSSRFBlocked      = "docmost_ssrf_blocked"
	reasonFetchFailed      = "docmost_fetch_failed"
)

var reasonText = map[string]string{
	reasonAuthFailed:       "Docmost rejected the service account credentials",
	reasonPermissionDenied: "The Docmost account cannot read this page",
	reasonNotFound:         "The Docmost page was not found",
	reasonRateLimited:      "Docmost rate limited the request",
	reasonServerError:      "Docmost returned a server error",
	reasonPageTooLarge:     "The Docmost page exceeds the size limit",
	reasonInvalidResponse:  "Docmost returned an unexpected response",
	reasonEmptyPage:        "The Docmost page has no readable body",
	reasonSSRFBlocked:      "The Docmost request was blocked by the SSRF policy",
	reasonFetchFailed:      "Failed to fetch the page from Docmost",
}

func fetchReason(err error) string {
	switch {
	case errors.Is(err, errSSRFBlocked):
		return reasonSSRFBlocked
	case errors.Is(err, errTooLarge):
		return reasonPageTooLarge
	case errors.Is(err, errEmptyPage):
		return reasonEmptyPage
	case errors.Is(err, errInvalidResponse):
		return reasonInvalidResponse
	case errors.Is(err, datasource.ErrInvalidCredentials):
		return reasonAuthFailed
	}
	switch statusOf(err) {
	case http.StatusForbidden:
		return reasonPermissionDenied
	case http.StatusNotFound:
		return reasonNotFound
	case http.StatusTooManyRequests:
		return reasonRateLimited
	}
	if status := statusOf(err); status >= 500 {
		return reasonServerError
	}
	return reasonFetchFailed
}

func invalidResponse() error {
	return fmt.Errorf("%w: %w", datasource.ErrFetchFailed, errInvalidResponse)
}

// mapListingError keeps "the space or page list is unavailable" distinct from
// "the list is empty": callers must never treat a failed listing as deletions.
func mapListingError(err error) error {
	switch statusOf(err) {
	case http.StatusNotFound:
		return fmt.Errorf("%w: selected Docmost resource was not found", datasource.ErrResourceNotFound)
	case http.StatusForbidden:
		return fmt.Errorf("%w: %s", datasource.ErrFetchFailed, reasonText[reasonPermissionDenied])
	default:
		return err
	}
}
