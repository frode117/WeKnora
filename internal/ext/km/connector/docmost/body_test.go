package docmost

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestMarkdownStringClaimsEmptyBody(t *testing.T) {
	cases := []struct {
		raw      string
		markdown string
		claimed  bool
	}{
		{raw: `""`, markdown: "", claimed: true}, // container page
		{raw: `"# Title\n\ntext"`, markdown: "# Title\n\ntext", claimed: true},
		{raw: `null`, markdown: "", claimed: true},           // null is not a document either
		{raw: `{"type":"doc","content":[]}`, claimed: false}, // ProseMirror body
		{raw: ``, claimed: false},
	}
	for _, tc := range cases {
		got, ok := page{Content: json.RawMessage(tc.raw)}.markdownString()
		if ok != tc.claimed || got != tc.markdown {
			t.Fatalf("markdownString(%q) = (%q, %t), want (%q, %t)", tc.raw, got, ok, tc.markdown, tc.claimed)
		}
	}
}

// renderPageMarkdown must not report a JSON string as a malformed response: an
// empty Markdown body is an empty page, and a string that reached the local
// renderer is a caller bug that should degrade the same way.
func TestRenderPageMarkdownRejectsStringBody(t *testing.T) {
	for _, raw := range []string{`""`, `"# Title"`} {
		if _, err := renderPageMarkdown(json.RawMessage(raw)); !errors.Is(err, errEmptyPage) {
			t.Fatalf("renderPageMarkdown(%q) error = %v, want errEmptyPage", raw, err)
		}
	}
}

