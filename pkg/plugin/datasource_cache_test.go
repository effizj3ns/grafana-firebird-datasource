package plugin

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
)

type cacheTestGate struct {
	started chan struct{}
	resume  chan struct{}
}

func newCacheTestGate() *cacheTestGate {
	return &cacheTestGate{started: make(chan struct{}, 1), resume: make(chan struct{})}
}

func (g *cacheTestGate) wait(ctx context.Context) error {
	select {
	case g.started <- struct{}{}:
	default:
	}
	select {
	case <-g.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *cacheTestGate) await(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-g.started:
	case <-ctx.Done():
		t.Fatal("fixture gate was never reached")
	}
}

type cacheTestBehavior struct {
	queryGate *cacheTestGate
	pingGate  *cacheTestGate
	openGate  *cacheTestGate
	failPing  bool
}

type cacheTestPool struct {
	name     string
	behavior cacheTestBehavior
	db       *sql.DB
	closed   atomic.Int32
	pings    atomic.Int32
	queries  atomic.Int32
}

type cacheTestConnector struct{ pool *cacheTestPool }

func (c cacheTestConnector) Connect(context.Context) (driver.Conn, error) {
	return &cacheTestConn{pool: c.pool}, nil
}
func (c cacheTestConnector) Driver() driver.Driver { return c }
func (c cacheTestConnector) Open(string) (driver.Conn, error) {
	return c.Connect(context.Background())
}

type cacheTestConn struct{ pool *cacheTestPool }

func (c *cacheTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (c *cacheTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}
func (c *cacheTestConn) Close() error {
	c.pool.closed.Add(1)
	return nil
}
func (c *cacheTestConn) Ping(ctx context.Context) error {
	p := c.pool
	if p.behavior.failPing {
		return errors.New("synthetic ping failure")
	}
	if p.pings.Add(1) == 2 && p.behavior.pingGate != nil {
		return p.behavior.pingGate.wait(ctx)
	}
	return nil
}
func (c *cacheTestConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	p := c.pool
	if strings.Contains(query, "ENGINE_VERSION") {
		return &cacheTestRows{value: "test-version"}, nil
	}
	if p.queries.Add(1) == 1 && p.behavior.queryGate != nil {
		if err := p.behavior.queryGate.wait(ctx); err != nil {
			return nil, err
		}
	}
	return &cacheTestRows{value: p.name}, nil
}

type cacheTestRows struct {
	value string
	done  bool
}

func (r *cacheTestRows) Columns() []string                     { return []string{"LABEL"} }
func (r *cacheTestRows) ColumnTypeDatabaseTypeName(int) string { return "VARCHAR" }
func (r *cacheTestRows) Close() error                          { return nil }
func (r *cacheTestRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	dest[0], r.done = r.value, true
	return nil
}

type cacheTestFactory struct {
	mu       sync.Mutex
	behavior map[string]cacheTestBehavior
	pools    map[string][]*cacheTestPool
}

func newCacheTestDatasource(t *testing.T, behavior map[string]cacheTestBehavior) (*FirebirdDatasource, *cacheTestFactory, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	f := &cacheTestFactory{behavior: behavior, pools: make(map[string][]*cacheTestPool)}
	ds := NewFirebirdDatasource()
	ds.openInstance = f.open
	t.Cleanup(func() {
		cancel()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, pools := range f.pools {
			for _, p := range pools {
				_ = p.db.Close()
			}
		}
	})
	return ds, f, ctx
}

func (f *cacheTestFactory) open(ctx context.Context, s DatasourceSettings) (*datasourceInstance, error) {
	p := &cacheTestPool{name: s.Database, behavior: f.behavior[s.Database]}
	p.db = sql.OpenDB(cacheTestConnector{p})
	p.db.SetMaxOpenConns(1)
	p.db.SetMaxIdleConns(1)
	f.mu.Lock()
	f.pools[s.Database] = append(f.pools[s.Database], p)
	f.mu.Unlock()
	if p.behavior.openGate != nil {
		if err := p.behavior.openGate.wait(ctx); err != nil {
			_ = p.db.Close()
			return nil, err
		}
	}
	if err := p.db.PingContext(ctx); err != nil {
		_ = p.db.Close()
		return nil, err
	}
	return &datasourceInstance{settings: s, db: p.db}, nil
}

func (f *cacheTestFactory) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pools[name])
}

func (f *cacheTestFactory) pool(t *testing.T, name string) *cacheTestPool {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pools[name]) != 1 {
		t.Fatalf("expected exactly one pool for %s, got %d", name, len(f.pools[name]))
	}
	return f.pools[name][0]
}

func (p *cacheTestPool) awaitClosed(t *testing.T, ctx context.Context) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for p.closed.Load() == 0 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("retired connection was never closed")
		}
	}
	if got := p.closed.Load(); got != 1 {
		t.Fatalf("connection closed %d times", got)
	}
}

