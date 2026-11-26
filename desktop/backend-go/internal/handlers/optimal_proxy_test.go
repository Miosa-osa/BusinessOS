package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
)

func newProxyTestRouter(t *testing.T, upstream string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	proxy, err := NewOptimalProxy(upstream, nil)
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}

	router := gin.New()
	api := router.Group("/api/v1")
	RegisterOptimalProxyRoutes(api, proxy)
	return router
}

func TestUpstreamOptimalPath(t *testing.T) {
	cases := map[string]string{
		"/api/v1/optimal/search": "/api/search",
		"/api/optimal/graph":     "/api/graph",
		"/api/v1/optimal":        "/api",
		"/api/v1/health":         "/api/v1/health",
	}

	for input, want := range cases {
		if got := upstreamOptimalPath(input); got != want {
			t.Errorf("upstreamOptimalPath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestOptimalProxyDeniesOperatorRoutes(t *testing.T) {
	var hits int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	router := newProxyTestRouter(t, upstream.URL)

	denied := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/optimal/auth/keys"},
		{http.MethodPost, "/api/v1/optimal/auth/keys"},
		{http.MethodPost, "/api/v1/optimal/backup"},
		{http.MethodPost, "/api/v1/optimal/backup/offsite/restore"},
		{http.MethodPost, "/api/v1/optimal/authority/grants"},
		{http.MethodGet, "/api/v1/optimal/authority/effective"},
		{http.MethodPost, "/api/v1/optimal/data/collections"},
		{http.MethodPost, "/api/v1/optimal/data/migrations"},
		{http.MethodPost, "/api/v1/optimal/maintenance/corpus-organization"},
		{http.MethodPost, "/api/v1/optimal/workspaces/abc/bundle"},
		{http.MethodPost, "/api/v1/optimal/workspaces/abc/finalize-move"},
		{http.MethodPost, "/api/v1/optimal/init"},
		{http.MethodPost, "/api/v1/optimal/analyses/run"},
		{http.MethodGet, "/api/v1/optimal/jobs"},
		{http.MethodPost, "/api/v1/optimal/sync/peers"},
	}

	for _, tc := range denied {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		router.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403 (body %s)", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("denied routes reached the engine %d times, want 0", got)
	}
}

func TestOptimalProxyAllowsPublicRoutes(t *testing.T) {
	var gotPath, gotMethod string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer upstream.Close()

	router := newProxyTestRouter(t, upstream.URL)

	cases := []struct {
		method     string
		path       string
		wantPath   string
		wantMethod string
	}{
		{http.MethodGet, "/api/v1/optimal/search?q=reza", "/api/search", http.MethodGet},
		{http.MethodPost, "/api/v1/optimal/search", "/api/search", http.MethodGet},
		{http.MethodGet, "/api/v1/optimal/memory", "/api/memory", http.MethodGet},
		{http.MethodGet, "/api/v1/optimal/recall/who?topic=x", "/api/recall/who", http.MethodGet},
		{http.MethodGet, "/api/v1/optimal/wiki", "/api/wiki", http.MethodGet},
		{http.MethodGet, "/api/v1/optimal/workspaces", "/api/workspaces", http.MethodGet},
	}

	for _, tc := range cases {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		router.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("%s %s = %d, want 200 (body %s)", tc.method, tc.path, w.Code, w.Body.String())
			continue
		}
		if gotPath != tc.wantPath || gotMethod != tc.wantMethod {
			t.Errorf("%s %s reached %s %s, want %s %s", tc.method, tc.path, gotMethod, gotPath, tc.wantMethod, tc.wantPath)
		}
	}
}

func TestOptimalProxyRefusesAdminKey(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/whoami" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"scopes":["*"],"workspace_scope":["*"]}`))
	}))
	defer engine.Close()

	proxy, err := NewOptimalProxy(engine.URL, nil)
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}

	target := &proxyTarget{url: mustParseURL(t, engine.URL), apiKey: "oe_admin_secret"}
	if proxy.keyMayUseProxy(context.Background(), target) {
		t.Fatal("an admin key must not be used for the workspace proxy")
	}
}

func TestOptimalProxyAllowsWorkspaceKey(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"scopes":["read","write"],"workspace_scope":["ws-1"]}`))
	}))
	defer engine.Close()

	proxy, err := NewOptimalProxy(engine.URL, nil)
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}

	target := &proxyTarget{url: mustParseURL(t, engine.URL), apiKey: "oe_read_write"}
	if !proxy.keyMayUseProxy(context.Background(), target) {
		t.Fatal("a workspace-scoped read/write key must be allowed")
	}
}

func TestOptimalProxyAllowsWhenEngineCannotIntrospect(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer engine.Close()

	proxy, err := NewOptimalProxy(engine.URL, nil)
	if err != nil {
		t.Fatalf("new proxy: %v", err)
	}

	target := &proxyTarget{url: mustParseURL(t, engine.URL), apiKey: "oe_old_engine"}
	if !proxy.keyMayUseProxy(context.Background(), target) {
		t.Fatal("an Engine without /api/auth/whoami must not break the proxy")
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed
}
