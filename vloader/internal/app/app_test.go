package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestRequestErrorsAreLoggedWithoutQueryString(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	a := testApp(t)
	w := request(a, http.MethodGet, "/api/settings?token=must-not-be-logged", "", "", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
	got := logs.String()
	if !strings.Contains(got, `http request method=GET route="GET /api/settings" status=401`) || !strings.Contains(got, `reason="Sign-in required"`) {
		t.Fatalf("expected request and failure details in logs, got %q", got)
	}
	if strings.Contains(got, "must-not-be-logged") {
		t.Fatalf("request query string leaked to logs: %q", got)
	}
}

func testApp(t *testing.T) *App {
	t.Helper()
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("EMBY_URL", "")
	t.Setenv("EMBY_API_KEY", "")
	t.Setenv("APP_URL", "http://localhost:8090")
	t.Setenv("ADMIN_PASSWORD", "test-password-strong-123")
	t.Setenv("OIDC_ISSUER", "")
	t.Setenv("VLOADER_DISABLE_SCHEDULER", "true")
	a, e := New()
	if e != nil {
		t.Fatal(e)
	}
	if a.cfg.LatestUpdatesDays != 14 {
		t.Fatalf("latest updates should default to 14 days, got %d", a.cfg.LatestUpdatesDays)
	}
	return a
}

func TestLatestUpdatesPeriodIsSavedAndValidated(t *testing.T) {
	a := testApp(t)
	a.cfg = Config{EmbyURL: "https://emby.example.test", APIKey: "test-key", SourceMode: "emby", SourcePrefix: "/video", SyncIntervalMinutes: 60, LatestUpdatesDays: 14}
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	body := `{"LatestUpdatesDays":30}`
	if w := request(a, http.MethodPost, "/api/settings/dashboard", body, a.origin, "admin-session"); w.Code != http.StatusOK {
		t.Fatalf("save latest updates period: %d %s", w.Code, w.Body.String())
	}
	if a.cfg.LatestUpdatesDays != 30 {
		t.Fatalf("saved period is %d days, want 30", a.cfg.LatestUpdatesDays)
	}
	settings := request(a, http.MethodGet, "/api/settings", "", "", "admin-session")
	if settings.Code != http.StatusOK || !strings.Contains(settings.Body.String(), `"LatestUpdatesDays":30`) {
		t.Fatalf("saved period missing from settings: %d %s", settings.Code, settings.Body.String())
	}
	body = `{"LatestUpdatesDays":366}`
	if w := request(a, http.MethodPost, "/api/settings/dashboard", body, a.origin, "admin-session"); w.Code != http.StatusBadRequest || a.cfg.LatestUpdatesDays != 30 {
		t.Fatalf("invalid period was not rejected atomically: status=%d days=%d body=%s", w.Code, a.cfg.LatestUpdatesDays, w.Body.String())
	}
	body = `{"EmbyURL":"https://emby.example.test","APIKey":"test-key","SourceMode":"emby","SourcePrefix":"/video","SyncEnabled":true,"SyncIntervalMinutes":60}`
	if w := request(a, http.MethodPost, "/api/settings", body, a.origin, "admin-session"); w.Code != http.StatusOK || a.cfg.LatestUpdatesDays != 30 {
		t.Fatalf("connection save did not preserve dashboard period: status=%d days=%d body=%s", w.Code, a.cfg.LatestUpdatesDays, w.Body.String())
	}
}

func TestSessionReportsEmbyConfigurationWithoutExposingURL(t *testing.T) {
	a := testApp(t)
	a.cfg.EmbyURL = "https://emby.example.test"
	a.sessions["user-session"] = session{User: "user", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("user-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("user-session") })

	got := request(a, http.MethodGet, "/api/session", "", "", "user-session")
	if got.Code != http.StatusOK {
		t.Fatalf("session status: %d %s", got.Code, got.Body.String())
	}
	if !strings.Contains(got.Body.String(), `"embyConfigured":true`) || strings.Contains(got.Body.String(), "emby.example.test") {
		t.Fatalf("session did not safely report Emby configuration: %s", got.Body.String())
	}
}

func TestDisabledLocalAuthenticationOnlyExposesOIDC(t *testing.T) {
	a := testApp(t)
	a.localAuth = false
	a.oauth = &oauth2.Config{ClientID: "test-client"}

	session := request(a, http.MethodGet, "/api/session", "", "", "")
	if session.Code != http.StatusOK {
		t.Fatalf("session status: %d %s", session.Code, session.Body.String())
	}
	if !strings.Contains(session.Body.String(), `"localAuth":false`) || !strings.Contains(session.Body.String(), `"oidc":true`) {
		t.Fatalf("OIDC-only session configuration missing: %s", session.Body.String())
	}

	login := request(a, http.MethodPost, "/auth/login", `{"Username":"admin","Password":"test-password-strong-123"}`, a.origin, "")
	if login.Code != http.StatusNotFound || !strings.Contains(login.Body.String(), "Local authentication is disabled") {
		t.Fatalf("disabled local login was reachable: %d %s", login.Code, login.Body.String())
	}
}

func TestMultipleMediaServersUseDistinctCatalogIDs(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	server := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Emby-Token") != name+"-key" {
				t.Errorf("%s API key missing", name)
			}
			switch r.URL.Path {
			case "/Library/MediaFolders":
				jsonOut(w, map[string]any{"Items": []Item{{ID: "library", Name: name + " library"}}})
			case "/Items":
				jsonOut(w, map[string]any{"Items": []Item{{ID: "movie", Name: name + " movie", Type: "Movie", Path: "/media/" + name + ".mkv"}}, "TotalRecordCount": 1})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}
	emby, jellyfin := server("emby"), server("jellyfin")
	defer emby.Close()
	defer jellyfin.Close()
	a := testApp(t)
	a.cfg.MediaServers = []MediaServer{{ID: "emby", Type: "emby", URL: emby.URL, APIKey: "emby-key", SourceMode: "emby", SourcePrefix: "/media"}, {ID: "jellyfin", Type: "jellyfin", URL: jellyfin.URL, APIKey: "jellyfin-key", SourceMode: "emby", SourcePrefix: "/media"}}
	catalog, status, err := a.runCatalogSync(context.Background(), "test")
	if err != nil || status != http.StatusOK || len(catalog.Libraries) != 2 || len(catalog.Items) != 2 {
		t.Fatalf("multi-server sync failed: status=%d err=%v catalog=%+v", status, err, catalog)
	}
	if catalog.Items[0].ID == catalog.Items[1].ID || catalog.Items[0].RemoteID != "movie" || catalog.Items[1].RemoteID != "movie" {
		t.Fatalf("server IDs were not namespaced: %+v", catalog.Items)
	}
	if _, _, ok := a.sourceItem("emby::movie", true); !ok {
		t.Fatal("could not resolve Emby item to its server")
	}
	if _, _, ok := a.sourceItem("jellyfin::movie", true); !ok {
		t.Fatal("could not resolve Jellyfin item to its server")
	}
	for _, want := range []string{"catalog sync event=started trigger=test servers=2", "catalog sync event=server_completed source=emby libraries=1 items=1", "catalog sync event=server_completed source=jellyfin libraries=1 items=1", "catalog sync event=persisted libraries=2 items=2", "catalog sync event=completed trigger=test libraries=2 items=2"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing sync log %q in %q", want, logs.String())
		}
	}
}

func TestHiddenAllContentLibrariesAreAdminOnly(t *testing.T) {
	a := testApp(t)
	a.cfg.MediaServers = []MediaServer{{ID: "emby", Type: "emby", URL: "https://emby.example.test", APIKey: "key", SourceMode: "emby", SourcePrefix: "/media"}}
	a.cfg.HiddenAllContentLibraries = []string{"emby::private"}
	a.catalog = Catalog{SourceURL: "multiple", Libraries: []Item{{ID: "emby::shared", ServerID: "emby", Name: "Shared"}, {ID: "emby::private", ServerID: "emby", Name: "Private"}}, Items: []Item{{ID: "emby::shared-item", ServerID: "emby", RemoteID: "shared-item", LibraryID: "emby::shared", Name: "Shared movie"}, {ID: "emby::private-item", ServerID: "emby", RemoteID: "private-item", LibraryID: "emby::private", Name: "Private movie"}}}
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	a.sessions["user-session"] = session{User: "user", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("user-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("user-session") })
	userCatalog := request(a, http.MethodGet, "/api/catalog", "", "", "user-session")
	if userCatalog.Code != http.StatusOK || strings.Contains(userCatalog.Body.String(), "Private") {
		t.Fatalf("hidden library was visible to user: %d %s", userCatalog.Code, userCatalog.Body.String())
	}
	adminCatalog := request(a, http.MethodGet, "/api/catalog", "", "", "admin-session")
	if adminCatalog.Code != http.StatusOK || !strings.Contains(adminCatalog.Body.String(), "Private") {
		t.Fatalf("hidden library was not visible to admin: %d %s", adminCatalog.Code, adminCatalog.Body.String())
	}
	if _, _, ok := a.sourceItem("emby::private-item", false); ok {
		t.Fatal("non-admin could resolve a hidden library item")
	}
}

func TestLegacyEmbyServerGUIDDoesNotHideCatalog(t *testing.T) {
	a := testApp(t)
	a.cfg = Config{EmbyURL: "https://emby.example.test", APIKey: "key", SourceMode: "emby", SourcePrefix: "/media"}
	// Emby writes its own server GUID into ServerID. This predates the vloader
	// source identity field and must not be mistaken for a configured source.
	a.catalog = Catalog{SourceURL: a.cfg.EmbyURL, Libraries: []Item{{ID: "movies", ServerID: "emby-internal-guid", Name: "Movies"}}, Items: []Item{{ID: "movie", ServerID: "emby-internal-guid", LibraryID: "movies", Name: "Example", Type: "Movie"}}}

	visible := catalogForViewer(a.catalog, a.cfg, false)
	if len(visible.Libraries) != 1 || len(visible.Items) != 1 {
		t.Fatalf("legacy Emby catalog was hidden: %+v", visible)
	}
	if _, server, ok := a.sourceItem("movie", false); !ok || server.ID != "emby" {
		t.Fatalf("legacy Emby item did not resolve to Emby: server=%+v ok=%t", server, ok)
	}
}

func TestEpisodeSeriesTitleUsesCatalogSeries(t *testing.T) {
	a := testApp(t)
	episode := Item{ID: "episode", Type: "Episode", Name: "Pilot", SeriesID: "series"}
	a.catalog = Catalog{Items: []Item{{ID: "series", Type: "Series", Name: "Example Series"}, episode}}
	if got := a.seriesTitleFor(episode); got != "Example Series" {
		t.Fatalf("episode series title = %q, want Example Series", got)
	}
	if got := a.seriesTitleFor(Item{Type: "Movie", Name: "Example Film"}); got != "" {
		t.Fatalf("movie series title = %q, want empty", got)
	}
}

func TestAdminCanSaveSeparateEmbyAndJellyfinSettings(t *testing.T) {
	a := testApp(t)
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	body := `{"mediaServers":[{"id":"emby","type":"emby","url":"","apiKey":"","sourceMode":"emby","sourcePrefix":"/media"},{"id":"jellyfin","type":"jellyfin","url":"","apiKey":"","sourceMode":"emby","sourcePrefix":"/media"}],"syncEnabled":true,"syncIntervalMinutes":60}`
	if got := request(a, http.MethodPost, "/api/settings/media-servers", body, a.origin, "admin-session"); got.Code != http.StatusOK {
		t.Fatalf("save media servers: %d %s", got.Code, got.Body.String())
	}
	if len(a.cfg.MediaServers) != 2 || a.cfg.MediaServers[0].ID != "emby" || a.cfg.MediaServers[1].ID != "jellyfin" {
		t.Fatalf("media server settings not persisted: %+v", a.cfg.MediaServers)
	}
	settings := request(a, http.MethodGet, "/api/settings", "", "", "admin-session")
	if settings.Code != http.StatusOK || !strings.Contains(settings.Body.String(), `"MediaServers"`) || strings.Contains(settings.Body.String(), `"apiKey"`) {
		t.Fatalf("settings response was unsafe or incomplete: %d %s", settings.Code, settings.Body.String())
	}
}

func TestActiveDownloadsAreVisibleOnlyToAdministrators(t *testing.T) {
	a := testApp(t)
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	a.sessions["user-session"] = session{User: "viewer", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("user-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("user-session") })

	id := a.startDownload("Viewer", "Example Movie", "Movie", 100)
	a.addDownloadedBytes(id, 40)
	if got := request(a, http.MethodGet, "/api/admin/downloads", "", "", "user-session"); got.Code != http.StatusForbidden {
		t.Fatalf("regular user accessed active downloads: %d %s", got.Code, got.Body.String())
	}
	if got := request(a, http.MethodGet, "/api/admin/download-history", "", "", "user-session"); got.Code != http.StatusForbidden {
		t.Fatalf("regular user accessed download history: %d %s", got.Code, got.Body.String())
	}
	got := request(a, http.MethodGet, "/api/admin/downloads", "", "", "admin-session")
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"title":"Example Movie"`) || !strings.Contains(got.Body.String(), `"loadedBytes":40`) || !strings.Contains(got.Body.String(), `"totalBytes":100`) {
		t.Fatalf("active downloads response: %d %s", got.Code, got.Body.String())
	}
	a.finishDownload(id, true)
	history := request(a, http.MethodGet, "/api/admin/download-history", "", "", "admin-session")
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"title":"Example Movie"`) || !strings.Contains(history.Body.String(), `"user":"Viewer"`) || !strings.Contains(history.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("download history response: %d %s", history.Code, history.Body.String())
	}
	var payload struct {
		Items []downloadHistoryEntry `json:"items"`
	}
	if err := json.Unmarshal(history.Body.Bytes(), &payload); err != nil || len(payload.Items) != 1 || payload.Items[0].ID == "" {
		t.Fatalf("download history has no stable entry ID: items=%+v err=%v", payload.Items, err)
	}
	deletePath := "/api/admin/download-history/" + payload.Items[0].ID + "/delete"
	if got := request(a, http.MethodPost, deletePath, `{}`, a.origin, "user-session"); got.Code != http.StatusForbidden {
		t.Fatalf("regular user deleted history: %d %s", got.Code, got.Body.String())
	}
	if got := request(a, http.MethodPost, deletePath, `{}`, a.origin, "admin-session"); got.Code != http.StatusOK {
		t.Fatalf("admin could not delete history: %d %s", got.Code, got.Body.String())
	}
	if got := request(a, http.MethodGet, "/api/admin/download-history", "", "", "admin-session"); got.Code != http.StatusOK || strings.Contains(got.Body.String(), `"title":"Example Movie"`) {
		t.Fatalf("deleted history still visible: %d %s", got.Code, got.Body.String())
	}
}

func request(a *App, method, target, body, origin, cookie string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: "vloader_session", Value: cookie})
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}

func TestAdminCanManageExternalSyncAPIKey(t *testing.T) {
	a := testApp(t)
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	a.sessions["user-session"] = session{User: "user", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("user-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("user-session") })
	if got := request(a, http.MethodPost, "/api/settings/sync-key", `{}`, a.origin, "user-session"); got.Code != http.StatusForbidden {
		t.Fatalf("regular user created a sync key: %d %s", got.Code, got.Body.String())
	}
	created := request(a, http.MethodPost, "/api/settings/sync-key", `{}`, a.origin, "admin-session")
	if created.Code != http.StatusOK {
		t.Fatalf("create sync key: %d %s", created.Code, created.Body.String())
	}
	var result struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &result); err != nil || len(result.APIKey) < 32 {
		t.Fatalf("invalid generated key: %q, %v", result.APIKey, err)
	}
	settings := request(a, http.MethodGet, "/api/settings", "", "", "admin-session")
	if !strings.Contains(settings.Body.String(), `"HasSyncAPIKey":true`) || strings.Contains(settings.Body.String(), result.APIKey) {
		t.Fatalf("settings exposed or omitted key state: %s", settings.Body.String())
	}
	persisted, err := os.ReadFile(filepath.Join(a.data, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(persisted), result.APIKey) || !strings.Contains(string(persisted), syncAPIKeyHash(result.APIKey)) {
		t.Fatal("raw sync API key was persisted or its hash is missing")
	}
	connection := `{"EmbyURL":"https://emby.example.test","APIKey":"emby-key","SourceMode":"emby","SourcePrefix":"/video","SyncEnabled":true,"SyncIntervalMinutes":60}`
	if got := request(a, http.MethodPost, "/api/settings", connection, a.origin, "admin-session"); got.Code != http.StatusOK || a.cfg.SyncAPIKeyHash != syncAPIKeyHash(result.APIKey) {
		t.Fatalf("connection save did not preserve sync key: %d %s", got.Code, got.Body.String())
	}
	if got := request(a, http.MethodPost, "/api/settings/sync-key/revoke", `{}`, a.origin, "admin-session"); got.Code != http.StatusOK || a.cfg.SyncAPIKeyHash != "" {
		t.Fatalf("revoke sync key: %d %s", got.Code, got.Body.String())
	}
}

func TestExternalSyncRequiresKeyAndAcceptsWebhookWithoutOrigin(t *testing.T) {
	requested := make(chan struct{}, 1)
	emby := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Library/MediaFolders" {
			http.NotFound(w, r)
			return
		}
		requested <- struct{}{}
		json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
	}))
	defer emby.Close()
	a := testApp(t)
	key := random()
	a.cfg.EmbyURL = emby.URL
	a.cfg.APIKey = "emby-key"
	a.cfg.SyncAPIKeyHash = syncAPIKeyHash(key)
	if got := request(a, http.MethodPost, "/api/external/sync", "", "", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("missing key status=%d body=%s", got.Code, got.Body.String())
	}
	r := httptest.NewRequest(http.MethodPost, "/api/external/sync", nil)
	r.Header.Set("X-Api-Key", key)
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"queued":true`) {
		t.Fatalf("external sync status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"Items"`) {
		t.Fatalf("external sync exposed catalog: %s", w.Body.String())
	}
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("external sync was not started in the background")
	}
	// The webhook returns before the catalog is persisted. Wait for the
	// background goroutine to finish so TempDir cleanup cannot race it.
	deadline := time.Now().Add(time.Second)
	for !a.syncMu.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("external sync did not finish in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.syncMu.Unlock()
}

