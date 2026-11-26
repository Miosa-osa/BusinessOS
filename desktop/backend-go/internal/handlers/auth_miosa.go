package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rhl/businessos-backend/internal/config"
	"github.com/rhl/businessos-backend/internal/security"
)

// Sign in with MIOSA (MIO-1105).
//
// MIOSA's install sign-in is a device-code flow: Business OS asks MIOSA for a code, the person
// approves it in their browser on miosa.ai and picks the workspace, and Business OS collects a
// short-lived, refreshing key bound to that person and that workspace. Business OS then signs
// the person in as the Business OS user with their MIOSA email (made on first sign-in) and keeps
// the key, encrypted, as their MIOSA connection: the organization and workspace they work in and
// the workspace's home Optimal Engine.
//
// The device code never leaves the backend: the browser holds a connect id that names it here.

const (
	miosaInstallName   = "Business OS"
	miosaPendingTTL    = 15 * time.Minute
	miosaDefaultAPIURL = "https://api.miosa.ai"
)

// miosaGrant is what MIOSA answers once the person approved the sign-in.
type miosaGrant struct {
	AccessToken      string          `json:"access_token"`
	ExpiresAt        *time.Time      `json:"expires_at"`
	RefreshToken     string          `json:"refresh_token"`
	RefreshExpiresAt *time.Time      `json:"refresh_expires_at"`
	Install          miosaRef        `json:"install"`
	Organization     miosaRef        `json:"organization"`
	Workspace        miosaRef        `json:"workspace"`
	User             miosaUser       `json:"user"`
	Engine           json.RawMessage `json:"engine"`
}

type miosaRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

type miosaUser struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

// miosaSignInStore is what the handler needs from the database, so it can be tested without one.
type miosaSignInStore interface {
	UpsertUser(ctx context.Context, email, name string) (userID string, err error)
	SaveConnection(ctx context.Context, userID string, grant miosaGrant) error
	CreateSession(ctx context.Context, userID string) (token string, err error)
	Connection(ctx context.Context, userID string) (map[string]any, error)
}

type miosaPending struct {
	deviceCode string
	interval   time.Duration
	expiresAt  time.Time
	lastPoll   time.Time
}

// MIOSAAuthHandler serves /api/auth/miosa.
type MIOSAAuthHandler struct {
	apiURL  string
	version string
	client  *http.Client
	store   miosaSignInStore

	mu      sync.Mutex
	pending map[string]*miosaPending
}

// NewMIOSAAuthHandler builds the handler against MIOSA's API (MIOSA_API_URL, else api.miosa.ai).
func NewMIOSAAuthHandler(pool *pgxpool.Pool, cfg *config.Config) *MIOSAAuthHandler {
	apiURL := strings.TrimRight(cfg.MIOSAAPIUrl, "/")
	if apiURL == "" {
		apiURL = miosaDefaultAPIURL
	}
	return newMIOSAAuthHandler(apiURL, &http.Client{Timeout: 15 * time.Second}, &pgMIOSAStore{pool: pool})
}

func newMIOSAAuthHandler(apiURL string, client *http.Client, store miosaSignInStore) *MIOSAAuthHandler {
	return &MIOSAAuthHandler{
		apiURL:  apiURL,
		version: "businessos",
		client:  client,
		store:   store,
		pending: map[string]*miosaPending{},
	}
}

// Start begins a sign-in: POST /api/auth/miosa/start.
func (h *MIOSAAuthHandler) Start(c *gin.Context) {
	var started struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	body := map[string]string{"name": miosaInstallName, "os": runtime.GOOS, "version": h.version}
	status, err := h.post(c.Request.Context(), "/api/v1/auth/installs/start", body, &started)
	if err != nil || status != http.StatusOK || started.DeviceCode == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "miosa_unavailable"})
		return
	}

	// MIOSA says how often it may be asked (`interval`); a negative value is read as one second.
	interval := time.Duration(started.Interval) * time.Second
	if interval < 0 {
		interval = time.Second
	}
	ttl := time.Duration(started.ExpiresIn) * time.Second
	if ttl <= 0 || ttl > miosaPendingTTL {
		ttl = miosaPendingTTL
	}
	connectID := randomHex(16)

	h.mu.Lock()
	h.sweep(time.Now())
	h.pending[connectID] = &miosaPending{
		deviceCode: started.DeviceCode,
		interval:   interval,
		expiresAt:  time.Now().Add(ttl),
	}
	h.mu.Unlock()

	c.JSON(http.StatusOK, gin.H{
		"connect_id":                connectID,
		"user_code":                 started.UserCode,
		"verification_uri":          started.VerificationURI,
		"verification_uri_complete": started.VerificationURIComplete,
		"expires_in":                int(ttl.Seconds()),
		"interval":                  int(interval.Seconds()),
	})
}

