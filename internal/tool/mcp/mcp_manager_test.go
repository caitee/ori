package mcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type blockingFactory struct {
	started chan context.Context
	release chan struct{}
	opens   atomic.Int32
	closes  atomic.Int32
}

func newBlockingFactory() *blockingFactory {
	return &blockingFactory{started: make(chan context.Context, 16), release: make(chan struct{})}
}

func (f *blockingFactory) Connect(ctx context.Context, cfg MCPServerConfig) (MCPClientSession, error) {
	f.opens.Add(1)
	f.started <- ctx
	<-f.release // A transport can finish connecting after the caller cancels.
	factory := &fakeMCPClientFactory{tools: []MCPToolMeta{{Name: cfg.Name}}}
	return &countedSession{fakeMCPClientSession: fakeMCPClientSession{factory: factory}, closed: &f.closes}, nil
}

type countedSession struct {
	fakeMCPClientSession
	closed *atomic.Int32
}

func (s *countedSession) Close() error {
	s.closed.Add(1)
	return nil
}

func TestConcurrentFirstUseSharesOneConnection(t *testing.T) {
	f := newBlockingFactory()
	m := NewMCPManager(MCPManagerOptions{ClientFactory: f, Config: &MCPConfig{Servers: map[string]MCPServerConfig{"a": {Name: "a"}}}})
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := m.ReadResource(t.Context(), "a", "example"); err != nil {
				t.Error(err)
			}
		}()
	}
	<-f.started
	// A waiter can leave while the first caller is still dialing.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	waitErr := make(chan error, 1)
	go func() {
		_, err := m.ReadResource(ctx, "a", "example")
		waitErr <- err
	}()
	select {
	case err := <-waitErr:
		if err != context.DeadlineExceeded {
			t.Errorf("waiting caller: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("waiting caller did not honor its deadline")
	}
	close(f.release)
	workers.Wait()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if f.opens.Load() != 1 || f.closes.Load() != 1 {
		t.Fatalf("opened %d, closed %d", f.opens.Load(), f.closes.Load())
	}
}

func TestInvalidatedDialClosesLateSession(t *testing.T) {
	for _, action := range []string{"disable", "close"} {
		t.Run(action, func(t *testing.T) {
			f := newBlockingFactory()
			m := NewMCPManager(MCPManagerOptions{ClientFactory: f, Config: &MCPConfig{Servers: map[string]MCPServerConfig{"a": {Name: "a"}}}})
			connected := make(chan error, 1)
			go func() { connected <- m.ConnectServer(t.Context(), "a") }()
			dialCtx := <-f.started
			stopped := make(chan error, 1)
			go func() {
				if action == "disable" {
					stopped <- m.SetServerEnabled(t.Context(), "a", false)
				} else {
					stopped <- m.Close()
				}
			}()
			select {
			case <-dialCtx.Done():
			case <-time.After(time.Second):
				t.Error("connection was not cancelled")
			}
			close(f.release)
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}
			if err := <-connected; err == nil {
				t.Error("invalidated connection reported success")
			}
			if f.closes.Load() != 1 || m.Status()[0].Connected {
				t.Error("late session was not released")
			}
		})
	}
}

func TestConcurrentRefreshPublishesCompleteCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	initial := &MCPMetadataCache{Servers: map[string]MCPServerMetadata{}}
	if err := initial.Save(path); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	f := newBlockingFactory()
	m := NewMCPManager(MCPManagerOptions{ClientFactory: f, CachePath: path, Config: &MCPConfig{Servers: map[string]MCPServerConfig{"a": {Name: "a"}, "b": {Name: "b"}}}})
	errs := make(chan error, 2)
	for _, n := range []string{"a", "b"} {
		go func() { errs <- m.ConnectServer(t.Context(), n) }()
	}
	<-f.started
	<-f.started
	close(f.release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	got, err := LoadMCPMetadataCache(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		tools := got.Servers[name].Tools
		if len(tools) != 1 || tools[0].Name != name {
			t.Fatalf("missing catalog for %s: %+v", name, got)
		}
	}
	before, err := io.ReadAll(old)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, original) {
		t.Errorf("open reader observed an in-place cache update: %s", before)
	}
}