func cacheTestContext(name string, org int64) backend.PluginContext {
	raw, err := json.Marshal(DatasourceSettings{Host: "fixture.invalid", Database: name})
	if err != nil {
		panic(err)
	}
	return backend.PluginContext{OrgID: org, DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{UID: "test-ds", JSONData: raw}}
}

func cacheTestQuery(ctx context.Context, ds *FirebirdDatasource, pc backend.PluginContext, refs ...string) ([]string, error) {
	req := &backend.QueryDataRequest{PluginContext: pc}
	for _, ref := range refs {
		req.Queries = append(req.Queries, backend.DataQuery{RefID: ref, JSON: json.RawMessage(`{"rawSql":"SELECT LABEL FROM CACHE_MARKER"}`)})
	}
	resp, err := ds.QueryData(ctx, req)
	if err != nil {
		return nil, err
	}
	var labels []string
	for _, ref := range refs {
		r := resp.Responses[ref]
		if r.Error != nil || len(r.Frames) != 1 || len(r.Frames[0].Fields) != 1 || r.Frames[0].Rows() != 1 {
			return nil, fmt.Errorf("query %s: %v", ref, r.Error)
		}
		label, ok := r.Frames[0].Fields[0].At(0).(*string)
		if !ok || label == nil {
			return nil, errors.New("expected marker string")
		}
		labels = append(labels, *label)
	}
	return labels, nil
}

func cacheTestRequireQuery(t *testing.T, ctx context.Context, ds *FirebirdDatasource, pc backend.PluginContext, want string) {
	t.Helper()
	labels, err := cacheTestQuery(ctx, ds, pc, "A")
	if err != nil || len(labels) != 1 || labels[0] != want {
		t.Fatalf("query reached %v, want %q (error %v)", labels, want, err)
	}
}

func cacheTestHealth(ctx context.Context, ds *FirebirdDatasource, pc backend.PluginContext) error {
	res, err := ds.CheckHealth(ctx, &backend.CheckHealthRequest{PluginContext: pc})
	if err != nil {
		return err
	}
	if res == nil || res.Status != backend.HealthStatusOk {
		return errors.New("config health failed")
	}
	return nil
}

func TestCacheSwitchAndReuse(t *testing.T) {
	ds, f, ctx := newCacheTestDatasource(t, nil)
	a, b := cacheTestContext("a", 1), cacheTestContext("b", 1)
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	old := f.pool(t, "a")
	if err := cacheTestHealth(ctx, ds, b); err != nil {
		t.Fatal(err)
	}
	cacheTestRequireQuery(t, ctx, ds, b, "b")
	cacheTestRequireQuery(t, ctx, ds, b, "b")
	f.pool(t, "b")
	old.awaitClosed(t, ctx)
}

func TestCacheFailedReplacementPreservesPreviousPool(t *testing.T) {
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"bad": {failPing: true}})
	a, bad := cacheTestContext("a", 1), cacheTestContext("bad", 1)
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	old := f.pool(t, "a")
	if err := cacheTestHealth(ctx, ds, bad); err == nil {
		t.Fatal("failed config reported healthy")
	}
	if _, err := cacheTestQuery(ctx, ds, bad, "A"); err == nil {
		t.Fatal("failed config queried old database")
	}
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	if f.count("a") != 1 || old.closed.Load() != 0 {
		t.Fatal("failed replacement retired the previous pool")
	}
}

func TestCacheColdFailureDoesNotLeaveSlot(t *testing.T) {
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"bad": {failPing: true}})
	bad, a := cacheTestContext("bad", 1), cacheTestContext("a", 1)
	if err := cacheTestHealth(ctx, ds, bad); err == nil {
		t.Fatal("failed cold open reported healthy")
	}
	if _, ok := ds.instances.Load(instanceKey(bad)); ok {
		t.Fatal("failed cold open left a cache entry")
	}
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	f.pool(t, "a")
}

func TestCacheConcurrentSameConfigUsesOnePool(t *testing.T) {
	gate := newCacheTestGate()
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"a": {openGate: gate}})
	a := cacheTestContext("a", 1)
	const workers = 8
	start := make(chan struct{})
	results := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() { <-start; results <- cacheTestHealth(ctx, ds, a) }()
	}
	close(start)
	gate.await(t, ctx)
	close(gate.resume)
	for i := 0; i < workers; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	f.pool(t, "a")
}

