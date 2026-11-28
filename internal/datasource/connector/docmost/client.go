package docmost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/utils"
)

const (
	requestTimeout = 90 * time.Second
	loginTimeout   = 30 * time.Second

	// maxResponseBytes bounds one response body. A wiki page plus its embedded
	// metadata stays far below this; the limit exists so a wrong base_url can
	// never stream an unbounded payload into the sync worker.
	maxResponseBytes = 64 << 20

	pageLimit           = 100
	maxPaginationRounds = 10000
	maxRetries          = 3
	userAgent           = "WeKnora-Docmost-Connector/1.0"
)

// httpError exposes only the operation and status. Response bodies can contain
// page content and must never reach sync logs or the API response.
type httpError struct {
	op     string
	status int
}

func (e *httpError) Error() string { return fmt.Sprintf("Docmost %s: HTTP %d", e.op, e.status) }

func (e *httpError) Unwrap() error {
	if e.status == http.StatusUnauthorized {
		return datasource.ErrInvalidCredentials
	}
	return datasource.ErrFetchFailed
}

func statusOf(err error) int {
	var e *httpError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

type client struct {
	base *url.URL
	cfg  config
	http *http.Client

	mu    sync.Mutex
	token string
}

func newClient(cfg config) *client {
	u, _ := url.Parse(cfg.baseURL)
	policy := utils.DefaultSSRFSafeHTTPClientConfig()
	policy.Timeout = requestTimeout
	// A bearer token must never follow a redirect to another origin, even one
	// that the shared SSRF whitelist would allow.
	policy.SameOriginRedirectsOnly = true
	return &client{base: u, cfg: cfg, http: utils.NewSSRFSafeHTTPClient(policy), token: cfg.apiKey}
}

func (c *client) endpoint(path string) string {
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	u.RawPath = ""
	return u.String()
}

func (c *client) invalidateToken() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.apiKey == "" {
		c.token = ""
	}
}

// authToken returns the cached bearer token, logging in at most once. The mutex
// is held across the login request on purpose: concurrent page fetches must not
// each create a session.
func (c *client) authToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" {
		return c.token, nil
	}
	token, err := c.login(ctx)
	if err != nil {
		return "", err
	}
	c.token = token
	return token, nil
}

