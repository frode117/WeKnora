// Package docmost synchronizes Docmost wiki pages into a knowledge base.
//
// A Docmost space is the selectable resource (ResourceIDs are space UUIDs) and
// a Docmost page is the knowledge unit. Page UUIDs are the external identity, so
// renaming or moving a page keeps the same knowledge entry, while moving it to
// another space only changes its source resource.
package docmost

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

// Content acquisition modes. Docmost can return Markdown from the page-info
// endpoint (0.97+), raw ProseMirror JSON on older builds, or a single-page
// export. The Markdown mode is the default because it needs no export
// permission and writes no export audit entries.
const (
	parseModeMarkdown = "markdown"
	parseModeExport   = "export"
	parseModeLocal    = "local"
)

// File name layout modes.
const (
	folderModeNone  = "none"
	folderModeSpace = "space"
	folderModeTree  = "tree"
)

type config struct {
	baseURL  string
	email    string
	password string
	apiKey   string

	parseMode       string
	folderMode      string
	includeArchived bool

	// inlineImages downloads page attachments and inlines them as data URIs so
	// the downstream pipeline can store and describe them. Off skips every
	// attachment request, leaving the original Markdown src in place.
	inlineImages        bool
	maxInlineImageBytes int
}

func parseConfig(ds *types.DataSourceConfig) (config, error) {
	if ds == nil {
		return config{}, fmt.Errorf("%w: Docmost configuration is required", datasource.ErrInvalidConfig)
	}
	base, _ := ds.Credentials["base_url"].(string)
	if strings.TrimSpace(base) == "" {
		// base_url may also be echoed from Settings; accept either placement.
		base, _ = ds.Settings["base_url"].(string)
	}
	base, err := normalizeBaseURL(base)
	if err != nil {
		return config{}, err
	}

	email := strings.TrimSpace(stringValue(ds.Credentials["email"]))
	password := stringValue(ds.Credentials["password"])
	apiKey := strings.TrimSpace(stringValue(ds.Credentials["api_key"]))
	if apiKey == "" {
		if email == "" {
			return config{}, fmt.Errorf("%w: email is required", datasource.ErrInvalidConfig)
		}
		if password == "" {
			return config{}, fmt.Errorf("%w: password is required", datasource.ErrInvalidConfig)
		}
	}
	if strings.ContainsFunc(email, unicode.IsControl) || strings.ContainsFunc(password, unicode.IsControl) ||
		strings.ContainsFunc(apiKey, unicode.IsControl) {
		return config{}, fmt.Errorf("%w: credentials must not contain control characters", datasource.ErrInvalidConfig)
	}

	mode, err := enumSetting(ds.Settings["parse_mode"], parseModeMarkdown, parseModeMarkdown, parseModeExport, parseModeLocal)
	if err != nil {
		return config{}, fmt.Errorf("%w: parse_mode must be markdown, export or local", datasource.ErrInvalidConfig)
	}
	folders, err := enumSetting(ds.Settings["folder_mode"], folderModeNone, folderModeNone, folderModeSpace, folderModeTree)
	if err != nil {
		return config{}, fmt.Errorf("%w: folder_mode must be none, space or tree", datasource.ErrInvalidConfig)
	}
	archived, err := boolSetting(ds.Settings["include_archived"], false, "include_archived")
	if err != nil {
		return config{}, err
	}
	inline, err := boolSetting(ds.Settings["inline_images"], true, "inline_images")
	if err != nil {
		return config{}, err
	}
	maxBytes, err := intSetting(ds.Settings["max_inline_image_bytes"], maxImageBytes, "max_inline_image_bytes",
		64<<10, maxImageBytes)
	if err != nil {
		return config{}, err
	}

	return config{
		baseURL: base, email: email, password: password, apiKey: apiKey,
		parseMode: mode, folderMode: folders, includeArchived: archived,
		inlineImages: inline, maxInlineImageBytes: maxBytes,
	}, nil
}

func stringValue(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	return ""
}

func enumSetting(value any, fallback string, allowed ...string) (string, error) {
	if value == nil {
		return fallback, nil
	}
	s, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%w: expected a string setting", datasource.ErrInvalidConfig)
	}
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return fallback, nil
	}
	for _, candidate := range allowed {
		if s == candidate {
			return s, nil
		}
	}
	return "", fmt.Errorf("%w: unsupported value %q", datasource.ErrInvalidConfig, s)
}

func boolSetting(value any, fallback bool, key string) (bool, error) {
	switch v := value.(type) {
	case nil:
		return fallback, nil
	case bool:
		return v, nil
	case string:
		trimmed := strings.TrimSpace(strings.ToLower(v))
		if trimmed == "" {
			return fallback, nil
		}
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return false, fmt.Errorf("%w: %s must be a boolean", datasource.ErrInvalidConfig, key)
		}
		return parsed, nil
	default:
		return false, fmt.Errorf("%w: %s must be a boolean", datasource.ErrInvalidConfig, key)
	}
}