func TestAuthenticationAndCSRF(t *testing.T) {
	a := testApp(t)
	for _, route := range []string{"/api/catalog", "/api/settings", "/api/download/1", "/api/images/1/Primary"} {
		if w := request(a, "GET", route, "", "", ""); w.Code != 401 {
			t.Fatalf("%s: %d", route, w.Code)
		}
	}
	body := `{"Username":"admin","Password":"test-password-strong-123"}`
	if w := request(a, "POST", "/auth/login", body, "https://evil.invalid", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}
	w := request(a, "POST", "/auth/login", body, a.origin, "")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatal("cookie flags")
	}
	key := cookies[0].Value
	if w := request(a, "GET", "/api/catalog", "", "", key); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := request(a, "POST", "/auth/logout", "{}", a.origin, key); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", "/api/catalog", "", "", key); w.Code != 401 {
		t.Fatal("session survived logout")
	}
}
func TestLoginDenialAndExpiry(t *testing.T) {
	a := testApp(t)
	w := request(a, "POST", "/auth/login", `{"Username":"admin","Password":"wrong"}`, a.origin, "")
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	w = request(a, "POST", "/auth/login", `{"Username":"admin","Password":"wrong"}`, a.origin, "")
	if w.Code != 429 {
		t.Fatal(w.Code)
	}
	a.sessions["expired"] = session{User: "admin", Expiry: time.Now().Add(-time.Second)}
	if w := request(a, "GET", "/api/catalog", "", "", "expired"); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestLoginDoesNotSucceedWhenSessionLimitIsReached(t *testing.T) {
	a := testApp(t)
	for i := 0; i < 1000; i++ {
		a.sessions[fmt.Sprintf("session-%d", i)] = session{User: "existing", Expiry: time.Now().Add(time.Hour)}
	}

	w := request(a, http.MethodPost, "/auth/login", `{"Username":"admin","Password":"test-password-strong-123"}`, a.origin, "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("login with full session store returned %d, want 503", w.Code)
	}
	if len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("login appeared successful without an issued session: cookies=%v body=%s", w.Result().Cookies(), w.Body.String())
	}
}

