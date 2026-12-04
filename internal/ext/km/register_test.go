package km

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/ext/km/connector/docmost"
)

func TestRegisterConnectorsIncludesDocmost(t *testing.T) {
	registry := datasource.NewConnectorRegistry()
	if err := RegisterConnectors(registry); err != nil {
		t.Fatal(err)
	}
	c, err := registry.Get(docmost.ConnectorType)
	if err != nil {
		t.Fatalf("Docmost connector is not registered: %v", err)
	}
	if c.Type() != docmost.ConnectorType {
		t.Fatalf("Type() = %q", c.Type())
	}
	if _, ok := c.(datasource.FullStreamingConnector); !ok {
		t.Fatal("Docmost must support streaming full sync with deletion reconciliation")
	}
	if _, ok := c.(datasource.ItemFailureIsolatingConnector); !ok {
		t.Fatal("Docmost must isolate per-page ingest failures")
	}
	if _, ok := datasource.ConnectorMetadataRegistry[docmost.ConnectorType]; !ok {
		t.Fatal("Docmost metadata is not registered")
	}
	if !SourceIdentityDedupe(docmost.Channel) || SourceIdentityDedupe("web") {
		t.Fatal("source identity dedupe must apply to Docmost only")
	}
}
