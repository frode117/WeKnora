package docmost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
)

// allowTestServer whitelists loopback and the documentation host so the SSRF
// guard accepts the fake Docmost deployment.
func allowTestServer(t *testing.T) {
	t.Helper()
	t.Setenv("SSRF_WHITELIST", "127.0.0.1,docmost.example.com")
	t.Setenv("SSRF_WHITELIST_EXTRA", "")
	utils.ResetSSRFWhitelistForTest()
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
}

func testConfig(baseURL string) *types.DataSourceConfig {
	return &types.DataSourceConfig{
		Type: types.ConnectorTypeDocmost,
		Credentials: map[string]any{
			"base_url": baseURL, "email": "bot@example.com", "password": "secret",
		},
		ResourceIDs: []string{"space-1"},
	}
}

func TestParseConfig(t *testing.T) {
	allowTestServer(t)

	cfg, err := parseConfig(testConfig(" https://docmost.example.com/wiki/// "))
	if err != nil {
		t.Fatalf("parseConfig() error = %v", err)
	}
	if cfg.baseURL != "https://docmost.example.com/wiki" {
		t.Fatalf("baseURL = %q", cfg.baseURL)
	}
	if cfg.parseMode != parseModeMarkdown || cfg.folderMode != folderModeNone || cfg.includeArchived {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	withSettings := testConfig("https://docmost.example.com")
	withSettings.Settings = map[string]any{
		"parse_mode": "export", "folder_mode": "tree", "include_archived": "true",
	}
	cfg, err = parseConfig(withSettings)
	if err != nil {
		t.Fatalf("parseConfig() error = %v", err)
	}
	if cfg.parseMode != parseModeExport || cfg.folderMode != folderModeTree || !cfg.includeArchived {
		t.Fatalf("settings ignored: %+v", cfg)
	}

	invalidMode := testConfig("https://docmost.example.com")
	invalidMode.Settings = map[string]any{"parse_mode": "html"}
	if _, err := parseConfig(invalidMode); !errors.Is(err, datasource.ErrInvalidConfig) {
		t.Fatalf("parseConfig() accepted an unsupported parse_mode: %v", err)
	}

	noCredentials := &types.DataSourceConfig{
		Credentials: map[string]any{"base_url": "https://docmost.example.com"},
	}
	if _, err := parseConfig(noCredentials); err == nil {
		t.Fatal("parseConfig() accepted a configuration without credentials")
	}

	// An API key replaces the password pair; only base_url stays mandatory.
	apiKeyOnly := &types.DataSourceConfig{
		Credentials: map[string]any{"base_url": "https://docmost.example.com", "api_key": "key"},
	}
	if _, err := parseConfig(apiKeyOnly); err != nil {
		t.Fatalf("parseConfig() rejected an API key configuration: %v", err)
	}

	// A URL with embedded credentials must never be accepted: it would be
	// replayed on every request and could reach sync logs.
	embedded := &types.DataSourceConfig{
		Credentials: map[string]any{"base_url": "https://user:pw@docmost.example.com", "api_key": "key"},
	}
	if _, err := parseConfig(embedded); err == nil {
		t.Fatal("parseConfig() accepted credentials embedded in base_url")
	}
}

func TestParseResourceIDs(t *testing.T) {
	ids, err := parseResourceIDs([]string{" space-b ", "space-a", "space-a"})
	if err != nil {
		t.Fatalf("parseResourceIDs() error = %v", err)
	}
	if len(ids) != 2 || ids[0] != "space-a" || ids[1] != "space-b" {
		t.Fatalf("ids = %v", ids)
	}
	if _, err := parseResourceIDs(nil); err == nil {
		t.Fatal("parseResourceIDs() accepted an empty selection")
	}
	if _, err := parseResourceIDs([]string{"../etc"}); err == nil {
		t.Fatal("parseResourceIDs() accepted a path traversal value")
	}
}

func TestRenderPageMarkdown(t *testing.T) {
	doc := `{"type":"doc","content":[` +
		`{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Intro"}]},` +
		`{"type":"paragraph","content":[{"type":"text","text":"bold","marks":[{"type":"bold"}]},` +
		`{"type":"text","text":" and "},{"type":"text","text":"link","marks":[{"type":"link","attrs":{"href":"https://example.com/a b"}}]}]},` +
		`{"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"one"}]}]},` +
		`{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"two"}]}]}]},` +
		`{"type":"codeBlock","attrs":{"language":"go"},"content":[{"type":"text","text":"x := 1"}]},` +
		`{"type":"table","content":[{"type":"tableRow","content":[` +
		`{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"H1"}]}]},` +
		`{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"H2"}]}]}]},` +
		`{"type":"tableRow","content":[{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"a|b"}]}]},` +
		`{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"c"}]}]}]}]}]}`

	markdown, err := renderPageMarkdown(json.RawMessage(doc))
	if err != nil {
		t.Fatalf("renderPageMarkdown() error = %v", err)
	}
	for _, want := range []string{
		"## Intro",
		"**bold** and [link](https://example.com/a%20b)",
		"- one\n- two",
		"```go\nx := 1\n```",
		"| H1 | H2 |",
		"| a\\|b | c |",
	} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("markdown misses %q:\n%s", want, markdown)
		}
	}

	if _, err := renderPageMarkdown(json.RawMessage(`{"type":"doc","content":[]}`)); !errors.Is(err, errEmptyPage) {
		t.Fatalf("empty document error = %v", err)
	}
	if _, err := renderPageMarkdown(nil); !errors.Is(err, errEmptyPage) {
		t.Fatalf("nil content error = %v", err)
	}
	if _, err := renderPageMarkdown(json.RawMessage(`{`)); !errors.Is(err, errInvalidResponse) {
		t.Fatalf("broken JSON error = %v", err)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	original := cursor{SchemaVersion: cursorSchemaVersion, Scope: "scope-a"}
	space := original.space("space-1")
	space.advance(parseDocmostTime("2026-01-02T03:04:05.000Z"))
	space.remember("page-1", pageRecord{Hash: "h1", Title: "Home", Parent: ""})
	space.remember("page-2", pageRecord{Hash: "h2", Title: "Child", Parent: "page-1"})
	space.TrashProbed, space.TrashCapable = true, true

	saved := original.toSyncCursor()
	restored, err := decodeCursor(saved)
	if err != nil {
		t.Fatalf("decodeCursor() error = %v", err)
	}
	if restored.SchemaVersion != cursorSchemaVersion || restored.Scope != "scope-a" {
		t.Fatalf("envelope lost: %+v", restored)
	}
	decoded := restored.space("space-1")
	if decoded.Watermark != "2026-01-02T03:04:05Z" {
		t.Fatalf("watermark = %q", decoded.Watermark)
	}
	if record, ok := decoded.record("page-2"); !ok || record.Hash != "h2" || record.Parent != "page-1" {
		t.Fatalf("page record lost: %+v", record)
	}
	if !decoded.TrashCapable {
		t.Fatal("trash capability lost")
	}

	// A cursor minted for another deployment or account must not be reused:
	// page UUIDs would silently collide with a different wiki.
	if _, err := prepareCursor(saved, "scope-b"); err == nil {
		t.Fatal("prepareCursor() accepted a cursor from another scope")
	}
	if _, err := prepareCursor(&types.SyncCursor{ConnectorCursor: map[string]any{"schema_version": 99}}, "scope-a"); err == nil {
		t.Fatal("prepareCursor() accepted an unsupported schema version")
	}
}