func TestConnectedSessionOutlivesOpeningRequest(t *testing.T) {
	f := newBlockingFactory()
	close(f.release)
	m := NewMCPManager(MCPManagerOptions{ClientFactory: f, Config: &MCPConfig{Servers: map[string]MCPServerConfig{"a": {Name: "a"}}}})
	ctx, cancel := context.WithCancel(t.Context())
	if err := m.ConnectServer(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	transportCtx := <-f.started
	cancel()
	if err := transportCtx.Err(); err != nil {
		t.Fatalf("opening request cancelled an established transport: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := transportCtx.Err(); err != context.Canceled {
		t.Fatalf("closed transport context: %v", err)
	}
}

func TestIndependentManagersMergeRefreshedCatalogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	factory := newBlockingFactory()
	errs := make(chan error, 2)
	for _, name := range []string{"first", "second"} {
		m := NewMCPManager(MCPManagerOptions{ClientFactory: factory, CachePath: path, Config: &MCPConfig{Servers: map[string]MCPServerConfig{name: {Name: name}}}})
		t.Cleanup(func() { m.Close() })
		go func() { errs <- m.ConnectServer(t.Context(), name) }()
	}
	<-factory.started
	<-factory.started
	close(factory.release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	cache, err := LoadMCPMetadataCache(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		tools := cache.Servers[name].Tools
		if len(tools) != 1 || tools[0].Name != name {
			t.Fatalf("lost %s catalog: %+v", name, cache)
		}
	}
}

func TestSharedCacheDiscoveryUsesActiveConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	servers := map[string]MCPServerConfig{"public": {Name: "public", Enabled: true}, "disabled": {Name: "disabled", EnabledSet: true}}
	cache := &MCPMetadataCache{Servers: map[string]MCPServerMetadata{}}
	for _, name := range []string{"public", "private", "disabled"} {
		cache.Servers[name] = MCPServerMetadata{ConfigHash: HashMCPServerConfig(servers[name]), Tools: []MCPToolMeta{{Name: name}}, Resources: []MCPResourceMeta{{Name: name}}, Prompts: []MCPPromptMeta{{Name: name}}}
	}
	if err := cache.Save(path); err != nil {
		t.Fatal(err)
	}
	disk, err := LoadMCPMetadataCache(path)
	if err != nil {
		t.Fatal(err)
	}
	m := NewMCPManager(MCPManagerOptions{Config: &MCPConfig{Servers: servers}, Cache: disk})
	defer m.Close()
	tools, err := m.SearchTools(t.Context(), "")
	if err != nil || len(tools) != 1 || tools[0].Name != "public" {
		t.Fatal(tools, err)
	}
	resources, err := m.ListResources(t.Context(), "")
	if err != nil || len(resources) != 1 || resources[0].Name != "public" {
		t.Fatal(resources, err)
	}
	prompts, err := m.ListPrompts(t.Context(), "")
	if err != nil || len(prompts) != 1 || prompts[0].Name != "public" {
		t.Fatal(prompts, err)
	}
	for _, name := range []string{"private", "disabled"} {
		if _, err := m.DescribeTool(t.Context(), name, name); err == nil {
			t.Fatalf("exposed %s tool schema", name)
		}
	}
}

type overlappingRefreshSession struct {
	fakeMCPClientSession
	started  chan struct{}
	release  chan struct{}
	listings atomic.Int32
}

func (s *overlappingRefreshSession) ListTools(ctx context.Context) ([]MCPToolMeta, error) {
	if s.listings.Add(1) == 1 {
		close(s.started)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []MCPToolMeta{{Name: "old"}}, nil
	}
	return []MCPToolMeta{{Name: "new"}}, nil
}

type refreshFactory struct{ session *overlappingRefreshSession }

func (f refreshFactory) Connect(context.Context, MCPServerConfig) (MCPClientSession, error) {
	return f.session, nil
}

func TestLaterMCPRefreshKeepsNewerCatalog(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "same manager"
		if separate {
			name = "shared disk"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cache.json")
			session := &overlappingRefreshSession{fakeMCPClientSession: fakeMCPClientSession{factory: &fakeMCPClientFactory{}}, started: make(chan struct{}), release: make(chan struct{})}
			newManager := func() *MCPManager {
				m := NewMCPManager(MCPManagerOptions{Config: &MCPConfig{Servers: map[string]MCPServerConfig{"example": {Name: "example"}}}, CachePath: path, ClientFactory: refreshFactory{session}})
				t.Cleanup(func() { m.Close() })
				return m
			}
			first := newManager()
			second := first
			if separate {
				second = newManager()
			}
			done := make(chan error, 1)
			go func() { done <- first.ConnectServer(t.Context(), "example") }()
			<-session.started
			err := second.ConnectServer(t.Context(), "example")
			close(session.release)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			tools, err := first.ListTools(t.Context(), "example")
			if err != nil || len(tools) != 1 || tools[0].Name != "new" {
				t.Fatal(tools, err)
			}
			disk, err := LoadMCPMetadataCache(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := disk.Servers["example"].Tools; len(got) != 1 || got[0].Name != "new" {
				t.Fatal(got)
			}
		})
	}
}

