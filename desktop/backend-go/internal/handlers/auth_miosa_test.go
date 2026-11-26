package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
)

// fakeMIOSAStore records what the handler saved, in memory.
type fakeMIOSAStore struct {
	mu          sync.Mutex
	users       map[string]string // email -> id
	connections map[string]miosaGrant
	sessions    int
}

func newFakeMIOSAStore() *fakeMIOSAStore {
	return &fakeMIOSAStore{users: map[string]string{}, connections: map[string]miosaGrant{}}
}

func (s *fakeMIOSAStore) UpsertUser(_ context.Context, email, _ string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.users[email]; ok {
		return id, nil
	}
	id := "user-" + email
	s.users[email] = id
	return id, nil
}

func (s *fakeMIOSAStore) SaveConnection(_ context.Context, userID string, g miosaGrant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connections[userID] = g
	return nil
}

func (s *fakeMIOSAStore) CreateSession(_ context.Context, _ string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
	return "session-token", nil
}

func (s *fakeMIOSAStore) Connection(_ context.Context, userID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.connections[userID]
	return map[string]any{"workspace": g.Workspace}, nil
}

// stubMIOSA answers the install sign-in: the token route says pending until approve() is called.
type stubMIOSA struct {
	server   *httptest.Server
	mu       sync.Mutex
	approved bool
	denied   bool
	started  map[string]string
}

func newStubMIOSA(t *testing.T) *stubMIOSA {
	t.Helper()
	s := &stubMIOSA{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/installs/start", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&s.started)
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"device_code":               "device-secret",
			"user_code":                 "ABCD-EFGH",
			"verification_uri":          "https://miosa.ai/connect",
			"verification_uri_complete": "https://miosa.ai/connect?code=ABCD-EFGH",
			"expires_in":                600,
			"interval":                  0,
		})
	})
	mux.HandleFunc("/api/v1/auth/installs/token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		approved, denied := s.approved, s.denied
		s.mu.Unlock()
		switch {
		case body["device_code"] != "device-secret":
			writeJSONResponse(w, http.StatusBadRequest, map[string]any{"error": "invalid_device_code"})
		case denied:
			writeJSONResponse(w, http.StatusForbidden, map[string]any{"error": "access_denied"})
		case !approved:
			writeJSONResponse(w, http.StatusPreconditionRequired, map[string]any{"error": "authorization_pending"})
		default:
			writeJSONResponse(w, http.StatusOK, map[string]any{
				"token_type":    "Bearer",
				"access_token":  "msk_access",
				"refresh_token": "mrt_refresh",
				"install":       map[string]any{"id": "install-1", "name": "Business OS"},
				"organization":  map[string]any{"id": "org-1", "slug": "osa", "name": "OSA"},
				"workspace":     map[string]any{"id": "ws-1", "slug": "agency-miosa", "name": "Agency MIOSA"},
				"user":          map[string]any{"id": "miosa-user-1", "email": "Robert@AgencyMiosa.com", "name": "Robert"},
				"engine":        map[string]any{"id": "engine-1"},
			})
		}
	})
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func writeJSONResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func miosaRouter(h *MIOSAAuthHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/start", h.Start)
	r.POST("/poll", h.Poll)
	return r
}

func doJSON(r http.Handler, path string, body any) *httptest.ResponseRecorder {
	encoded, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestMIOSASignInWaitsForApprovalThenSignsInWithTheMIOSAAccount(t *testing.T) {
	t.Setenv("SECRET_KEY", strings.Repeat("s", 48))
	miosa := newStubMIOSA(t)
	store := newFakeMIOSAStore()
	r := miosaRouter(newMIOSAAuthHandler(miosa.server.URL, miosa.server.Client(), store))

	start := doJSON(r, "/start", nil)
	if start.Code != http.StatusOK {
		t.Fatalf("start = %d %s", start.Code, start.Body)
	}
	var started map[string]any
	_ = json.Unmarshal(start.Body.Bytes(), &started)
	if strings.Contains(start.Body.String(), "device-secret") {
		t.Fatalf("the device code reached the browser: %s", start.Body)
	}
	if started["user_code"] != "ABCD-EFGH" || started["verification_uri_complete"] == nil {
		t.Fatalf("start answer = %v", started)
	}
	if miosa.started["name"] != miosaInstallName {
		t.Fatalf("install name sent to MIOSA = %v", miosa.started)
	}
	connectID := started["connect_id"].(string)

	if pending := doJSON(r, "/poll", map[string]string{"connect_id": connectID}); pending.Code != http.StatusAccepted {
		t.Fatalf("poll before approval = %d %s", pending.Code, pending.Body)
	}

	miosa.mu.Lock()
	miosa.approved = true
	miosa.mu.Unlock()

	done := doJSON(r, "/poll", map[string]string{"connect_id": connectID})
	if done.Code != http.StatusOK {
		t.Fatalf("poll after approval = %d %s", done.Code, done.Body)
	}
	var signedIn map[string]any
	_ = json.Unmarshal(done.Body.Bytes(), &signedIn)
	if signedIn["status"] != "signed_in" {
		t.Fatalf("poll answer = %v", signedIn)
	}
	if ws := signedIn["workspace"].(map[string]any); ws["slug"] != "agency-miosa" {
		t.Fatalf("workspace = %v", ws)
	}
	if _, ok := store.users["robert@agencymiosa.com"]; !ok {
		t.Fatalf("user not made from the MIOSA email (lowercased): %v", store.users)
	}
	if g := store.connections["user-robert@agencymiosa.com"]; g.RefreshToken != "mrt_refresh" || g.Organization.ID != "org-1" {
		t.Fatalf("connection = %+v", g)
	}
	if store.sessions != 1 || len(done.Result().Cookies()) == 0 {
		t.Fatalf("sessions = %d, cookies = %v", store.sessions, done.Result().Cookies())
	}

	// The connect id is spent.
	if again := doJSON(r, "/poll", map[string]string{"connect_id": connectID}); again.Code != http.StatusGone {
		t.Fatalf("poll after sign-in = %d", again.Code)
	}
}

func TestMIOSASignInDeniedOrUnknownIsRefused(t *testing.T) {
	miosa := newStubMIOSA(t)
	store := newFakeMIOSAStore()
	r := miosaRouter(newMIOSAAuthHandler(miosa.server.URL, miosa.server.Client(), store))

	if unknown := doJSON(r, "/poll", map[string]string{"connect_id": "nope"}); unknown.Code != http.StatusGone {
		t.Fatalf("unknown connect id = %d", unknown.Code)
	}

	var started map[string]any
	_ = json.Unmarshal(doJSON(r, "/start", nil).Body.Bytes(), &started)
	miosa.mu.Lock()
	miosa.denied = true
	miosa.mu.Unlock()

	if denied := doJSON(r, "/poll", map[string]string{"connect_id": started["connect_id"].(string)}); denied.Code != http.StatusForbidden {
		t.Fatalf("denied = %d", denied.Code)
	}
	if store.sessions != 0 || len(store.users) != 0 {
		t.Fatalf("a refused sign-in made a user or session: %v %d", store.users, store.sessions)
	}
}