// A page whose server Markdown is empty but whose ProseMirror body has text must
// still be emitted: the serializer can drop nodes it does not understand.
func TestFullSyncRecoversBodyFromProseMirrorWhenMarkdownIsEmpty(t *testing.T) {
	fake := newFakeDocmost(t)
	fake.pages["page-3"] = page{
		ID: "page-3", SlugID: "p3", Title: "Container", SpaceID: "space-1",
		ParentPageID: "page-1", CreatedAt: "2026-01-01T00:00:00.000Z",
		UpdatedAt: "2026-01-02T03:04:05.000Z",
	}
	fake.emptyMarkdown["page-3"] = true
	fake.jsonDocs["page-3"] = json.RawMessage(`{"type":"doc","content":[` +
		`{"type":"subpages","attrs":{"dir":"auto"}},` +
		`{"type":"paragraph","content":[{"type":"text","text":"recovered from json"}]}]}`)

	items, err := NewConnector().FetchAll(context.Background(), testConfig(fake.server.URL), []string{"space-1"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	var found *types.FetchedItem
	for i := range items {
		if items[i].ExternalID == "page-3" {
			found = &items[i]
		}
	}
	if found == nil {
		t.Fatalf("page-3 was skipped even though its JSON body has text: %d items", len(items))
	}
	if !strings.Contains(string(found.Content), "recovered from json") {
		t.Fatalf("page-3 content = %q", string(found.Content))
	}
}

// emptyPageCounter records the empty-page signal the connector reports to the
// streaming handler.
type emptyPageCounter struct {
	collector
	empties int
}

func (h *emptyPageCounter) RecordEmptyPage() { h.empties++ }

// A page that loses its body must not keep its stale document in the knowledge
// base: the run emits a deletion for it, once.
func TestBodylessPageDeletesItsStaleDocument(t *testing.T) {
	fake := newFakeDocmost(t)
	fake.pages["page-3"] = page{
		ID: "page-3", SlugID: "p3", Title: "主機/Server", SpaceID: "space-1",
		ParentPageID: "page-1", CreatedAt: "2026-01-01T00:00:00.000Z",
		UpdatedAt: "2026-01-02T03:04:05.000Z",
	}
	cfg := testConfig(fake.server.URL)
	ctx := context.Background()

	first := &emptyPageCounter{}
	cur, err := NewConnector().FetchFullStream(ctx, cfg, nil, first)
	if err != nil {
		t.Fatalf("first FetchFullStream() error = %v", err)
	}
	if len(first.items) != 3 || first.empties != 0 {
		t.Fatalf("first run: %d items, %d empty pages; want 3, 0", len(first.items), first.empties)
	}

	// The page is emptied in Docmost: Markdown renders to "" and the JSON body
	// only keeps the child-page index.
	fake.emptyMarkdown["page-3"] = true
	fake.jsonDocs["page-3"] = json.RawMessage(`{"type":"doc","content":[` +
		`{"type":"subpages","attrs":{"dir":"auto"}}]}`)

	second := &emptyPageCounter{}
	if _, err := NewConnector().FetchFullStream(ctx, cfg, cur, second); err != nil {
		t.Fatalf("second FetchFullStream() error = %v", err)
	}
	if second.empties != 1 {
		t.Fatalf("empty pages reported = %d, want 1", second.empties)
	}
	deleted := 0
	for _, item := range second.items {
		if item.ExternalID == "page-3" && item.IsDeleted {
			deleted++
		}
		if code := item.Metadata["error_reason_code"]; code != "" {
			t.Fatalf("page %s failed with %s", item.ExternalID, code)
		}
	}
	if deleted != 1 {
		t.Fatalf("page-3 deletion emitted %d times, want 1 (%d items)", deleted, len(second.items))
	}
}

// A container page that never had a body has nothing to delete.
func TestBodylessPageNeverSyncedEmitsNoDeletion(t *testing.T) {
	fake := newFakeDocmost(t)
	fake.pages["page-3"] = page{
		ID: "page-3", SlugID: "p3", Title: "部門相關", SpaceID: "space-1",
		ParentPageID: "page-1", CreatedAt: "2026-01-01T00:00:00.000Z",
		UpdatedAt: "2026-01-02T03:04:05.000Z",
	}
	fake.emptyMarkdown["page-3"] = true
	fake.jsonDocs["page-3"] = json.RawMessage(`{"type":"doc","content":[{"type":"paragraph"}]}`)

	h := &emptyPageCounter{}
	if _, err := NewConnector().FetchFullStream(context.Background(), testConfig(fake.server.URL), nil, h); err != nil {
		t.Fatalf("FetchFullStream() error = %v", err)
	}
	if h.empties != 1 {
		t.Fatalf("empty pages reported = %d, want 1", h.empties)
	}
	for _, item := range h.items {
		if item.IsDeleted {
			t.Fatalf("unexpected deletion for %s", item.ExternalID)
		}
	}
}

// A container page (child-page index only, no text) must not be reported as a
// failure: it is skipped, and the rest of the space still syncs.
func TestFullSyncSkipsPageWithoutBody(t *testing.T) {
	fake := newFakeDocmost(t)
	fake.pages["page-3"] = page{
		ID: "page-3", SlugID: "p3", Title: "主機/Server", SpaceID: "space-1",
		ParentPageID: "page-1", CreatedAt: "2026-01-01T00:00:00.000Z",
		UpdatedAt: "2026-01-02T03:04:05.000Z",
	}
	fake.emptyMarkdown["page-3"] = true
	fake.jsonDocs["page-3"] = json.RawMessage(`{"type":"doc","content":[` +
		`{"type":"subpages","attrs":{"dir":"auto"}},` +
		`{"type":"paragraph","attrs":{"id":"x","indent":0}}]}`)

	items, err := NewConnector().FetchAll(context.Background(), testConfig(fake.server.URL), []string{"space-1"})
	if err != nil {
		t.Fatalf("FetchAll() error = %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("FetchAll() returned %d items, want 2 (page-1, page-2)", len(items))
	}
	for _, item := range items {
		if item.ExternalID == "page-3" {
			t.Fatalf("page-3 has no body but was emitted: %q", string(item.Content))
		}
	}
}