func TestSpaceCursorOverflowAndWatermark(t *testing.T) {
	space := &spaceCursor{Pages: map[string]pageRecord{}}
	space.advance(parseDocmostTime("2026-01-02T00:00:00Z"))
	space.advance(parseDocmostTime("2026-01-01T00:00:00Z"))
	if space.Watermark != "2026-01-02T00:00:00Z" {
		t.Fatalf("watermark moved backwards: %q", space.Watermark)
	}

	space.Pages["page-1"] = pageRecord{Hash: "h"}
	if !space.remember("page-1", pageRecord{Hash: "h2"}) {
		t.Fatal("remember() refused an existing page")
	}
	if space.Overflow {
		t.Fatal("updating a tracked page must not mark the space as overflowed")
	}
}

func TestPageFingerprint(t *testing.T) {
	base := pageFingerprint("Title", "body")
	if base != pageFingerprint("Title", "body") {
		t.Fatal("fingerprint is not stable")
	}
	if base == pageFingerprint("Title!", "body") || base == pageFingerprint("Title", "body!") {
		t.Fatal("fingerprint ignores a change")
	}
	// Title and body must not be able to shift into each other.
	if pageFingerprint("ab", "c") == pageFingerprint("a", "bc") {
		t.Fatal("fingerprint collides across the title/body boundary")
	}
}

