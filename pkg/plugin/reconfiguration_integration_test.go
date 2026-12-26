package plugin

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
)

// TestIntegrationDatasourceReconfiguration requires two disposable Firebird
// databases with a CACHE_MARKER table containing a single LABEL VARCHAR row:
// "database-a" in the first and "database-b" in the second.
// The supplied user needs only SELECT permission on CACHE_MARKER.
func TestIntegrationDatasourceReconfiguration(t *testing.T) {
	host, dbA, dbB, user := os.Getenv("FB_RECONFIG_HOST"), os.Getenv("FB_RECONFIG_DB_A"), os.Getenv("FB_RECONFIG_DB_B"), os.Getenv("FB_RECONFIG_USER")
	if host == "" || dbA == "" || dbB == "" || user == "" {
		t.Skip("set FB_RECONFIG_HOST/DB_A/DB_B/USER/PASSWORD for disposable database fixtures")
	}
	port := 3050
	if raw := os.Getenv("FB_RECONFIG_PORT"); raw != "" {
		var err error
		port, err = strconv.Atoi(raw)
		if err != nil {
			t.Fatal("invalid fixture port")
		}
	}
	ds := NewFirebirdDatasource()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	settings := DatasourceSettings{Host: host, Port: port, User: user, Charset: "UTF8", MaxOpenConns: 1, MaxIdleConns: 1}
	start := time.Now()
	pluginContext := func(database string, updated time.Time) backend.PluginContext {
		settings.Database = database
		raw, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		return backend.PluginContext{OrgID: 1, DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{
			UID: "synthetic-cache-test", JSONData: raw,
			DecryptedSecureJSONData: map[string]string{"password": os.Getenv("FB_RECONFIG_PASSWORD")},
			Updated:                 updated,
		}}
	}
	query := func(pc backend.PluginContext) (string, int64) {
		t.Helper()
		resp, err := ds.QueryData(ctx, &backend.QueryDataRequest{PluginContext: pc, Queries: []backend.DataQuery{{
			RefID: "A", JSON: json.RawMessage(`{"rawSql":"SELECT LABEL, CURRENT_CONNECTION AS CONNECTION_ID FROM CACHE_MARKER","format":"table"}`),
		}}})
		if err != nil {
			t.Fatal(err)
		}
		a := resp.Responses["A"]
		if a.Error != nil || len(a.Frames) != 1 || len(a.Frames[0].Fields) != 2 || a.Frames[0].Rows() != 1 {
			t.Fatalf("unexpected query response: %v", a.Error)
		}
		label, ok := a.Frames[0].Fields[0].At(0).(*string)
		if !ok || label == nil {
			t.Fatalf("expected non-null marker string, got %T", a.Frames[0].Fields[0].At(0))
		}
		id, ok := a.Frames[0].Fields[1].At(0).(*int64)
		if !ok || id == nil {
			t.Fatalf("expected non-null connection ID, got %T", a.Frames[0].Fields[1].At(0))
		}
		return *label, *id
	}
	health := func(pc backend.PluginContext) *backend.CheckHealthResult {
		t.Helper()
		res, err := ds.CheckHealth(ctx, &backend.CheckHealthRequest{PluginContext: pc})
		if err != nil || res == nil {
			t.Fatalf("health handler: %v", err)
		}
		return res
	}

	a := pluginContext(dbA, start)
	if health(a).Status != backend.HealthStatusOk {
		t.Fatal("initial database failed health check")
	}
	label, first := query(a)
	if label != "database-a" {
		t.Fatalf("initial query returned %q", label)
	}
	if label, again := query(a); label != "database-a" || again != first {
		t.Fatalf("unchanged settings did not reuse first connection: %q", label)
	}

	b := pluginContext(dbB, start.Add(time.Second))
	if health(b).Status != backend.HealthStatusOk {
		t.Fatal("second database failed health check")
	}
	label, second := query(b)
	if label != "database-b" {
		t.Fatalf("query after Save and Test reached %q, want database-b", label)
	}
	if label, again := query(b); label != "database-b" || again != second {
		t.Fatalf("unchanged settings did not reuse second connection: %q", label)
	}

	bad := pluginContext(dbB+"-nonexistent", start.Add(2*time.Second))
	if health(bad).Status != backend.HealthStatusError {
		t.Fatal("bad database unexpectedly passed health check")
	}
	if _, err := ds.QueryData(ctx, &backend.QueryDataRequest{PluginContext: bad}); err == nil {
		t.Fatal("bad database unexpectedly returned a cached pool")
	}
	if label, again := query(b); label != "database-b" || again != second {
		t.Fatalf("failed reconfiguration replaced valid pool: %q", label)
	}
}