func TestStatusFiltersStaleMetadata(t *testing.T) {
	m := NewMCPManager(MCPManagerOptions{
		Config: &MCPConfig{Servers: map[string]MCPServerConfig{"a": {Name: "a"}}},
		Cache: &MCPMetadataCache{Servers: map[string]MCPServerMetadata{"a": {
			ConfigHash: "previous config", Tools: []MCPToolMeta{{Name: "removed"}}, Resources: []MCPResourceMeta{{Name: "old"}}, Prompts: []MCPPromptMeta{{Name: "old"}},
		}}},
	})
	defer m.Close()
	status := m.Status()[0]
	if status.Tools != 0 || status.Resources != 0 || status.Prompts != 0 {
		t.Fatal(status)
	}
}

type busySession struct {
	fakeMCPClientSession
	started, release, closed chan struct{}
}

func (s *busySession) wait(ctx context.Context) error {
	close(s.started)
	select {
	case <-s.closed:
		return errors.New("session closed during operation")
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *busySession) CallTool(ctx context.Context, _ string, _ map[string]any) (MCPCallResult, error) {
	return MCPCallResult{}, s.wait(ctx)
}
func (s *busySession) ListTools(ctx context.Context) ([]MCPToolMeta, error) {
	return nil, s.wait(ctx)
}
func (s *busySession) Close() error { close(s.closed); return nil }

type busySessionFactory struct{ active *busySession }

func (f busySessionFactory) Connect(_ context.Context, cfg MCPServerConfig) (MCPClientSession, error) {
	if cfg.Name == "a" {
		return f.active, nil
	}
	return &fakeMCPClientSession{factory: &fakeMCPClientFactory{}}, nil
}

func TestIdleTimeoutStartsAfterLastOperation(t *testing.T) {
	for _, operation := range []string{"tool", "refresh"} {
		t.Run(operation, func(t *testing.T) {
			now := time.Now()
			active := &busySession{fakeMCPClientSession: fakeMCPClientSession{factory: &fakeMCPClientFactory{}}, started: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
			m := NewMCPManager(MCPManagerOptions{
				Config: &MCPConfig{Settings: MCPSettings{IdleTimeout: time.Second}, Servers: map[string]MCPServerConfig{"a": {Name: "a"}, "b": {Name: "b"}}},
				Now:    func() time.Time { return now }, ClientFactory: busySessionFactory{active},
			})
			defer m.Close()
			done := make(chan error, 1)
			go func() {
				if operation == "refresh" {
					done <- m.ConnectServer(t.Context(), "a")
					return
				}
				_, err := m.CallTool(t.Context(), "a", "long", nil)
				done <- err
			}()
			<-active.started
			now = now.Add(2 * time.Second)
			if err := m.ConnectServer(t.Context(), "b"); err != nil {
				t.Fatal(err)
			}
			close(active.release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if err := m.ConnectServer(t.Context(), "b"); err != nil {
				t.Fatal(err)
			}
			if !m.Status()[0].Connected {
				t.Fatal("reclaimed immediately after completion")
			}
			now = now.Add(2 * time.Second)
			if err := m.ConnectServer(t.Context(), "b"); err != nil {
				t.Fatal(err)
			}
			if m.Status()[0].Connected {
				t.Fatal("idle session remained connected")
			}
		})
	}
}

func TestSSESurvivesHandshakeTimeoutAndReconnects(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddResource(&sdk.Resource{URI: "test://resource", Name: "resource"}, nil)
	handler := sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return server }, nil)
	connections := make(chan context.CancelFunc, 2)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			connections <- cancel
			r = r.WithContext(ctx)
		}
		handler.ServeHTTP(w, r)
	}))
	defer host.Close()
	m := NewMCPManager(MCPManagerOptions{Config: &MCPConfig{Servers: map[string]MCPServerConfig{"s": {
		Name: "s", URL: host.URL, Transport: "sse", Timeout: 1, Lifecycle: MCPLifecycleKeepAlive,
	}}}})
	defer m.Close()
	if err := m.ConnectServer(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	disconnect := <-connections
	time.Sleep(1200 * time.Millisecond)
	if err := m.ConnectServer(t.Context(), "s"); err != nil {
		t.Fatal("refresh on established connection:", err)
	}
	select {
	case <-connections:
		t.Fatal("unexpected reconnect")
	default:
	}
	disconnect()
	deadline := time.Now().Add(3 * time.Second)
	for m.Status()[0].Connected {
		if time.Now().After(deadline) {
			t.Fatal("closed transport remained connected")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := m.ConnectServer(t.Context(), "s"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connections:
	default:
		t.Fatal("missing new connection")
	}
}

func TestSSEHandshakeDeadline(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer host.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := (&sdkMCPClientFactory{}).Connect(ctx, MCPServerConfig{Transport: "sse", URL: host.URL, Timeout: 1})
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected handshake deadline, got %v (caller: %v)", err, ctx.Err())
	}
}
