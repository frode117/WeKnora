package docmost

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	cursorSchemaVersion = 1
	// maxCursorPages bounds one space's page records. A record is roughly
	// 110 bytes of JSON, so the cap keeps the cursor near 20 MB while still
	// covering very large wikis. Past the cap the space falls back to full
	// scans instead of growing the cursor without limit.
	maxCursorPages = 200000
)

// pageRecord is the minimum state needed to detect real changes and to name a
// page in a deletion: its fingerprint, its title and its parent.
type pageRecord struct {
	Hash   string `json:"h,omitempty"`
	Title  string `json:"t,omitempty"`
	Parent string `json:"p,omitempty"`
}

// spaceCursor keeps a per-space watermark plus the pages known at the last
// successful round. Pages are keyed by Docmost's stable page UUID.
type spaceCursor struct {
	Watermark     string                `json:"watermark,omitempty"`
	LastReconcile string                `json:"last_reconcile,omitempty"`
	Pages         map[string]pageRecord `json:"pages,omitempty"`
	TrashProbed   bool                  `json:"trash_probed,omitempty"`
	TrashCapable  bool                  `json:"trash_capable,omitempty"`
	Overflow      bool                  `json:"overflow,omitempty"`
}

type cursor struct {
	SchemaVersion int                     `json:"schema_version"`
	Scope         string                  `json:"scope"`
	Spaces        map[string]*spaceCursor `json:"spaces"`
}

func decodeCursor(old *types.SyncCursor) (cursor, error) {
	c := cursor{SchemaVersion: cursorSchemaVersion}
	if old != nil && len(old.ConnectorCursor) > 0 {
		c.SchemaVersion = 0
		raw, err := json.Marshal(old.ConnectorCursor)
		if err == nil {
			err = json.Unmarshal(raw, &c)
		}
		if err != nil || c.SchemaVersion != cursorSchemaVersion {
			return cursor{}, fmt.Errorf("%w: invalid or unsupported Docmost cursor", datasource.ErrInvalidConfig)
		}
	}
	if c.Spaces == nil {
		c.Spaces = make(map[string]*spaceCursor)
	}
	for spaceID, sc := range c.Spaces {
		if strings.TrimSpace(spaceID) == "" || sc == nil {
			return cursor{}, fmt.Errorf("%w: invalid Docmost cursor space", datasource.ErrInvalidConfig)
		}
		if sc.Pages == nil {
			sc.Pages = make(map[string]pageRecord)
		}
		for pageID := range sc.Pages {
			if strings.TrimSpace(pageID) == "" || strings.ContainsFunc(pageID, unicode.IsControl) {
				return cursor{}, fmt.Errorf("%w: invalid Docmost cursor page", datasource.ErrInvalidConfig)
			}
		}
	}
	return c, nil
}

func prepareCursor(old *types.SyncCursor, scope string) (cursor, error) {
	c, err := decodeCursor(old)
	if err != nil {
		return cursor{}, err
	}
	if c.Scope != "" && c.Scope != scope {
		return cursor{}, fmt.Errorf("%w: Docmost deployment or account changed; create a new data source",
			datasource.ErrInvalidConfig)
	}
	c.Scope = scope
	return c, nil
}

// A JSON round trip gives the service an independent, complete snapshot.
func (c cursor) toSyncCursor() *types.SyncCursor {
	raw, _ := json.Marshal(c)
	fields := map[string]any{}
	_ = json.Unmarshal(raw, &fields)
	return &types.SyncCursor{LastSyncTime: time.Now().UTC(), ConnectorCursor: fields}
}

func (c *cursor) space(spaceID string) *spaceCursor {
	if c.Spaces == nil {
		// decodeCursor always initializes the map; a cursor built in code (or in
		// a future caller) must not panic on the first space it touches.
		c.Spaces = make(map[string]*spaceCursor)
	}
	sc, ok := c.Spaces[spaceID]
	if !ok || sc == nil {
		sc = &spaceCursor{Pages: make(map[string]pageRecord)}
		c.Spaces[spaceID] = sc
	}
	if sc.Pages == nil {
		sc.Pages = make(map[string]pageRecord)
	}
	return sc
}

func (c *cursor) knownPages(spaceID string) map[string]pageRecord {
	sc, ok := c.Spaces[spaceID]
	if !ok || sc == nil {
		return nil
	}
	return maps.Clone(sc.Pages)
}

func (sc *spaceCursor) record(pageID string) (pageRecord, bool) {
	rec, ok := sc.Pages[pageID]
	return rec, ok
}

// remember stores the page state. It reports false when the space already holds
// the maximum number of records: the caller keeps syncing but marks the space as
// overflowed so the next round rebuilds from a full scan.
func (sc *spaceCursor) remember(pageID string, rec pageRecord) bool {
	if _, exists := sc.Pages[pageID]; !exists && len(sc.Pages) >= maxCursorPages {
		sc.Overflow = true
		return false
	}
	sc.Pages[pageID] = rec
	sc.Overflow = false
	return true
}

func (sc *spaceCursor) forget(pageID string) { delete(sc.Pages, pageID) }

// advance moves the watermark forward only. Docmost timestamps are the single
// clock source: using the local clock could skip pages written by a server with
// a slightly slower clock.
func (sc *spaceCursor) advance(at time.Time) {
	if at.IsZero() {
		return
	}
	if current := parseDocmostTime(sc.Watermark); !current.IsZero() && !at.After(current) {
		return
	}
	sc.Watermark = at.UTC().Format(time.RFC3339Nano)
}