// fakeDocmost mirrors the Docmost routes and envelope the connector relies on.
type fakeDocmost struct {
	server  *httptest.Server
	trash   []string
	pages   map[string]page
	spaces  []space
	loginAt int
	// emptyMarkdown makes format=markdown answer with "", which is what a
	// container page renders to. jsonDocs overrides the ProseMirror body the
	// connector re-reads when (and only when) the Markdown came back empty.
	emptyMarkdown map[string]bool
	jsonDocs      map[string]json.RawMessage
}

func newFakeDocmost(t *testing.T) *fakeDocmost {
	t.Helper()
	allowTestServer(t)
	f := &fakeDocmost{
		emptyMarkdown: map[string]bool{},
		jsonDocs:      map[string]json.RawMessage{},
		spaces: []space{{ID: "space-1", Name: "Docs", Slug: "docs", Status: "active",
			UpdatedAt: "2026-01-02T03:04:05.000Z"}},
		pages: map[string]page{
			"page-1": {ID: "page-1", SlugID: "p1", Title: "Home", SpaceID: "space-1",
				HasChildren: true, CreatedAt: "2026-01-01T00:00:00.000Z",
				UpdatedAt: "2026-01-02T03:04:05.000Z"},
			"page-2": {ID: "page-2", SlugID: "p2", Title: "Child", SpaceID: "space-1",
				ParentPageID: "page-1", CreatedAt: "2026-01-01T00:00:00.000Z",
				UpdatedAt: "2026-01-02T03:04:05.000Z"},
		},
	}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, payload any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		f.loginAt++
		http.SetCookie(w, &http.Cookie{Name: "authToken", Value: "session-token", Path: "/"})
		write(w, map[string]any{"data": map[string]any{"success": true}})
	})
	mux.HandleFunc("/api/spaces", func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{"data": map[string]any{
			"items": f.spaces,
			"meta":  map[string]any{"limit": 100, "hasNextPage": false, "nextCursor": nil},
		}})
	})
	mux.HandleFunc("/api/pages/sidebar-pages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			PageID string `json:"pageId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		items := make([]page, 0, 2)
		for _, candidate := range f.pages {
			if candidate.ParentPageID != payload.PageID {
				continue
			}
			items = append(items, candidate)
		}
		write(w, map[string]any{"data": map[string]any{"items": items,
			"meta": map[string]any{"limit": 100, "hasNextPage": false, "nextCursor": nil}}})
	})
	mux.HandleFunc("/api/pages/info", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			PageID string `json:"pageId"`
			Format string `json:"format"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		target, ok := f.pages[payload.PageID]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			write(w, map[string]any{"message": "not found"})
			return
		}
		var content any
		switch payload.Format {
		case "markdown":
			content = "# " + target.Title + "\n\nbody of " + target.ID + "\n"
			if f.emptyMarkdown[target.ID] {
				content = ""
			}
		case "json":
			if doc, ok := f.jsonDocs[target.ID]; ok {
				content = doc
			} else {
				content = map[string]any{"type": "doc", "content": []map[string]any{
					{"type": "paragraph", "content": []map[string]any{
						{"type": "text", "text": "body of " + target.ID},
					}},
				}}
			}
		default:
			t.Errorf("pageInfo() asked for an unsupported format %q", payload.Format)
		}
		write(w, map[string]any{"data": map[string]any{
			"id": target.ID, "slugId": target.SlugID, "title": target.Title,
			"spaceId": target.SpaceID, "parentPageId": target.ParentPageID,
			"createdAt": target.CreatedAt, "updatedAt": target.UpdatedAt,
			"content":     content,
			"permissions": map[string]any{"canEdit": true, "hasRestriction": false},
		}})
	})
	mux.HandleFunc("/api/pages/recent", func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{"data": map[string]any{"items": []page{},
			"meta": map[string]any{"limit": 100, "hasNextPage": false, "nextCursor": nil}}})
	})
	mux.HandleFunc("/api/pages/trash", func(w http.ResponseWriter, r *http.Request) {
		items := make([]page, 0, len(f.trash))
		for _, id := range f.trash {
			if target, ok := f.pages[id]; ok {
				items = append(items, target)
			}
		}
		write(w, map[string]any{"data": map[string]any{"items": items,
			"meta": map[string]any{"limit": 100, "hasNextPage": false, "nextCursor": nil}}})
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func TestFullSyncEmitsPagesAndDeletesTrashedPages(t *testing.T) {
	fake := newFakeDocmost(t)
	connector := NewConnector()
	cfg := testConfig(fake.server.URL)

	items, err := connector.FetchAll(context.Background(), cfg, []string{"space-1"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("FetchAll() returned %d items, want 2", len(items))
	}
	byID := map[string]types.FetchedItem{}
	for _, item := range items {
		byID[item.ExternalID] = item
	}
	home, ok := byID["page-1"]
	if !ok {
		t.Fatalf("page-1 missing from %v", byID)
	}
	if home.ContentType != "text/markdown" || !strings.Contains(string(home.Content), "body of page-1") {
		t.Fatalf("unexpected content: %q", string(home.Content))
	}
	if home.FileName != "Home.md" {
		t.Fatalf("FileName = %q", home.FileName)
	}
	if home.URL != fake.server.URL+"/s/docs/p/p1" {
		t.Fatalf("URL = %q", home.URL)
	}
	if home.SourceResourceID != "space-1" || home.Metadata["channel"] != types.ChannelDocmost {
		t.Fatalf("resource/channel metadata = %+v", home.Metadata)
	}
	if fake.loginAt != 1 {
		t.Fatalf("logged in %d times, want 1 (the token must be cached)", fake.loginAt)
	}

	// The child page is moved to the trash; an incremental round must report it
	// as deleted even though the change feed carries no deletion event.
	stream := &collector{}
	next, err := connector.FetchStream(context.Background(), cfg, nil, stream)
	if err != nil {
		t.Fatalf("FetchStream() error = %v", err)
	}
	if len(stream.items) != 2 || next == nil {
		t.Fatalf("full stream returned %d items", len(stream.items))
	}

	fake.trash = []string{"page-2"}
	deleted, _, err := connector.FetchIncremental(context.Background(), cfg, next)
	if err != nil {
		t.Fatalf("FetchIncremental() error = %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("FetchIncremental() returned %d items, want 1 deletion: %+v", len(deleted), deleted)
	}
	if !deleted[0].IsDeleted || deleted[0].ExternalID != "page-2" {
		t.Fatalf("unexpected deletion item: %+v", deleted[0])
	}
	if deleted[0].Title != "Child" {
		t.Fatalf("deletion title = %q", deleted[0].Title)
	}
}

func TestValidateRejectsBadCredentials(t *testing.T) {
	fake := newFakeDocmost(t)
	connector := NewConnector()

	cfg := testConfig(fake.server.URL)
	if err := connector.Validate(context.Background(), cfg); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	broken := testConfig(fake.server.URL)
	broken.Credentials["base_url"] = "://not-a-url"
	if err := connector.Validate(context.Background(), broken); err == nil {
		t.Fatal("Validate() accepted a malformed base_url")
	}
}
