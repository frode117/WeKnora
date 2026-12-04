// Package km holds the department KM extensions of this fork. Everything here
// is additive: upstream files only reference this package from a single line in
// the container and one in knowledge creation (see docs/ext/upstream-touchpoints.md).
package km

import (
	"errors"
	"fmt"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/ext/km/connector/docmost"
)

func init() {
	// The metadata registry is a package-level map; adding entries here keeps
	// internal/datasource/connector.go identical to upstream.
	datasource.ConnectorMetadataRegistry[docmost.ConnectorType] = datasource.ConnectorMetadata{
		Type:         docmost.ConnectorType,
		Name:         "Docmost",
		Description:  "Sync wiki spaces and pages from a Docmost workspace as Markdown",
		Priority:     15,
		AuthType:     "password",
		Capabilities: []string{"incremental", "deletion_sync"},
	}
}

// RegisterConnectors adds every KM connector to the registry.
func RegisterConnectors(registry *datasource.ConnectorRegistry) error {
	var errs error
	if err := registry.Register(docmost.NewConnector()); err != nil {
		errs = errors.Join(errs, fmt.Errorf("register docmost connector: %w", err))
	}
	return errs
}

// SourceIdentityDedupe reports whether knowledge from channel is deduplicated
// by its source identity rather than by content, like the upstream connectors
// listed in usesSourceIdentityDuplicateCheck.
func SourceIdentityDedupe(channel string) bool {
	return channel == docmost.Channel
}
