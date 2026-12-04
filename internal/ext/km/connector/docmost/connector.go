package docmost

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

// ConnectorType is the registry key and the knowledge channel for Docmost.
// Both live here rather than in internal/types so upstream files stay untouched.
const (
	ConnectorType = "docmost"
	Channel       = "docmost"
)

// emptyPageRecorder is an optional StreamHandler capability. The service's
// streaming handler implements it so a skipped body-less page is counted as
// skipped instead of vanishing from the run total.
type emptyPageRecorder interface {
	RecordEmptyPage()
}

func recordEmptyPage(h datasource.StreamHandler) {
	if r, ok := h.(emptyPageRecorder); ok {
		r.RecordEmptyPage()
	}
}

var (
	_ datasource.Connector                     = (*Connector)(nil)
	_ datasource.FullStreamingConnector        = (*Connector)(nil)
	_ datasource.ItemFailureIsolatingConnector = (*Connector)(nil)
)

// Connector keeps no credentials or sync state between data sources.
type Connector struct{}

// NewConnector creates a Docmost connector.
func NewConnector() *Connector { return &Connector{} }

// Type returns the registered connector type.
func (*Connector) Type() string { return ConnectorType }

// IsolatesItemIngestFailures reports that Docmost pages are tracked one by one,
// so a page the account cannot read does not block the rest of the space.
func (*Connector) IsolatesItemIngestFailures() bool { return true }

// Validate logs in and lists the spaces visible to the account. It performs a
// real request instead of a synthetic probe: the same call the sync makes first.
func (*Connector) Validate(ctx context.Context, ds *types.DataSourceConfig) error {
	cfg, err := parseConfig(ds)
	if err != nil {
		return err
	}
	if len(ds.ResourceIDs) > 0 {
		if _, err := parseResourceIDs(ds.ResourceIDs); err != nil {
			return err
		}
	}
	c := newClient(cfg)
	defer c.http.CloseIdleConnections()
	if _, err := c.listSpaces(ctx, cfg.includeArchived); err != nil {
		return fmt.Errorf("docmost connection failed: %w", err)
	}
	return nil
}

// ValidateCredentials is the discovery-only check behind the "test connection"
// button; it validates no data source state and persists nothing.
func (c *Connector) ValidateCredentials(ctx context.Context, ds *types.DataSourceConfig) error {
	return c.Validate(ctx, ds)
}

// ListResources returns the Docmost spaces visible to the account. Spaces are a
// flat list, so a lazy-load request for a specific parent has nothing to add.
func (*Connector) ListResources(
	ctx context.Context, ds *types.DataSourceConfig, parentID string,
) ([]types.Resource, error) {
	if parentID != "" {
		return []types.Resource{}, nil
	}
	cfg, err := parseConfig(ds)
	if err != nil {
		return nil, err
	}
	c := newClient(cfg)
	defer c.http.CloseIdleConnections()
	spaces, err := c.listSpaces(ctx, cfg.includeArchived)
	if err != nil {
		return nil, mapListingError(err)
	}
	out := make([]types.Resource, 0, len(spaces))
	for _, sp := range spaces {
		resource := types.Resource{
			ExternalID:  sp.ID,
			Name:        sp.displayName(),
			Type:        "wiki_space",
			Description: sp.Slug,
			ModifiedAt:  parseDocmostTime(sp.UpdatedAt),
			Metadata:    map[string]interface{}{"status": sp.Status},
		}
		if sp.Slug != "" {
			resource.URL = strings.TrimRight(cfg.baseURL, "/") + "/s/" + sp.Slug
		}
		out = append(out, resource)
	}
	// Deterministic order keeps the picker stable and the response cacheable.
	sort.Slice(out, func(i, j int) bool { return out[i].ExternalID < out[j].ExternalID })
	return out, nil
}

// ResolveResourceAncestors has nothing to do for Docmost: spaces are a flat
// list, so a selection has no ancestors to reveal.
func (*Connector) ResolveResourceAncestors(
	_ context.Context, _ *types.DataSourceConfig, _ []string,
) ([]string, error) {
	return []string{}, nil
}

type collector struct{ items []types.FetchedItem }

func (h *collector) Emit(_ context.Context, item types.FetchedItem) error {
	h.items = append(h.items, item)
	return nil
}

func (*collector) Checkpoint(context.Context, *types.SyncCursor) error { return nil }

// FetchAll collects a fresh, complete sync of the selected spaces.
func (c *Connector) FetchAll(
	ctx context.Context, ds *types.DataSourceConfig, ids []string,
) ([]types.FetchedItem, error) {
	if ds == nil {
		return nil, datasource.ErrInvalidConfig
	}
	configCopy := *ds
	configCopy.ResourceIDs = ids
	h := &collector{}
	if _, err := c.runSync(ctx, &configCopy, nil, h, true); err != nil {
		return nil, err
	}
	return h.items, nil
}

// FetchIncremental collects changed and deleted pages using the prior cursor.
func (c *Connector) FetchIncremental(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor,
) ([]types.FetchedItem, *types.SyncCursor, error) {
	h := &collector{}
	next, err := c.FetchStream(ctx, ds, old, h)
	return h.items, next, err
}

// FetchStream walks the incremental window and checkpoints resumable progress.
func (c *Connector) FetchStream(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor, h datasource.StreamHandler,
) (*types.SyncCursor, error) {
	return c.runSync(ctx, ds, old, h, false)
}

// FetchFullStream re-fetches every page while retaining the prior cursor as the
// deletion baseline.
func (c *Connector) FetchFullStream(
	ctx context.Context, ds *types.DataSourceConfig, old *types.SyncCursor, h datasource.StreamHandler,
) (*types.SyncCursor, error) {
	return c.runSync(ctx, ds, old, h, true)
}