func TestCacheReplacementKeepsWholeInflightQueryRequest(t *testing.T) {
	gate := newCacheTestGate()
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"a": {queryGate: gate}})
	a, b := cacheTestContext("a", 1), cacheTestContext("b", 1)
	if err := cacheTestHealth(ctx, ds, a); err != nil {
		t.Fatal(err)
	}
	old := f.pool(t, "a")
	done := make(chan error, 1)
	go func() {
		labels, err := cacheTestQuery(ctx, ds, a, "A", "B")
		if err == nil && strings.Join(labels, ",") != "a,a" {
			err = fmt.Errorf("old request reached %v", labels)
		}
		done <- err
	}()
	gate.await(t, ctx)
	if err := cacheTestHealth(ctx, ds, b); err != nil {
		t.Fatal(err)
	}
	cacheTestRequireQuery(t, ctx, ds, b, "b")
	if n := old.closed.Load(); n != 0 {
		t.Fatalf("closed old connection before request finished: %d", n)
	}
	close(gate.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	old.awaitClosed(t, ctx)
}

func TestCacheReplacementKeepsWholeInflightHealthRequest(t *testing.T) {
	gate := newCacheTestGate()
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"a": {pingGate: gate}})
	a, b := cacheTestContext("a", 1), cacheTestContext("b", 1)
	done := make(chan *backend.CheckHealthResult, 1)
	go func() {
		result, _ := ds.CheckHealth(ctx, &backend.CheckHealthRequest{PluginContext: a})
		done <- result
	}()
	gate.await(t, ctx)
	old := f.pool(t, "a")
	cacheTestRequireQuery(t, ctx, ds, b, "b")
	if old.closed.Load() != 0 {
		t.Fatal("old health connection closed before request finished")
	}
	close(gate.resume)
	result := <-done
	if result == nil || result.Status != backend.HealthStatusOk || !strings.Contains(result.Message, "test-version") {
		t.Fatalf("old health request did not finish its version query: %v", result)
	}
	old.awaitClosed(t, ctx)
}

func TestCacheSeparatesOrganizations(t *testing.T) {
	ds, f, ctx := newCacheTestDatasource(t, nil)
	a, b := cacheTestContext("a", 1), cacheTestContext("b", 2)
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	cacheTestRequireQuery(t, ctx, ds, b, "b")
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	f.pool(t, "a")
	f.pool(t, "b")
}

func TestCacheConcurrentColdDifferentConfigs(t *testing.T) {
	gate := newCacheTestGate()
	ds, _, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"a": {openGate: gate}})
	a, b := cacheTestContext("a", 1), cacheTestContext("b", 1)
	results := make(chan error, 2)
	go func() {
		labels, err := cacheTestQuery(ctx, ds, a, "A")
		if err == nil && strings.Join(labels, ",") != "a" {
			err = fmt.Errorf("cold A reached %v", labels)
		}
		results <- err
	}()
	gate.await(t, ctx)
	go func() {
		labels, err := cacheTestQuery(ctx, ds, b, "A")
		if err == nil && strings.Join(labels, ",") != "b" {
			err = fmt.Errorf("cold B reached %v", labels)
		}
		results <- err
	}()
	close(gate.resume)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func TestCacheWaiterAfterFailedColdOpen(t *testing.T) {
	gate := newCacheTestGate()
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{"bad": {openGate: gate, failPing: true}})
	bad, a := cacheTestContext("bad", 1), cacheTestContext("a", 1)
	failed := make(chan error, 1)
	go func() { failed <- cacheTestHealth(ctx, ds, bad) }()
	gate.await(t, ctx)
	opened := make(chan error, 1)
	go func() { opened <- cacheTestHealth(ctx, ds, a) }()
	close(gate.resume)
	if err := <-failed; err == nil {
		t.Fatal("failed cold open reported healthy")
	}
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	cacheTestRequireQuery(t, ctx, ds, a, "a")
	f.pool(t, "a")
}

func TestCacheOldHandlerFinishesWhileReplacementOpens(t *testing.T) {
	queryGate, openGate := newCacheTestGate(), newCacheTestGate()
	ds, f, ctx := newCacheTestDatasource(t, map[string]cacheTestBehavior{
		"a": {queryGate: queryGate}, "b": {openGate: openGate},
	})
	a, b := cacheTestContext("a", 1), cacheTestContext("b", 1)
	if err := cacheTestHealth(ctx, ds, a); err != nil {
		t.Fatal(err)
	}
	old := f.pool(t, "a")
	oldDone := make(chan error, 1)
	go func() {
		labels, err := cacheTestQuery(ctx, ds, a, "A")
		if err == nil && strings.Join(labels, ",") != "a" {
			err = fmt.Errorf("old request reached %v", labels)
		}
		oldDone <- err
	}()
	queryGate.await(t, ctx)
	newDone := make(chan error, 1)
	go func() { newDone <- cacheTestHealth(ctx, ds, b) }()
	openGate.await(t, ctx)
	close(queryGate.resume)
	select {
	case err := <-oldDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old handler waited for the pending replacement to open")
	}
	if old.closed.Load() != 0 {
		t.Fatal("previous cache entry closed before replacement succeeded")
	}
	close(openGate.resume)
	if err := <-newDone; err != nil {
		t.Fatal(err)
	}
	old.awaitClosed(t, ctx)
	cacheTestRequireQuery(t, ctx, ds, b, "b")
}