// login exchanges the service account credentials for a Docmost session token.
// Docmost answers with an empty body plus an authToken cookie; some deployments
// also return the token in the JSON body, so both are accepted.
func (c *client) login(ctx context.Context) (string, error) {
	payload, err := json.Marshal(map[string]string{"email": c.cfg.email, "password": c.cfg.password})
	if err != nil {
		return "", fmt.Errorf("%w: encode Docmost credentials", datasource.ErrInvalidConfig)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/api/auth/login"), bytes.NewReader(payload))
	if err != nil {
		return "", invalidResponse()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	loginClient := *c.http
	loginClient.Timeout = loginTimeout
	resp, err := loginClient.Do(req)
	if err != nil {
		return "", c.networkError(ctx, "login", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", invalidResponse()
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusBadRequest, http.StatusForbidden:
		return "", fmt.Errorf("%w: Docmost rejected the email or password", datasource.ErrInvalidCredentials)
	default:
		return "", &httpError{op: "login", status: resp.StatusCode}
	}

	// With MFA enabled Docmost returns a challenge instead of a session cookie.
	var challenge struct {
		UserHasMFA       bool `json:"userHasMfa"`
		RequiresMFASetup bool `json:"requiresMfaSetup"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &challenge) == nil &&
		(challenge.UserHasMFA || challenge.RequiresMFASetup) {
		return "", fmt.Errorf("%w: %v", datasource.ErrInvalidCredentials, errMFARequired)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "authToken" && cookie.Value != "" {
			return cookie.Value, nil
		}
	}
	var direct struct {
		AccessToken string `json:"accessToken"`
		Token       string `json:"token"`
	}
	if json.Unmarshal(body, &direct) == nil {
		if direct.AccessToken != "" {
			return direct.AccessToken, nil
		}
		if direct.Token != "" {
			return direct.Token, nil
		}
	}
	return "", fmt.Errorf("%w: Docmost login returned no session token", datasource.ErrInvalidCredentials)
}

func (c *client) networkError(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, utils.ErrSSRFRedirectBlocked) {
		return fmt.Errorf("%w: %w", datasource.ErrFetchFailed, errSSRFBlocked)
	}
	return fmt.Errorf("%w: Docmost %s request failed", datasource.ErrFetchFailed, op)
}

// call performs one authenticated JSON request with bounded retries. It returns
// the raw body so callers can decode envelopes or export payloads.
func (c *client) call(ctx context.Context, op, path string, payload any) ([]byte, http.Header, error) {
	var body []byte
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: encode Docmost %s request", datasource.ErrInvalidConfig, op)
		}
		body = raw
	}

	relogged := false
	for attempt := 0; ; attempt++ {
		token, err := c.authToken(ctx)
		if err != nil {
			return nil, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(path), bytes.NewReader(body))
		if err != nil {
			return nil, nil, invalidResponse()
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", userAgent)

		resp, err := c.http.Do(req)
		if err != nil {
			if attempt < maxRetries && ctx.Err() == nil && !errors.Is(err, utils.ErrSSRFRedirectBlocked) {
				if err := sleepCtx(ctx, backoff(attempt)); err != nil {
					return nil, nil, err
				}
				continue
			}
			return nil, nil, c.networkError(ctx, op, err)
		}

		data, readErr := readLimited(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && !relogged && c.cfg.apiKey == "" {
			// A session can expire mid-sync. Re-authenticate once, then replay
			// the same request; the caller sees no failure.
			relogged = true
			c.invalidateToken()
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			if attempt < maxRetries {
				delay := retryAfter(resp.Header, attempt)
				if delay > 60*time.Second {
					return nil, nil, &httpError{op: op, status: resp.StatusCode}
				}
				if err := sleepCtx(ctx, delay); err != nil {
					return nil, nil, err
				}
				continue
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, nil, &httpError{op: op, status: resp.StatusCode}
		}
		if readErr != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			return nil, nil, invalidResponse()
		}
		return data, resp.Header, nil
	}
}

func readLimited(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, errTooLarge
	}
	return data, nil
}

func backoff(attempt int) time.Duration {
	delay := time.Duration(1<<attempt) * time.Second
	if delay > 8*time.Second {
		delay = 8 * time.Second
	}
	return delay
}

func retryAfter(header http.Header, attempt int) time.Duration {
	if raw := strings.TrimSpace(header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil && seconds >= 0 {
			delay := time.Duration(seconds) * time.Second
			if delay > 60*time.Second {
				return 61 * time.Second // let the caller stop instead of sleeping
			}
			return delay
		}
	}
	return backoff(attempt)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *client) callJSON(ctx context.Context, op, path string, payload, out any) error {
	data, _, err := c.call(ctx, op, path, payload)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return invalidResponse()
	}
	if err := json.Unmarshal(data, out); err != nil {
		return invalidResponse()
	}
	return nil
}

func (c *client) listSpaces(ctx context.Context, includeArchived bool) ([]space, error) {
	status := "active"
	if includeArchived {
		status = "all"
	}
	out := make([]space, 0, 16)
	cursor := ""
	for round := 0; round < maxPaginationRounds; round++ {
		payload := map[string]any{"limit": pageLimit, "status": status}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		var resp listEnvelope[space]
		if err := c.callJSON(ctx, "list spaces", "/api/spaces", payload, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Data.Items {
			if item.ID == "" {
				return nil, invalidResponse()
			}
			out = append(out, item)
		}
		if !resp.Data.Meta.HasNextPage || resp.Data.Meta.NextCursor == "" {
			return out, nil
		}
		cursor = resp.Data.Meta.NextCursor
	}
	return nil, invalidResponse()
}

func (c *client) listChildPages(ctx context.Context, spaceID, parentID string) ([]page, error) {
	out := make([]page, 0, pageLimit)
	cursor := ""
	for round := 0; round < maxPaginationRounds; round++ {
		payload := map[string]any{"spaceId": spaceID, "limit": pageLimit}
		if parentID != "" {
			payload["pageId"] = parentID
		}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		var resp listEnvelope[page]
		if err := c.callJSON(ctx, "list pages", "/api/pages/sidebar-pages", payload, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Data.Items {
			if item.ID == "" {
				return nil, invalidResponse()
			}
			item.SpaceID = spaceID
			item.ParentPageID = parentOr(item.ParentPageID, parentID)
			out = append(out, item)
		}
		if !resp.Data.Meta.HasNextPage || resp.Data.Meta.NextCursor == "" {
			return out, nil
		}
		cursor = resp.Data.Meta.NextCursor
	}
	return nil, invalidResponse()
}

func parentOr(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

// recentPages walks /api/pages/recent newest first. Docmost has no "since"
// filter, so the caller stops the walk once the watermark is reached. A window
// that exceeds maxPaginationRounds means incremental is not viable this round.
func (c *client) recentPages(
	ctx context.Context, spaceID string, stop func(page) bool, visit func(page) error,
) error {
	cursor := ""
	for round := 0; round < maxPaginationRounds; round++ {
		payload := map[string]any{"spaceId": spaceID, "limit": pageLimit}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		var resp listEnvelope[page]
		if err := c.callJSON(ctx, "list changes", "/api/pages/recent", payload, &resp); err != nil {
			return err
		}
		for _, item := range resp.Data.Items {
			if item.ID == "" {
				return invalidResponse()
			}
			item.SpaceID = spaceID
			if stop != nil && stop(item) {
				return nil
			}
			if err := visit(item); err != nil {
				return err
			}
		}
		if !resp.Data.Meta.HasNextPage || resp.Data.Meta.NextCursor == "" {
			return nil
		}
		cursor = resp.Data.Meta.NextCursor
	}
	return errRecentTooWide
}

func (c *client) pageInfo(ctx context.Context, pageID, format string) (*page, error) {
	payload := map[string]any{"pageId": pageID}
	if format != "" {
		payload["format"] = format
	}
	var resp itemEnvelope[page]
	if err := c.callJSON(ctx, "read page", "/api/pages/info", payload, &resp); err != nil {
		return nil, err
	}
	if resp.Data.ID != pageID {
		return nil, invalidResponse()
	}
	return &resp.Data, nil
}

// exportPage returns the server-rendered Markdown for a single page.
func (c *client) exportPage(ctx context.Context, pageID string) ([]byte, error) {
	payload := map[string]any{
		"pageId": pageID, "format": "markdown",
		"includeChildren": false, "includeAttachments": false,
	}
	data, header, err := c.call(ctx, "export page", "/api/pages/export", payload)
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(header.Get("Content-Type")), "zip") {
		return nil, invalidResponse()
	}
	// Older builds wrap the export in the global response envelope; unwrap when
	// the body is JSON and carries a string payload.
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
		var envelope itemEnvelope[string]
		if json.Unmarshal(trimmed, &envelope) == nil && strings.TrimSpace(envelope.Data) != "" {
			return []byte(envelope.Data), nil
		}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errEmptyPage
	}
	return data, nil
}

// listTrashPageIDs returns the pages currently in the space trash. It needs the
// Edit space permission; a read-only account gets errTrashForbidden and the
// connector falls back to periodic ID reconciliation.
func (c *client) listTrashPageIDs(ctx context.Context, spaceID string) ([]page, error) {
	out := make([]page, 0, 32)
	cursor := ""
	for round := 0; round < maxPaginationRounds; round++ {
		payload := map[string]any{"spaceId": spaceID, "limit": pageLimit}
		if cursor != "" {
			payload["cursor"] = cursor
		}
		var resp listEnvelope[page]
		if err := c.callJSON(ctx, "list trash", "/api/pages/trash", payload, &resp); err != nil {
			if statusOf(err) == http.StatusForbidden {
				return nil, errTrashForbidden
			}
			return nil, err
		}
		for _, item := range resp.Data.Items {
			if item.ID == "" {
				return nil, invalidResponse()
			}
			item.SpaceID = spaceID
			out = append(out, item)
		}
		if !resp.Data.Meta.HasNextPage || resp.Data.Meta.NextCursor == "" {
			return out, nil
		}
		cursor = resp.Data.Meta.NextCursor
	}
	return nil, invalidResponse()
}