// Poll asks MIOSA whether the person approved: POST /api/auth/miosa/poll {connect_id}.
// 202 while they have not; 200 with the session cookie set once they have.
func (h *MIOSAAuthHandler) Poll(c *gin.Context) {
	var req struct {
		ConnectID string `json:"connect_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.ConnectID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "connect_id is required"})
		return
	}

	now := time.Now()
	h.mu.Lock()
	pending, ok := h.pending[req.ConnectID]
	if ok && now.After(pending.expiresAt) {
		delete(h.pending, req.ConnectID)
		ok = false
	}
	if ok && now.Sub(pending.lastPoll) < pending.interval {
		h.mu.Unlock()
		c.JSON(http.StatusAccepted, gin.H{"status": "pending"})
		return
	}
	if ok {
		pending.lastPoll = now
	}
	h.mu.Unlock()
	if !ok {
		c.JSON(http.StatusGone, gin.H{"error": "expired"})
		return
	}

	var grant miosaGrant
	status, err := h.post(c.Request.Context(), "/api/v1/auth/installs/token",
		map[string]string{"device_code": pending.deviceCode}, &grant)
	switch {
	case err != nil:
		c.JSON(http.StatusBadGateway, gin.H{"error": "miosa_unavailable"})
		return
	case status == http.StatusPreconditionRequired || status == http.StatusTooManyRequests:
		c.JSON(http.StatusAccepted, gin.H{"status": "pending"})
		return
	case status == http.StatusForbidden:
		h.forget(req.ConnectID)
		c.JSON(http.StatusForbidden, gin.H{"error": "access_denied"})
		return
	case status != http.StatusOK:
		h.forget(req.ConnectID)
		c.JSON(http.StatusGone, gin.H{"error": "expired"})
		return
	}
	h.forget(req.ConnectID)

	if grant.User.Email == "" || grant.AccessToken == "" || grant.RefreshToken == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "miosa_grant_incomplete"})
		return
	}

	ctx := c.Request.Context()
	userID, err := h.store.UpsertUser(ctx, strings.ToLower(strings.TrimSpace(grant.User.Email)), grant.User.Name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "user_not_saved"})
		return
	}
	if err := h.store.SaveConnection(ctx, userID, grant); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "connection_not_saved"})
		return
	}
	token, err := h.store.CreateSession(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "session_not_created"})
		return
	}
	if _, err := setSessionCookie(c, token); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "session_not_created"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":       "signed_in",
		"user":         gin.H{"id": userID, "email": grant.User.Email, "name": grant.User.Name},
		"organization": grant.Organization,
		"workspace":    grant.Workspace,
		"engine":       grant.Engine,
	})
}

// Connection is the signed-in person's MIOSA organization and workspace:
// GET /api/auth/miosa/connection (authenticated).
func (h *MIOSAAuthHandler) Connection(c *gin.Context) {
	userID := c.GetString("user_id")
	if userID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	conn, err := h.store.Connection(c.Request.Context(), userID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_connected"})
		return
	}
	c.JSON(http.StatusOK, conn)
}

func (h *MIOSAAuthHandler) forget(connectID string) {
	h.mu.Lock()
	delete(h.pending, connectID)
	h.mu.Unlock()
}

// sweep drops expired sign-ins; called with the lock held.
func (h *MIOSAAuthHandler) sweep(now time.Time) {
	for id, p := range h.pending {
		if now.After(p.expiresAt) {
			delete(h.pending, id)
		}
	}
}

func (h *MIOSAAuthHandler) post(ctx context.Context, path string, body, out any) (int, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.apiURL+path, bytes.NewReader(encoded))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.Unmarshal(payload, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// pgMIOSAStore keeps users, sessions and MIOSA connections in Postgres.
type pgMIOSAStore struct {
	pool *pgxpool.Pool
}

func (s *pgMIOSAStore) UpsertUser(ctx context.Context, email, name string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `SELECT id FROM "user" WHERE lower(email) = $1`, email).Scan(&id)
	if err == nil {
		if name != "" {
			_, err = s.pool.Exec(ctx, `UPDATE "user" SET name = $1, "updatedAt" = NOW() WHERE id = $2`, name, id)
		}
		return id, err
	}
	id = generateUserID()
	if name == "" {
		name = email
	}
	// MIOSA verified the address when the person signed up there.
	_, err = s.pool.Exec(ctx, `
		INSERT INTO "user" (id, name, email, "emailVerified", "createdAt", "updatedAt")
		VALUES ($1, $2, $3, TRUE, NOW(), NOW())`, id, name, email)
	return id, err
}

func (s *pgMIOSAStore) SaveConnection(ctx context.Context, userID string, g miosaGrant) error {
	access, err := security.EncryptToken(g.AccessToken)
	if err != nil {
		return err
	}
	refresh, err := security.EncryptToken(g.RefreshToken)
	if err != nil {
		return err
	}
	engine := []byte(g.Engine)
	if len(engine) == 0 || string(engine) == "null" {
		engine = nil
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO miosa_connections (id, user_id, miosa_user_id, install_id, organization_id,
		    organization_name, organization_slug, workspace_id, workspace_name, workspace_slug,
		    engine, access_token_enc, access_expires_at, refresh_token_enc, refresh_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (user_id, workspace_id) DO UPDATE SET
		    miosa_user_id = EXCLUDED.miosa_user_id, install_id = EXCLUDED.install_id,
		    organization_name = EXCLUDED.organization_name, organization_slug = EXCLUDED.organization_slug,
		    workspace_name = EXCLUDED.workspace_name, workspace_slug = EXCLUDED.workspace_slug,
		    engine = EXCLUDED.engine, access_token_enc = EXCLUDED.access_token_enc,
		    access_expires_at = EXCLUDED.access_expires_at, refresh_token_enc = EXCLUDED.refresh_token_enc,
		    refresh_expires_at = EXCLUDED.refresh_expires_at, updated_at = NOW()`,
		"mc_"+randomHex(12), userID, g.User.ID, g.Install.ID, g.Organization.ID,
		g.Organization.Name, g.Organization.Slug, g.Workspace.ID, g.Workspace.Name, g.Workspace.Slug,
		engine, access, g.ExpiresAt, refresh, g.RefreshExpiresAt)
	return err
}