// intSetting accepts a JSON number or a numeric string and clamps nothing: an
// out-of-range value is rejected so a typo never silently changes behaviour.
func intSetting(value any, fallback int, key string, min, max int) (int, error) {
	var parsed int
	switch v := value.(type) {
	case nil:
		return fallback, nil
	case int:
		parsed = v
	case float64:
		parsed = int(v)
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return fallback, nil
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, fmt.Errorf("%w: %s must be an integer", datasource.ErrInvalidConfig, key)
		}
		parsed = n
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", datasource.ErrInvalidConfig, key)
	}
	if parsed < min || parsed > max {
		return 0, fmt.Errorf("%w: %s must be between %d and %d", datasource.ErrInvalidConfig, key, min, max)
	}
	return parsed, nil
}

// normalizeBaseURL accepts the workspace root URL, optionally below a deployment
// path prefix, and rejects anything that would leak credentials or redirect the
// connector to a different resource.
func normalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: base_url is required", datasource.ErrInvalidConfig)
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("%w: base_url must be an HTTP(S) workspace URL without credentials, query or fragment",
			datasource.ErrInvalidConfig)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	u.Host = strings.ToLower(u.Host)
	base := u.String()
	if err := datasource.ValidateConnectorBaseURL(base); err != nil {
		return "", fmt.Errorf("%w: %v", datasource.ErrInvalidConfig, err)
	}
	return base, nil
}

// scope binds cursors to one deployment and account without storing credentials.
// Rotating a password or an API key keeps the scope, so the sync can resume.
func (c config) scope() string {
	identity := c.email
	if identity == "" {
		identity = "api-key"
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(c.baseURL+"\x00"+identity)))
}

func parseResourceIDs(ids []string) ([]string, error) {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || strings.ContainsFunc(id, unicode.IsControl) || strings.ContainsAny(id, "/\\") {
			return nil, fmt.Errorf("%w: invalid Docmost space id", datasource.ErrInvalidConfig)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: select at least one Docmost space", datasource.ErrInvalidConfig)
	}
	sort.Strings(out)
	return out, nil
}

type space struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updatedAt"`
	CreatedAt string `json:"createdAt"`
}

func (s space) displayName() string {
	if strings.TrimSpace(s.Name) != "" {
		return strings.TrimSpace(s.Name)
	}
	if strings.TrimSpace(s.Slug) != "" {
		return strings.TrimSpace(s.Slug)
	}
	return s.ID
}

// page carries only fields the connector reads; Docmost returns more.
type page struct {
	ID              string          `json:"id"`
	SlugID          string          `json:"slugId"`
	Title           string          `json:"title"`
	ParentPageID    string          `json:"parentPageId"`
	SpaceID         string          `json:"spaceId"`
	CreatedAt       string          `json:"createdAt"`
	UpdatedAt       string          `json:"updatedAt"`
	DeletedAt       string          `json:"deletedAt"`
	HasChildren     bool            `json:"hasChildren"`
	LastUpdatedByID string          `json:"lastUpdatedById"`
	Content         json.RawMessage `json:"content"`
	Space           *space          `json:"space"`

	// Permissions is present on pages/info responses and tells whether the
	// account may edit; it is informational only.
	Permissions *struct {
		CanEdit        bool `json:"canEdit"`
		HasRestriction bool `json:"hasRestriction"`
	} `json:"permissions"`
}

func (p page) title() string {
	if t := strings.TrimSpace(p.Title); t != "" {
		return t
	}
	return untitledTitle
}

func (p page) updated() time.Time { return parseDocmostTime(p.UpdatedAt) }

func (p page) created() time.Time { return parseDocmostTime(p.CreatedAt) }

// markdownString reports the page body when the server answered with a Markdown
// string. An empty string is a real answer — a container page that only holds a
// child-page index renders to nothing — and must not be mistaken for a missing
// body: falling through to the ProseMirror parser on the raw JSON string is what
// turned every such page into a bogus "unexpected response" failure.
// Older Docmost builds ignore the format parameter and return ProseMirror JSON,
// which stays unclaimed here.
func (p page) markdownString() (string, bool) {
	if len(bytes.TrimSpace(p.Content)) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(p.Content, &s); err != nil {
		return "", false
	}
	return s, true
}

// docmostTimeLayouts covers RFC3339 with and without fractional seconds. A
// timestamp that does not parse is treated as unknown rather than as "now", so
// an unexpected format can never move the incremental watermark forward.
var docmostTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999-07:00",
	"2006-01-02 15:04:05",
}

func parseDocmostTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	for _, layout := range docmostTimeLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

const untitledTitle = "(untitled)"

// listEnvelope is the shape every Docmost list endpoint returns, wrapped by the
// global response interceptor in {"data": ..., "success": true, "status": 200}.
type listEnvelope[T any] struct {
	Data struct {
		Items []T `json:"items"`
		Meta  struct {
			Limit       int    `json:"limit"`
			HasNextPage bool   `json:"hasNextPage"`
			NextCursor  string `json:"nextCursor"`
		} `json:"meta"`
	} `json:"data"`
}

type itemEnvelope[T any] struct {
	Data T `json:"data"`
}