func TestLoginLogsOutcomesWithoutCredentials(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	a := testApp(t)
	if w := request(a, http.MethodPost, "/auth/login", `{"Username":"private-user","Password":"password-that-must-not-appear"}`, a.origin, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong credentials returned %d", w.Code)
	}
	a.mu.Lock()
	delete(a.attempts, "local")
	a.mu.Unlock()
	if w := request(a, http.MethodPost, "/auth/login", `{"Username":"admin","Password":"test-password-strong-123"}`, a.origin, ""); w.Code != http.StatusOK {
		t.Fatalf("valid credentials returned %d", w.Code)
	}
	got := logs.String()
	if !strings.Contains(got, "auth event=local_login outcome=failed reason=invalid_credentials") || !strings.Contains(got, "auth event=local_login outcome=success role=admin") {
		t.Fatalf("login outcomes are missing from logs: %q", got)
	}
	if strings.Contains(got, "private-user") || strings.Contains(got, "password-that-must-not-appear") || strings.Contains(got, "test-password-strong-123") {
		t.Fatalf("credentials appeared in logs: %q", got)
	}
}

func TestCreateWishLogsStateWithoutTitleOrUserName(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	a := testApp(t)
	a.sessions["viewer-session"] = session{User: "private-account-name", DisplayName: "private-display-name", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("viewer-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("viewer-session") })
	created := request(a, http.MethodPost, "/api/wishes", `{"title":"private media title","type":"Movie","source":"manual"}`, a.origin, "viewer-session")
	if created.Code != http.StatusOK {
		t.Fatalf("create request status=%d body=%s", created.Code, created.Body.String())
	}
	var wish Wish
	if err := json.Unmarshal(created.Body.Bytes(), &wish); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, "request event=created request_id="+wish.ID+" type=Movie status=pending") {
		t.Fatalf("request lifecycle log missing: %q", got)
	}
	for _, privateValue := range []string{"private-account-name", "private-display-name", "private media title"} {
		if strings.Contains(got, privateValue) {
			t.Fatalf("private request detail %q appeared in logs: %q", privateValue, got)
		}
	}
}
func TestRelativeSource(t *testing.T) {
	for _, tc := range []struct {
		p  string
		ok bool
	}{{"/source/Film/movie.mkv", true}, {"/source-other/secret", false}, {"/source/../secret", false}, {"/source", false}, {"/etc/passwd", false}} {
		_, e := relativeSource("/source", tc.p)
		if (e == nil) != tc.ok {
			t.Errorf("%s: %v", tc.p, e)
		}
	}
}

func TestMediaMountIsSeparateFromPersistentData(t *testing.T) {
	t.Setenv("MEDIA_ROOT", "/data")
	a := testApp(t)
	if a.data == a.mediaRoot || a.mediaRoot != "/media" {
		t.Fatalf("persistent data and media mount overlap: data=%q media=%q", a.data, a.mediaRoot)
	}
}

func TestDataDirectoryCannotOverlapMediaMount(t *testing.T) {
	t.Setenv("DATA_DIR", "/media")
	if _, err := New(); err == nil || !strings.Contains(err.Error(), "separate from the /media source mount") {
		t.Fatalf("overlapping data directory should be rejected, got %v", err)
	}
}

func TestNotificationSettingsAreAdminOnlyAndPersistWithoutLeakingSecret(t *testing.T) {
	a := testApp(t)
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	a.sessions["user-session"] = session{User: "viewer", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("user-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("user-session") })
	body := `{"AdminEmail":"admin@example.com","SMTPHost":"smtp.example.com","SMTPPort":587,"SMTPUsername":"mailer","SMTPPassword":"mail-secret","SMTPFrom":"vloader@example.com","SMTPDisableTLS":true,"SlackWebhookURL":"https://hooks.slack.com/services/T000/B000/secret","NotifyRequestsEmail":true,"NotifyDownloadsEmail":true,"NotifyAvailableEmail":true,"NotifyRequestsSlack":true,"NotifyDownloadsSlack":true,"NotifyAvailableSlack":true}`
	if w := request(a, "POST", "/api/settings/notifications", body, a.origin, "user-session"); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin could change email settings: %d %s", w.Code, w.Body.String())
	}
	if w := request(a, "POST", "/api/settings/notifications", body, a.origin, "admin-session"); w.Code != http.StatusOK {
		t.Fatalf("admin save failed: %d %s", w.Code, w.Body.String())
	}
	w := request(a, "GET", "/api/settings", "", "", "admin-session")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "mail-secret") || strings.Contains(w.Body.String(), "hooks.slack.com/services/T000/B000/secret") || !strings.Contains(w.Body.String(), `"HasSMTPPassword":true`) || !strings.Contains(w.Body.String(), `"HasSlackWebhook":true`) || !strings.Contains(w.Body.String(), `"NotifyDownloadsSlack":true`) || !strings.Contains(w.Body.String(), `"SMTPDisableTLS":true`) || !strings.Contains(w.Body.String(), `"OIDCCallbackURL":"http://localhost:8090/auth/callback"`) {
		t.Fatalf("settings response leaked or omitted secret indicator: %d %s", w.Code, w.Body.String())
	}
	b, err := os.ReadFile(filepath.Join(a.data, "settings.json"))
	if err != nil || !strings.Contains(string(b), `"SMTPPassword":"mail-secret"`) || !strings.Contains(string(b), `"SlackWebhookURL":"https://hooks.slack.com/services/T000/B000/secret"`) || !strings.Contains(string(b), `"NotifyAvailableSlack":true`) || !strings.Contains(string(b), `"SMTPDisableTLS":true`) {
		t.Fatalf("notification settings were not persisted: %v %s", err, b)
	}
}

func TestNotificationSettingsRejectInvalidEmailAndHost(t *testing.T) {
	a := testApp(t)
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	for _, body := range []string{
		`{"AdminEmail":"bad","SMTPHost":"smtp.example.com","SMTPPort":587,"SMTPFrom":"vloader@example.com","NotifyRequestsEmail":true}`,
		`{"AdminEmail":"admin@example.com","SMTPHost":"smtp.example.com\r\nRCPT TO:attacker@example.com","SMTPPort":587,"SMTPFrom":"vloader@example.com","NotifyRequestsEmail":true}`,
		`{"SlackWebhookURL":"http://hooks.slack.com/services/T000/B000/secret","NotifyRequestsSlack":true}`,
	} {
		if w := request(a, "POST", "/api/settings/notifications", body, a.origin, "admin-session"); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid notification settings accepted: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestSlackWebhookValidation(t *testing.T) {
	for raw, valid := range map[string]bool{
		"": true,
		"https://hooks.slack.com/services/T000/B000/secret": true,
		"http://hooks.slack.com/services/T000/B000/secret":  false,
		"https://example.com/services/T000/B000/secret":     false,
		"https://hooks.slack.com/other/T000/B000/secret":    false,
	} {
		if got := validSlackWebhook(raw); got != valid {
			t.Errorf("validSlackWebhook(%q) = %t, want %t", raw, got, valid)
		}
	}
}

func TestEmailNotificationTestIsAdminOnlyAndRequiresSavedSettings(t *testing.T) {
	a := testApp(t)
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	a.sessions["user-session"] = session{User: "viewer", Expiry: time.Now().Add(time.Hour)}
	sessionRoles.Store("user-session", "user")
	t.Cleanup(func() { sessionRoles.Delete("user-session") })

	if w := request(a, http.MethodPost, "/api/settings/notifications/test", `{}`, a.origin, "user-session"); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin could send a test email: %d %s", w.Code, w.Body.String())
	}
	if w := request(a, http.MethodPost, "/api/settings/notifications/test", `{}`, a.origin, "admin-session"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Save complete email notification settings") {
		t.Fatalf("incomplete settings should be rejected: %d %s", w.Code, w.Body.String())
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	a.cfg = Config{AdminEmail: "admin@example.com", SMTPHost: "127.0.0.1", SMTPPort: port, SMTPFrom: "vloader@example.com"}
	if w := request(a, http.MethodPost, "/api/settings/notifications/test", `{}`, a.origin, "admin-session"); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "Test email failed") {
		t.Fatalf("SMTP connection failure should be reported: %d %s", w.Code, w.Body.String())
	}
}

func TestMountDownloadAndSymlinkEscape(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	a.mediaRoot = root
	if e := os.WriteFile(filepath.Join(root, "movie.mkv"), []byte("movie-data"), 0600); e != nil {
		t.Fatal(e)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("secret"), 0600)
	os.Symlink(outside, filepath.Join(root, "escape.mkv"))
	a.cfg.SourceMode = "mount"
	a.cfg.SourcePrefix = "/source"
	a.cfg.AdminEmail = "admin@example.com"
	a.cfg.SMTPHost = "smtp.example.com"
	a.cfg.SMTPPort = 587
	a.cfg.SMTPFrom = "vloader@example.com"
	a.catalog = Catalog{SourceURL: a.cfg.EmbyURL, Items: []Item{{ID: "1", Name: "Movie", Type: "Movie", Path: "/source/movie.mkv"}, {ID: "2", Path: "/source/escape.mkv"}, {ID: "3", Path: "/etc/passwd"}}}
	a.sessions["key"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	w := request(a, "GET", "/api/download/1", "", "", "key")
	if w.Code != 200 || w.Body.String() != "movie-data" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal(w.Code, w.Body.String())
	}
	select {
	case notice := <-a.downloadNotifications:
		if notice.User != "admin" || notice.Title != "Movie" || notice.MediaType != "Movie" || notice.StartedAt.IsZero() {
			t.Fatalf("unexpected download notification: %+v", notice)
		}
	default:
		t.Fatal("download notification was not queued")
	}
	for _, id := range []string{"2", "3"} {
		w = request(a, "GET", "/api/download/"+id, "", "", "key")
		if w.Code == 200 || strings.Contains(w.Body.String(), "secret") {
			t.Fatal("escaped root")
		}
	}
	r := httptest.NewRequest("GET", "/api/download/1", nil)
	r.Header.Set("Range", "bytes=0-4")
	r.AddCookie(&http.Cookie{Name: "vloader_session", Value: "key"})
	w = httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "movie" {
		t.Fatal("range download", w.Code)
	}
}
func TestEmbySyncPaginationAtomicityAndDownloads(t *testing.T) {
	a := testApp(t)
	broken := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "test-key" {
			t.Error("missing API auth")
		}
		switch r.URL.Path {
		case "/Library/MediaFolders":
			jsonOut(w, map[string]any{"Items": []Item{{ID: "lib", Name: "Movies"}}})
		case "/Items":
			if !strings.Contains(r.URL.Query().Get("Fields"), "DateCreated") {
				t.Error("sync did not request Emby DateCreated for latest updates")
			}
			if r.URL.Query().Get("SortBy") != "DateCreated" || r.URL.Query().Get("SortOrder") != "Descending" {
				t.Errorf("sync did not request Emby latest ordering: SortBy=%q SortOrder=%q", r.URL.Query().Get("SortBy"), r.URL.Query().Get("SortOrder"))
			}
			if broken {
				w.WriteHeader(503)
				return
			}
			id := "1"
			if r.URL.Query().Get("StartIndex") == "1" {
				id = "2"
			}
			jsonOut(w, map[string]any{"Items": []Item{{ID: id, Name: "Movie " + id, Type: "Movie", Path: "/source/a.mkv", Overview: "Full overview", ParentID: "original-parent", Genres: []string{"Drama"}, DateCreated: time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)}}, "TotalRecordCount": 2})
		case "/Items/1/Download":
			io.WriteString(w, "movie")
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a.cfg = Config{EmbyURL: server.URL, APIKey: "test-key", SourceMode: "emby"}
	a.wishes = []Wish{{ID: "wish-1", Requester: "viewer", RequesterEmail: "viewer@example.com", Title: "Movie 1", Type: "Movie", Status: "approved"}}
	a.sessions["key"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	w := request(a, "POST", "/api/sync", "{}", a.origin, "key")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if len(a.catalog.Items) != 2 || a.catalog.Items[0].Overview != "Full overview" || a.catalog.Items[0].ParentID != "original-parent" || a.catalog.Items[0].LibraryID != "lib" || a.catalog.Items[0].DateCreated.IsZero() {
		t.Fatal(a.catalog)
	}
	if len(a.notifications) != 1 || a.wishes[0].Status != "available" || a.wishes[0].ItemID != "1" {
		t.Fatalf("newly available request was not saved and queued exactly once: wishes=%+v queue=%d", a.wishes, len(a.notifications))
	}
	if queued := <-a.notifications; queued.ID != "wish-1" || queued.Status != "available" || queued.RequesterEmail != "viewer@example.com" {
		t.Fatalf("wrong availability email job was queued: %+v", queued)
	}
	a.finishAvailabilityNotice("wish-1", false)
	if repeated := request(a, "POST", "/api/sync", "{}", a.origin, "key"); repeated.Code != http.StatusOK || len(a.notifications) != 1 {
		t.Fatalf("failed availability email was not retried: status=%d queue=%d", repeated.Code, len(a.notifications))
	}
	<-a.notifications
	a.finishAvailabilityNotice("wish-1", true)
	if repeated := request(a, "POST", "/api/sync", "{}", a.origin, "key"); repeated.Code != http.StatusOK || len(a.notifications) != 0 || !a.wishes[0].AvailabilityEmailSent {
		t.Fatalf("successful availability email was repeated: status=%d queue=%d wish=%+v", repeated.Code, len(a.notifications), a.wishes[0])
	}
	b, e := os.ReadFile(a.data + "/catalog.json")
	if e != nil || !json.Valid(b) {
		t.Fatal("catalog not persisted")
	}
	w = request(a, "GET", "/api/download/1", "", "", "key")
	if w.Code != 200 || w.Body.String() != "movie" {
		t.Fatal(w.Code)
	}
	broken = true
	w = request(a, "POST", "/api/sync", "{}", a.origin, "key")
	if w.Code != 502 || len(a.catalog.Items) != 2 {
		t.Fatal("failed sync changed catalog")
	}
}
func TestRedirectDoesNotLeakToken(t *testing.T) {
	a := testApp(t)
	called := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer source.Close()
	_, e := a.emby(context.Background(), Config{EmbyURL: source.URL, APIKey: "secret"}, "/Items")
	if e == nil || called {
		t.Fatal("redirect followed")
	}
}
func TestSettingsRedactionAndServerChange(t *testing.T) {
	a := testApp(t)
	a.cfg.APIKey = "top-secret"
	a.cfg.EmbyURL = "http://old.invalid"
	a.catalog = Catalog{SourceURL: a.cfg.EmbyURL, Items: []Item{{ID: "old"}}}
	a.sessions["key"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	w := request(a, "GET", "/api/settings", "", "", "key")
	if strings.Contains(w.Body.String(), "top-secret") {
		t.Fatal("secret disclosed")
	}
	w = request(a, "POST", "/api/settings", `{"EmbyURL":"http://new.invalid","SourceMode":"emby","SourcePrefix":"/source"}`, a.origin, "key")
	if w.Code != 400 {
		t.Fatal("server change reused secret")
	}
	w = request(a, "POST", "/api/settings", `{"EmbyURL":"http://new.invalid","APIKey":"new-key","SourceMode":"emby","SourcePrefix":"/source"}`, a.origin, "key")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if _, ok := a.item("old"); ok {
		t.Fatal("old catalog accessible on new server")
	}
	w = request(a, "GET", "/api/catalog", "", "", "key")
	if strings.Contains(w.Body.String(), "old") {
		t.Fatal("stale catalog exposed")
	}
}

func TestAuthenticationSettingsSaveDoesNotValidateEmbyConnectionForm(t *testing.T) {
	a := testApp(t)
	a.cfg = Config{EmbyURL: "https://emby.example.test", APIKey: "server-key", SourceMode: "mount", SourcePrefix: "/media/movies", SyncIntervalMinutes: 360}
	a.sessions["admin-session"] = session{User: "admin", Expiry: time.Now().Add(time.Hour)}
	w := request(a, http.MethodPost, "/api/settings", `{"UpdateOIDC":true}`, a.origin, "admin-session")
	if w.Code != http.StatusOK {
		t.Fatalf("authentication-only save was rejected by unrelated connection validation: %d %s", w.Code, w.Body.String())
	}
	if a.cfg.EmbyURL != "https://emby.example.test" || a.cfg.APIKey != "server-key" || a.cfg.SourceMode != "mount" || a.cfg.SourcePrefix != "/media/movies" || a.cfg.SyncIntervalMinutes != 360 {
		t.Fatalf("authentication save changed Emby settings: %+v", a.cfg)
	}
}

func TestOIDCDisabledAndInvalidState(t *testing.T) {
	a := testApp(t)
	for _, p := range []string{"/auth/oidc", "/auth/callback?state=invalid"} {
		if w := request(a, "GET", p, "", "", ""); w.Code != 404 {
			t.Fatal(w.Code)
		}
	}
}

func TestOriginalMetadataSurvivesSnapshot(t *testing.T) {
	var i Item
	original := `{"Id":"a","Name":"Title","ProviderIds":{"Imdb":"tt123"},"People":[{"Name":"Director"}],"CustomField":"preserve-me"}`
	if err := json.Unmarshal([]byte(original), &i); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	var again Item
	if err = json.Unmarshal(b, &again); err != nil {
		t.Fatal(err)
	}
	if string(again.Metadata) != string(i.Metadata) || !strings.Contains(string(again.Metadata), "preserve-me") {
		t.Fatal("metadata lost or recursively nested")
	}
}

func TestCatalogForClientOmitsDuplicateRawMetadata(t *testing.T) {
	original := Catalog{
		Libraries: []Item{{ID: "library", Name: "Movies", Metadata: json.RawMessage(`{"Id":"library","extra":"large"}`)}},
		Items:     []Item{{ID: "movie", Name: "Title", Type: "Movie", ProductionYear: 2026, Metadata: json.RawMessage(`{"Id":"movie","extra":"large"}`)}},
	}
	client := catalogForClient(original)
	if client.Items[0].Metadata != nil || client.Libraries[0].Metadata != nil {
		t.Fatal("client catalog still contains duplicate raw metadata")
	}
	if client.Items[0].Name != "Title" || client.Items[0].ProductionYear != 2026 {
		t.Fatalf("client catalog lost explicit fields: %+v", client.Items[0])
	}
	if original.Items[0].Metadata == nil || original.Libraries[0].Metadata == nil {
		t.Fatal("client conversion modified the persisted catalog")
	}
}

func TestCatalogForClientUsesLatestEpisodeDateForSeries(t *testing.T) {
	seriesDate := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	episodeDate := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	original := Catalog{Items: []Item{
		{ID: "series", Name: "Example series", Type: "Series", DateCreated: seriesDate},
		{ID: "episode", Name: "New episode", Type: "Episode", SeriesID: "series", DateCreated: episodeDate},
		{ID: "movie", Name: "Example movie", Type: "Movie", DateCreated: seriesDate},
	}}

	client := catalogForClient(original)
	if got := client.Items[0].DateCreated; !got.Equal(episodeDate) {
		t.Fatalf("series update date = %s, want latest episode date %s", got, episodeDate)
	}
	if got := client.Items[2].DateCreated; !got.Equal(seriesDate) {
		t.Fatalf("movie update date = %s, want original date %s", got, seriesDate)
	}
	if got := original.Items[0].DateCreated; !got.Equal(seriesDate) {
		t.Fatalf("client conversion modified persisted series date: %s", got)
	}
}