func (s *pgMIOSAStore) CreateSession(ctx context.Context, userID string) (string, error) {
	token := generateSessionToken()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO session (id, "userId", token, "expiresAt", "createdAt", "updatedAt")
		VALUES ($1, $2, $3, $4, NOW(), NOW())`,
		generateSessionID(), userID, token, time.Now().Add(7*24*time.Hour))
	return token, err
}

func (s *pgMIOSAStore) Connection(ctx context.Context, userID string) (map[string]any, error) {
	var orgID, wsID string
	var orgName, orgSlug, wsName, wsSlug *string
	var engine []byte
	err := s.pool.QueryRow(ctx, `
		SELECT organization_id, organization_name, organization_slug, workspace_id, workspace_name,
		       workspace_slug, engine
		FROM miosa_connections WHERE user_id = $1 ORDER BY updated_at DESC LIMIT 1`, userID).
		Scan(&orgID, &orgName, &orgSlug, &wsID, &wsName, &wsSlug, &engine)
	if err != nil {
		return nil, errors.New("not connected")
	}
	return map[string]any{
		"organization": map[string]any{"id": orgID, "name": orgName, "slug": orgSlug},
		"workspace":    map[string]any{"id": wsID, "name": wsName, "slug": wsSlug},
		"engine":       json.RawMessage(nonNullJSON(engine)),
	}, nil
}

func nonNullJSON(b []byte) []byte {
	if len(b) == 0 {
		return []byte("null")
	}
	return b
}
