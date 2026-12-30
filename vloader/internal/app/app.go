package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"
)

//go:embed web/*
var assets embed.FS

type Config struct {
	EmbyURL                   string
	APIKey                    string
	SourcePrefix              string
	SourceMode                string
	OIDCIssuer                string
	OIDCClientID              string
	OIDCClientSecret          string
	OIDCAllowedSubjects       string
	OIDCAdminSubjects         string
	OIDCGroupsClaim           string
	OIDCAllowedGroups         string
	OIDCAdminGroups           string
	UpdateOIDC                bool
	SyncEnabled               bool
	SyncIntervalMinutes       int
	LatestUpdatesDays         int
	AdminEmail                string
	SMTPHost                  string
	SMTPPort                  int
	SMTPDisableTLS            bool
	SMTPUsername              string
	SMTPPassword              string
	SMTPFrom                  string
	SlackWebhookURL           string
	NotifyRequestsEmail       bool
	NotifyRequestsSlack       bool
	NotifyDownloadsEmail      bool
	NotifyDownloadsSlack      bool
	NotifyAvailableEmail      bool
	NotifyAvailableSlack      bool
	RadarrURL                 string
	RadarrAPIKey              string
	SonarrURL                 string
	SonarrAPIKey              string
	SyncAPIKeyHash            string
	MediaServers              []MediaServer
	HiddenAllContentLibraries []string
}

// MediaServer is an administrator-configured Emby or Jellyfin source. API keys
// remain server-side and are never included in the settings response.
type MediaServer struct {
	ID           string `json:"id"`
	Type         string `json:"type"`
	URL          string `json:"url"`
	APIKey       string `json:"apiKey,omitempty"`
	SourcePrefix string `json:"sourcePrefix"`
	SourceMode   string `json:"sourceMode"`
}
type Item struct {
	Metadata          json.RawMessage `json:"Metadata,omitempty"`
	ID                string          `json:"Id"`
	ServerID          string          `json:"serverId,omitempty"`
	RemoteID          string          `json:"-"`
	Name              string
	Type              string
	CollectionType    string
	Path              string
	Overview          string
	PremiereDate      string
	DateCreated       time.Time
	ProductionYear    int
	CommunityRating   float64
	RunTimeTicks      int64
	Genres            []string
	ProviderIDs       map[string]string `json:"ProviderIds"`
	ImageTags         map[string]string
	BackdropImageTags []string
	ParentID          string `json:"ParentId"`
	LibraryID         string `json:"LibraryId"`
	SeriesID          string `json:"SeriesId"`
	SeriesName        string `json:"SeriesName"`
	SeasonID          string `json:"SeasonId"`
	IndexNumber       int
	ParentIndexNumber int
	IsFolder          bool
	MediaSources      []struct {
		Path      string
		Container string
		Size      int64
	}
	MediaStreams []struct {
		Type         string
		Codec        string
		Language     string
		DisplayTitle string
		IsDefault    bool
	}
}

func (i Item) remoteID() string {
	if i.RemoteID != "" {
		return i.RemoteID
	}
	return i.ID
}

// UnmarshalJSON retains all original Emby fields, including provider IDs and media details.
func (i *Item) UnmarshalJSON(data []byte) error {
	type plain Item
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if len(v.Metadata) == 0 {
		v.Metadata = append(json.RawMessage(nil), data...)
	}
	*i = Item(v)
	return nil
}

type Catalog struct {
	SourceURL string
	Libraries []Item
	Items     []Item
	Updated   time.Time
}
type Wish struct {
	ID                    string    `json:"id"`
	Requester             string    `json:"requester"`
	RequesterName         string    `json:"requesterName,omitempty"`
	RequesterEmail        string    `json:"requesterEmail,omitempty"`
	AvailabilityEmailSent bool      `json:"availabilityEmailSent,omitempty"`
	Title                 string    `json:"title"`
	Type                  string    `json:"type"`
	Source                string    `json:"source"`
	ExternalID            string    `json:"externalId,omitempty"`
	SourceURL             string    `json:"sourceUrl,omitempty"`
	Status                string    `json:"status"`
	AlreadyInQueue        bool      `json:"alreadyInQueue,omitempty"`
	CanCancel             bool      `json:"canCancel,omitempty"`
	CanDelete             bool      `json:"canDelete,omitempty"`
	HiddenByRequester     bool      `json:"hiddenByRequester,omitempty"`
	ItemID                string    `json:"itemId,omitempty"`
	CreatedAt             time.Time `json:"createdAt"`
	UpdatedAt             time.Time `json:"updatedAt"`
}
type downloadNotice struct {
	User        string
	Title       string
	MediaType   string
	SeriesTitle string
	StartedAt   time.Time
}
type activeDownload struct {
	ID          string    `json:"id"`
	User        string    `json:"user"`
	Title       string    `json:"title"`
	MediaType   string    `json:"mediaType"`
	StartedAt   time.Time `json:"startedAt"`
	TotalBytes  int64     `json:"totalBytes"`
	LoadedBytes int64     `json:"loadedBytes"`
}
type downloadHistoryEntry struct {
	ID          string    `json:"id"`
	User        string    `json:"user"`
	Title       string    `json:"title"`
	MediaType   string    `json:"mediaType"`
	StartedAt   time.Time `json:"startedAt"`
	FinishedAt  time.Time `json:"finishedAt"`
	TotalBytes  int64     `json:"totalBytes"`
	LoadedBytes int64     `json:"loadedBytes"`
	Status      string    `json:"status"`
}

const downloadHistoryLimit = 50

type session struct {
	User        string
	DisplayName string
	Email       string
	Expiry      time.Time
}

var sessionRoles sync.Map

type flow struct {
	Nonce, Verifier string
	Expiry          time.Time
}
type App struct {
	mu                      sync.RWMutex
	syncMu                  sync.Mutex
	cfg                     Config
	catalog                 Catalog
	arrCatalog              arrCatalog
	wishes                  []Wish
	wishMetadata            map[string]wishMetadataCache
	availabilityEmailQueued map[string]bool
	notifications           chan Wish
	downloadNotifications   chan downloadNotice
	downloadMu              sync.RWMutex
	activeDownloads         map[string]*activeDownload
	downloadHistory         []downloadHistoryEntry
	sessions                map[string]session
	roles                   map[string]string
	flows                   map[string]flow
	attempts                map[string]time.Time
	password                []byte
	localAuth               bool
	origin                  string
	data                    string
	client                  *http.Client
	mediaRoot               string
	oauth                   *oauth2.Config
	verifier                *oidc.IDTokenVerifier
	version                 string
}

func random() string {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
func env(k, d string) string {
	if s := os.Getenv(k); s != "" {
		return s
	}
	return d
}

func configuredMediaServers(c Config) []MediaServer {
	if len(c.MediaServers) > 0 {
		servers := make([]MediaServer, 0, len(c.MediaServers))
		for _, server := range c.MediaServers {
			if server.URL != "" && server.APIKey != "" {
				servers = append(servers, server)
			}
		}
		return servers
	}
	if c.EmbyURL == "" || c.APIKey == "" {
		return nil
	}
	return []MediaServer{{ID: "emby", Type: "emby", URL: c.EmbyURL, APIKey: c.APIKey, SourcePrefix: c.SourcePrefix, SourceMode: c.SourceMode}}
}

func mediaServerByID(c Config, id string) (MediaServer, bool) {
	if len(c.MediaServers) == 0 && (id == "" || id == "emby") {
		return MediaServer{ID: "emby", Type: "emby", URL: c.EmbyURL, APIKey: c.APIKey, SourcePrefix: c.SourcePrefix, SourceMode: c.SourceMode}, true
	}
	for _, server := range configuredMediaServers(c) {
		if server.ID == id || (id == "" && server.ID == "emby") {
			return server, true
		}
	}
	return MediaServer{}, false
}

func hasMediaServerURL(c Config) bool {
	if len(c.MediaServers) == 0 {
		return c.EmbyURL != ""
	}
	for _, server := range c.MediaServers {
		if server.URL != "" {
			return true
		}
	}
	return false
}

func mediaCatalogID(serverID, remoteID string) string {
	return serverID + "::" + remoteID
}

func applyServerIdentity(item *Item, serverID string) {
	item.ServerID = serverID
	item.RemoteID = item.ID
	item.ID = mediaCatalogID(serverID, item.ID)
	if item.ParentID != "" {
		item.ParentID = mediaCatalogID(serverID, item.ParentID)
	}
	if item.LibraryID != "" {
		item.LibraryID = mediaCatalogID(serverID, item.LibraryID)
	}
	if item.SeriesID != "" {
		item.SeriesID = mediaCatalogID(serverID, item.SeriesID)
	}
	if item.SeasonID != "" {
		item.SeasonID = mediaCatalogID(serverID, item.SeasonID)
	}
}

func validMediaServer(server MediaServer) bool {
	if server.ID != "emby" && server.ID != "jellyfin" || server.Type != server.ID {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(server.URL))
	return err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Scheme == "https" || u.Scheme == "http") && len(server.URL) <= 2048 && validArrKey(strings.TrimSpace(server.APIKey)) && (server.SourceMode == "emby" || server.SourceMode == "mount") && strings.HasPrefix(server.SourcePrefix, "/")
}
func Run() {
	a, e := New()
	if e != nil {
		log.Fatal(e)
	}
	go a.notificationWorker()
	go a.downloadNotificationWorker()
	s := &http.Server{Addr: ":8080", Handler: a.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	log.Print("vloader listening on :8080")
	log.Fatal(s.ListenAndServe())
}
func New() (*App, error) {
	a := &App{data: path.Clean(env("DATA_DIR", "/data")), mediaRoot: "/media", origin: env("APP_URL", "http://localhost:8090"), version: env("APP_VERSION", "dev"), sessions: map[string]session{}, flows: map[string]flow{}, attempts: map[string]time.Time{}, wishMetadata: map[string]wishMetadataCache{}, availabilityEmailQueued: map[string]bool{}, notifications: make(chan Wish, 64), downloadNotifications: make(chan downloadNotice, 64), activeDownloads: map[string]*activeDownload{}, client: &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 30 * time.Second, TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 20}, CheckRedirect: func(r *http.Request, v []*http.Request) error { return http.ErrUseLastResponse }}}
	if !path.IsAbs(a.data) || a.data == "/" || a.data == a.mediaRoot || strings.HasPrefix(a.data, a.mediaRoot+"/") || strings.HasPrefix(a.mediaRoot, a.data+"/") {
		return nil, errors.New("DATA_DIR must be an absolute path separate from the /media source mount")
	}
	u, e := url.Parse(a.origin)
	if e != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Path != "" {
		return nil, errors.New("APP_URL must be an origin without trailing slash")
	}
	if e = os.MkdirAll(a.data, 0700); e != nil {
		return nil, e
	}
	a.cfg = Config{EmbyURL: os.Getenv("EMBY_URL"), APIKey: os.Getenv("EMBY_API_KEY"), SourcePrefix: env("SOURCE_PREFIX", "/media"), SourceMode: env("SOURCE_MODE", "emby"), OIDCIssuer: os.Getenv("OIDC_ISSUER"), OIDCClientID: os.Getenv("OIDC_CLIENT_ID"), OIDCClientSecret: os.Getenv("OIDC_CLIENT_SECRET"), OIDCAllowedSubjects: os.Getenv("OIDC_ALLOWED_SUBJECTS"), OIDCAdminSubjects: os.Getenv("OIDC_ADMIN_SUBJECTS"), OIDCGroupsClaim: env("OIDC_GROUPS_CLAIM", "groups"), OIDCAllowedGroups: os.Getenv("OIDC_ALLOWED_GROUPS"), OIDCAdminGroups: os.Getenv("OIDC_ADMIN_GROUPS"), NotifyRequestsEmail: true, NotifyDownloadsEmail: true, NotifyAvailableEmail: true}
	if e := loadState(a.data+"/settings.json", &a.cfg); e != nil {
		return nil, e
	}
	if e := removeLegacySettings(a.data+"/settings.json", a.cfg); e != nil {
		return nil, e
	}
	if a.cfg.SyncIntervalMinutes <= 0 {
		a.cfg.SyncIntervalMinutes = 60
		a.cfg.SyncEnabled = true
	}
	if a.cfg.LatestUpdatesDays <= 0 {
		a.cfg.LatestUpdatesDays = 14
	}
	if e := loadState(a.data+"/catalog.json", &a.catalog); e != nil {
		return nil, e
	}
	if e := loadState(a.data+"/arr-catalog.json", &a.arrCatalog); e != nil {
		return nil, e
	}
	if e := loadState(a.data+"/wishes.json", &a.wishes); e != nil {
		return nil, e
	}
	if e := loadState(a.data+"/download-history.json", &a.downloadHistory); e != nil {
		return nil, e
	}
	historyChanged := false
	for i := range a.downloadHistory {
		if a.downloadHistory[i].ID == "" {
			a.downloadHistory[i].ID = random()
			historyChanged = true
		}
		if a.downloadHistory[i].Status == "" {
			a.downloadHistory[i].Status = "completed"
			historyChanged = true
		}
		if a.downloadHistory[i].FinishedAt.IsZero() {
			a.downloadHistory[i].FinishedAt = a.downloadHistory[i].StartedAt
			historyChanged = true
		}
	}
	if len(a.downloadHistory) > downloadHistoryLimit {
		a.downloadHistory = a.downloadHistory[:downloadHistoryLimit]
		historyChanged = true
	}
	if historyChanged {
		if e := persist(a.data+"/download-history.json", a.downloadHistory); e != nil {
			return nil, fmt.Errorf("migrate download history: %w", e)
		}
	}
	if kept, changed := pruneExpiredWishes(a.wishes, time.Now().UTC()); changed {
		a.wishes = kept
		if e := persist(a.data+"/wishes.json", a.wishes); e != nil {
			return nil, fmt.Errorf("prune expired requests: %w", e)
		}
	}
	a.localAuth = env("LOCAL_AUTH_ENABLED", "true") == "true"
	if a.localAuth {
		p := os.Getenv("ADMIN_PASSWORD")
		if len(p) < 16 {
			return nil, errors.New("ADMIN_PASSWORD must contain at least 16 characters when local authentication is enabled")
		}
		a.password, e = bcrypt.GenerateFromPassword([]byte(p), bcrypt.DefaultCost)
		if e != nil {
			return nil, e
		}
	}
	if e = a.configureOIDC(a.cfg); e != nil {
		return nil, e
	}
	if !a.localAuth && a.oauth == nil {
		return nil, errors.New("enable local authentication or configure OIDC")
	}
	if os.Getenv("VLOADER_DISABLE_SCHEDULER") != "true" {
		go a.scheduler()
	}
	if len(configuredMediaServers(a.cfg)) > 0 && a.catalogNeedsDateRefresh() {
		go a.syncBackground()
	} else if a.arrCatalogNeedsRefresh() {
		go a.syncArrBackground()
	}
	return a, nil
}

func (a *App) catalogNeedsDateRefresh() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, item := range a.catalog.Items {
		if (item.Type == "Movie" || item.Type == "Series") && item.DateCreated.IsZero() {
			return true
		}
	}
	return false
}
func (a *App) scheduler() {
	for {
		c := a.config()
		minutes := c.SyncIntervalMinutes
		if minutes < 5 {
			minutes = 60
		}
		t := time.NewTimer(time.Duration(minutes) * time.Minute)
		<-t.C
		if a.config().SyncEnabled && (len(configuredMediaServers(a.config())) > 0 || hasConfiguredArr(a.config())) {
			a.syncBackground()
		}
	}
}
func (a *App) syncBackground() {
	if !a.syncMu.TryLock() {
		return
	}
	defer a.syncMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if len(configuredMediaServers(a.config())) > 0 {
		if _, status, err := a.runCatalogSync(ctx, "scheduled"); err != nil {
			log.Printf("scheduled sync failed status=%d: %v", status, err)
		}
		return
	}
	if err := a.syncArrCatalog(ctx, a.config()); err != nil {
		log.Printf("scheduled Arr catalog sync failed: %v", err)
	}
}

func (a *App) syncArrBackground() {
	if !a.syncMu.TryLock() {
		return
	}
	defer a.syncMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := a.syncArrCatalog(ctx, a.config()); err != nil {
		log.Printf("scheduled Arr catalog sync failed: %v", err)
	}
}
func (a *App) configureOIDC(c Config) error {
	if issuer := c.OIDCIssuer; issuer != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		provider, e := oidc.NewProvider(ctx, issuer)
		if e != nil {
			log.Print("vloader: OIDC provider discovery failed")
			return errors.New("OIDC discovery failed")
		}
		if c.OIDCClientID == "" || (c.OIDCAllowedSubjects == "" && c.OIDCAllowedGroups == "" && c.OIDCAdminGroups == "") {
			return errors.New("OIDC_CLIENT_ID and at least one allowed subject or group required")
		}
		scopes := []string{oidc.ScopeOpenID, "profile", "email"}
		if c.OIDCAllowedGroups != "" || c.OIDCAdminGroups != "" {
			scopes = append(scopes, "groups")
		}
		a.oauth = &oauth2.Config{ClientID: c.OIDCClientID, ClientSecret: c.OIDCClientSecret, Endpoint: provider.Endpoint(), RedirectURL: a.origin + "/auth/callback", Scopes: scopes}
		a.verifier = provider.Verifier(&oidc.Config{ClientID: a.oauth.ClientID})
	} else {
		a.oauth, a.verifier = nil, nil
	}
	return nil
}
func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, msg string) {
	log.Printf("vloader: request error status=%d reason=%q", status, msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	jsonOut(w, map[string]string{"error": msg})
}

type logResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *logResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *logResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *logResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func requestLogger(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, route := mux.Handler(r)
		if route == "" {
			route = "unmatched route"
		}
		started := time.Now()
		tracked := &logResponseWriter{ResponseWriter: w}
		next.ServeHTTP(tracked, r)
		status := tracked.status
		if status == 0 {
			status = http.StatusOK
		}
		// Avoid logging routine image traffic, static assets, health probes and
		// polling. Log failures and state-changing/download operations instead.
		if status >= 400 || strings.HasPrefix(route, "POST /api/") ||
			strings.HasPrefix(route, "POST /auth/") || route == "GET /api/download/{id}" {
			log.Printf("vloader: http request method=%s route=%q status=%d duration=%s", r.Method, route, status, time.Since(started).Round(time.Millisecond))
		}
	})
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		fail(w, 400, "Invalid input")
		return false
	}
	return true
}
func (a *App) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { jsonOut(w, map[string]string{"status": "ok"}) })
	m.HandleFunc("GET /api/session", a.me)
	m.HandleFunc("GET /api/version", a.versionStatus)
	m.HandleFunc("POST /auth/login", a.login)
	m.HandleFunc("POST /auth/logout", a.logout)
	m.HandleFunc("GET /auth/oidc", a.oidcStart)
	m.HandleFunc("GET /auth/callback", a.oidcCallback)
	m.Handle("GET /api/catalog", a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.RLock()
		defer a.mu.RUnlock()
		jsonOut(w, catalogForViewer(a.catalog, a.cfg, a.role(r) == "admin"))
	})))
	m.Handle("GET /api/wishes", a.guard(http.HandlerFunc(a.listWishes)))
	m.Handle("GET /api/admin/wishes", a.adminGuard(http.HandlerFunc(a.listAdminWishes)))
	m.Handle("GET /api/admin/downloads", a.adminGuard(http.HandlerFunc(a.listActiveDownloads)))
	m.Handle("GET /api/admin/download-history", a.adminGuard(http.HandlerFunc(a.listDownloadHistory)))
	m.Handle("POST /api/admin/download-history/{id}/delete", a.adminGuard(http.HandlerFunc(a.deleteDownloadHistory)))
	m.Handle("GET /api/wishes/search", a.guard(http.HandlerFunc(a.searchWishes)))
	m.Handle("GET /api/request-image", a.guard(http.HandlerFunc(a.requestImage)))
	m.Handle("GET /api/settings/automation/roots", a.adminGuard(http.HandlerFunc(a.automationRoots)))
	m.Handle("GET /api/settings/automation/options", a.adminGuard(http.HandlerFunc(a.automationOptions)))
	m.Handle("POST /api/wishes", a.guard(http.HandlerFunc(a.createWish)))
	m.Handle("GET /api/wishes/{id}/metadata", a.guard(http.HandlerFunc(a.getWishMetadata)))
	m.Handle("POST /api/wishes/{id}", a.adminGuard(http.HandlerFunc(a.updateWish)))
	m.Handle("POST /api/wishes/{id}/cancel", a.guard(http.HandlerFunc(a.cancelWish)))
	m.Handle("POST /api/wishes/{id}/remove", a.guard(http.HandlerFunc(a.deleteOwnWish)))
	m.Handle("POST /api/wishes/{id}/delete", a.adminGuard(http.HandlerFunc(a.deleteWish)))
	m.Handle("GET /api/settings", a.adminGuard(http.HandlerFunc(a.settings)))
	m.Handle("POST /api/settings", a.adminGuard(http.HandlerFunc(a.saveSettings)))
	m.Handle("POST /api/settings/media-servers", a.adminGuard(http.HandlerFunc(a.saveMediaServers)))
	m.Handle("POST /api/settings/dashboard", a.adminGuard(http.HandlerFunc(a.saveDashboardSettings)))
	m.Handle("POST /api/settings/notifications", a.adminGuard(http.HandlerFunc(a.saveNotificationSettings)))
	m.Handle("POST /api/settings/automation", a.adminGuard(http.HandlerFunc(a.saveAutomationSettings)))
	m.Handle("POST /api/settings/sync-key", a.adminGuard(http.HandlerFunc(a.createSyncAPIKey)))
	m.Handle("POST /api/settings/sync-key/revoke", a.adminGuard(http.HandlerFunc(a.revokeSyncAPIKey)))
	m.Handle("POST /api/settings/notifications/test", a.adminGuard(http.HandlerFunc(a.testNotificationSettings)))
	m.Handle("POST /api/settings/notifications/slack/test", a.adminGuard(http.HandlerFunc(a.testSlackNotificationSettings)))
	m.Handle("POST /api/sync", a.adminGuard(http.HandlerFunc(a.syncCatalog)))
	m.HandleFunc("POST /api/external/sync", a.externalSync)
	m.Handle("GET /api/images/{id}/{kind}", a.guard(http.HandlerFunc(a.image)))
	m.Handle("GET /api/download/{id}", a.guard(http.HandlerFunc(a.download)))
	sub, _ := fs.Sub(assets, "web")
	m.Handle("/", http.FileServer(http.FS(sub)))
	secure := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self'; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")
		machineSync := r.Method == http.MethodPost && r.URL.Path == "/api/external/sync"
		if r.Method != "GET" && r.Method != "HEAD" && !machineSync && r.Header.Get("Origin") != a.origin {
			fail(w, 403, "Invalid request origin")
			return
		}
		m.ServeHTTP(w, r)
	})
	return requestLogger(m, secure)
}
func (a *App) versionStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/TheTaran/vloader/releases/latest", nil)
	if err != nil {
		jsonOut(w, map[string]any{"currentVersion": a.version, "available": false})
		return
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "vloader-version-check")
	res, err := a.client.Do(req)
	if err != nil {
		jsonOut(w, map[string]any{"currentVersion": a.version, "available": false})
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		jsonOut(w, map[string]any{"currentVersion": a.version, "available": false})
		return
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&release); err != nil || release.TagName == "" {
		jsonOut(w, map[string]any{"currentVersion": a.version, "available": false})
		return
	}
	normalize := func(v string) string { return strings.TrimPrefix(strings.TrimSpace(v), "v") }
	jsonOut(w, map[string]any{
		"currentVersion":  a.version,
		"latestVersion":   release.TagName,
		"available":       true,
		"updateAvailable": normalize(a.version) != normalize(release.TagName),
	})
}
func (a *App) user(r *http.Request) string {
	c, e := r.Cookie("vloader_session")
	if e != nil {
		return ""
	}
	a.mu.RLock()
	s := a.sessions[c.Value]
	a.mu.RUnlock()
	if time.Now().After(s.Expiry) {
		return ""
	}
	return s.User
}
func (a *App) displayNameForUser(user string) string {
	if user == "" {
		return ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, s := range a.sessions {
		if s.User == user && time.Now().Before(s.Expiry) && s.DisplayName != "" {
			return s.DisplayName
		}
	}
	return user
}
func (a *App) emailForUser(user string) string {
	if user == "" {
		return ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	var email string
	var latestExpiry time.Time
	for _, s := range a.sessions {
		if s.User == user && time.Now().Before(s.Expiry) && validEmail(s.Email) && s.Expiry.After(latestExpiry) {
			email, latestExpiry = s.Email, s.Expiry
		}
	}
	return email
}
func (a *App) role(r *http.Request) string {
	c, e := r.Cookie("vloader_session")
	if e != nil {
		return ""
	}
	a.mu.RLock()
	s := a.sessions[c.Value]
	a.mu.RUnlock()
	if time.Now().After(s.Expiry) {
		return ""
	}
	role, _ := sessionRoles.Load(c.Value)
	if role == nil {
		return "admin"
	}
	return role.(string)
}
func (a *App) guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.user(r) == "" {
			fail(w, 401, "Sign-in required")
			return
		}
		h.ServeHTTP(w, r)
	})
}
func (a *App) adminGuard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.user(r) == "" {
			fail(w, 401, "Sign-in required")
			return
		}
		if a.role(r) != "admin" {
			fail(w, 403, "Administrator access required")
			return
		}
		h.ServeHTTP(w, r)
	})
}
func (a *App) me(w http.ResponseWriter, r *http.Request) {
	user := a.user(r)
	name := a.displayNameForUser(user)
	c := a.config()
	jsonOut(w, map[string]any{"user": name, "role": a.role(r), "admin": a.role(r) == "admin", "oidc": a.oauth != nil, "localAuth": a.localAuth, "requesterEmailAvailable": a.emailForUser(user) != "", "latestUpdatesDays": c.LatestUpdatesDays, "embyConfigured": hasMediaServerURL(c)})
}
func (a *App) issue(w http.ResponseWriter, r *http.Request, user, role, displayName, email string) bool {
	a.mu.Lock()
	for k, s := range a.sessions {
		if time.Now().After(s.Expiry) {
			delete(a.sessions, k)
		}
	}
	if len(a.sessions) >= 1000 {
		a.mu.Unlock()
		fail(w, 503, "Too many sessions")
		return false
	}
	if c, e := r.Cookie("vloader_session"); e == nil {
		delete(a.sessions, c.Value)
	}
	key := random()
	if strings.TrimSpace(displayName) == "" {
		displayName = user
	}
	if !validEmail(email) {
		email = ""
	}
	a.sessions[key] = session{User: user, DisplayName: displayName, Email: email, Expiry: time.Now().Add(12 * time.Hour)}
	var notices []Wish
	if email != "" {
		previous := append([]Wish(nil), a.wishes...)
		changed := false
		for i := range a.wishes {
			wish := &a.wishes[i]
			if wish.Requester == user && wish.RequesterEmail != email && (wish.Status == "pending" || wish.Status == "approved" || wish.Status == "available" && !wish.AvailabilityEmailSent) {
				wish.RequesterEmail = email
				changed = true
			}
		}
		if changed {
			if err := a.persistWishesLocked(); err != nil {
				a.wishes = previous
			} else {
				for _, wish := range a.wishes {
					if wish.Requester == user && wish.Status == "available" && !wish.AvailabilityEmailSent && !a.availabilityEmailQueued[wish.ID] {
						a.availabilityEmailQueued[wish.ID] = true
						notices = append(notices, wish)
					}
				}
			}
		}
	}
	sessionRoles.Store(key, role)
	a.mu.Unlock()
	for _, notice := range notices {
		a.enqueueAvailabilityNotice(notice)
	}
	http.SetCookie(w, &http.Cookie{Name: "vloader_session", Value: key, Path: "/", HttpOnly: true, Secure: strings.HasPrefix(a.origin, "https:"), SameSite: http.SameSiteLaxMode, MaxAge: 43200})
	return true
}
func (a *App) login(w http.ResponseWriter, r *http.Request) {
	if !a.localAuth {
		log.Print("vloader: auth event=local_login outcome=denied reason=disabled")
		fail(w, 404, "Local authentication is disabled")
		return
	}
	var in struct{ Username, Password string }
	if !decode(w, r, &in) {
		return
	}
	a.mu.Lock()
	until := a.attempts["local"]
	if time.Now().Before(until) {
		a.mu.Unlock()
		log.Print("vloader: auth event=local_login outcome=denied reason=rate_limited")
		fail(w, 429, "Please wait a moment")
		return
	}
	a.attempts["local"] = time.Now().Add(time.Second)
	a.mu.Unlock()
	e := bcrypt.CompareHashAndPassword(a.password, []byte(in.Password))
	if e != nil || subtle.ConstantTimeCompare([]byte(in.Username), []byte(env("ADMIN_USERNAME", "admin"))) != 1 {
		log.Print("vloader: auth event=local_login outcome=failed reason=invalid_credentials")
		fail(w, 401, "Sign-in failed")
		return
	}
	if !a.issue(w, r, in.Username, "admin", "", "") {
		return
	}
	log.Print("vloader: auth event=local_login outcome=success role=admin")
	jsonOut(w, map[string]bool{"ok": true})
}
func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if c, e := r.Cookie("vloader_session"); e == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
	log.Print("vloader: auth event=logout outcome=success")
	http.SetCookie(w, &http.Cookie{Name: "vloader_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(a.origin, "https:"), SameSite: http.SameSiteLaxMode})
	jsonOut(w, map[string]bool{"ok": true})
}
func (a *App) oidcStart(w http.ResponseWriter, r *http.Request) {
	if a.oauth == nil {
		fail(w, 404, "OIDC not configured")
		return
	}
	state, nonce, v := random(), random(), oauth2.GenerateVerifier()
	a.mu.Lock()
	for k, f := range a.flows {
		if time.Now().After(f.Expiry) {
			delete(a.flows, k)
		}
	}
	if len(a.flows) >= 1000 {
		a.mu.Unlock()
		fail(w, 429, "Please try again later")
		return
	}
	a.flows[state] = flow{nonce, v, time.Now().Add(5 * time.Minute)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "oidc_state", Value: state, Path: "/auth", MaxAge: 300, HttpOnly: true, Secure: strings.HasPrefix(a.origin, "https:"), SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, a.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(v)), 302)
}

func oidcClaimValues(raw json.RawMessage) []string {
	var values []string
	if len(raw) == 0 {
		return values
	}
	if err := json.Unmarshal(raw, &values); err == nil {
		return values
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil && single != "" {
		return []string{single}
	}
	return values
}

func oidcDisplayName(claims map[string]json.RawMessage, subject string) string {
	for _, key := range []string{"display_name", "name"} {
		var value string
		if json.Unmarshal(claims[key], &value) == nil && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return subject
}

func oidcVerifiedEmail(claims map[string]json.RawMessage) string {
	var verified bool
	if json.Unmarshal(claims["email_verified"], &verified) != nil || !verified {
		return ""
	}
	var email string
	if json.Unmarshal(claims["email"], &email) != nil {
		return ""
	}
	email = strings.TrimSpace(email)
	if !validEmail(email) {
		return ""
	}
	return email
}

func hasExactCSVValue(csv, value string) bool {
	for _, candidate := range strings.Split(csv, ",") {
		if candidate = strings.TrimSpace(candidate); candidate != "" && candidate == value {
			return true
		}
	}
	return false
}

func hasAnyCSVValue(csv string, values []string) bool {
	for _, value := range values {
		if hasExactCSVValue(csv, value) {
			return true
		}
	}
	return false
}

func (a *App) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if a.oauth == nil {
		fail(w, 404, "OIDC not configured")
		return
	}
	state := r.URL.Query().Get("state")
	c, e := r.Cookie("oidc_state")
	if e != nil || state == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		fail(w, 403, "Invalid sign-in request")
		return
	}
	a.mu.Lock()
	f, ok := a.flows[state]
	delete(a.flows, state)
	a.mu.Unlock()
	if !ok || time.Now().After(f.Expiry) {
		fail(w, 403, "Sign-in request expired")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	tok, e := a.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(f.Verifier))
	if e != nil {
		log.Print("vloader: OIDC authorization code exchange failed")
		log.Print("vloader: auth event=oidc_login outcome=failed reason=code_exchange")
		fail(w, 401, "OIDC sign-in failed")
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	id, e := a.verifier.Verify(ctx, raw)
	if e != nil {
		log.Print("vloader: OIDC ID token verification failed")
		log.Print("vloader: auth event=oidc_login outcome=failed reason=token_verification")
		fail(w, 401, "Invalid ID token")
		return
	}
	if id.Nonce != f.Nonce {
		log.Print("vloader: OIDC ID token nonce mismatch")
		log.Print("vloader: auth event=oidc_login outcome=failed reason=nonce_mismatch")
		fail(w, 401, "Invalid ID token")
		return
	}
	cfg := a.config()
	claimName := strings.TrimSpace(cfg.OIDCGroupsClaim)
	if claimName == "" {
		claimName = "groups"
	}
	var tokenClaims map[string]json.RawMessage
	if e := id.Claims(&tokenClaims); e != nil {
		log.Print("vloader: OIDC ID token claims could not be decoded")
		log.Print("vloader: auth event=oidc_login outcome=failed reason=invalid_claims")
		fail(w, 401, "Invalid ID token")
		return
	}
	groups := oidcClaimValues(tokenClaims[claimName])
	allowed := hasExactCSVValue(cfg.OIDCAllowedSubjects, id.Subject) ||
		hasAnyCSVValue(cfg.OIDCAllowedGroups, groups) ||
		hasAnyCSVValue(cfg.OIDCAdminGroups, groups)
	if !allowed {
		log.Print("vloader: auth event=oidc_login outcome=denied reason=not_allowlisted")
		fail(w, 403, "Account not authorized")
		return
	}
	role := "user"
	if hasExactCSVValue(cfg.OIDCAdminSubjects, id.Subject) || hasAnyCSVValue(cfg.OIDCAdminGroups, groups) {
		role = "admin"
	}
	if !a.issue(w, r, id.Subject, role, oidcDisplayName(tokenClaims, id.Subject), oidcVerifiedEmail(tokenClaims)) {
		return
	}
	log.Printf("vloader: auth event=oidc_login outcome=success role=%s", role)
	http.Redirect(w, r, "/", 303)
}
func (a *App) config() Config { a.mu.RLock(); defer a.mu.RUnlock(); return a.cfg }
func (a *App) settings(w http.ResponseWriter, r *http.Request) {
	c := a.config()
	servers := c.MediaServers
	if len(servers) == 0 {
		servers = []MediaServer{{ID: "emby", Type: "emby", URL: c.EmbyURL, APIKey: c.APIKey, SourcePrefix: c.SourcePrefix, SourceMode: c.SourceMode}, {ID: "jellyfin", Type: "jellyfin", SourceMode: "emby", SourcePrefix: "/media"}}
	}
	publicServers := make([]map[string]any, 0, len(servers))
	for _, server := range servers {
		publicServers = append(publicServers, map[string]any{"id": server.ID, "type": server.Type, "url": server.URL, "sourcePrefix": server.SourcePrefix, "sourceMode": server.SourceMode, "hasAPIKey": server.APIKey != ""})
	}
	claim := c.OIDCGroupsClaim
	if claim == "" {
		claim = "groups"
	}
	jsonOut(w, map[string]any{"EmbyURL": c.EmbyURL, "HasAPIKey": c.APIKey != "", "SourcePrefix": c.SourcePrefix, "SourceMode": c.SourceMode, "MediaServers": publicServers, "HiddenAllContentLibraries": c.HiddenAllContentLibraries, "OIDCIssuer": c.OIDCIssuer, "OIDCClientID": c.OIDCClientID, "OIDCAllowedSubjects": c.OIDCAllowedSubjects, "OIDCAdminSubjects": c.OIDCAdminSubjects, "OIDCGroupsClaim": claim, "OIDCAllowedGroups": c.OIDCAllowedGroups, "OIDCAdminGroups": c.OIDCAdminGroups, "HasOIDCClientSecret": c.OIDCClientSecret != "", "OIDC": a.oauth != nil, "OIDCCallbackURL": strings.TrimRight(a.origin, "/") + "/auth/callback", "LocalAuth": a.localAuth, "SyncEnabled": c.SyncEnabled, "SyncIntervalMinutes": c.SyncIntervalMinutes, "LatestUpdatesDays": c.LatestUpdatesDays, "AdminEmail": c.AdminEmail, "SMTPHost": c.SMTPHost, "SMTPPort": c.SMTPPort, "SMTPDisableTLS": c.SMTPDisableTLS, "SMTPUsername": c.SMTPUsername, "SMTPFrom": c.SMTPFrom, "HasSMTPPassword": c.SMTPPassword != "", "HasSlackWebhook": c.SlackWebhookURL != "", "NotifyRequestsEmail": c.NotifyRequestsEmail, "NotifyRequestsSlack": c.NotifyRequestsSlack, "NotifyDownloadsEmail": c.NotifyDownloadsEmail, "NotifyDownloadsSlack": c.NotifyDownloadsSlack, "NotifyAvailableEmail": c.NotifyAvailableEmail, "NotifyAvailableSlack": c.NotifyAvailableSlack, "RadarrURL": c.RadarrURL, "HasRadarrAPIKey": c.RadarrAPIKey != "", "SonarrURL": c.SonarrURL, "HasSonarrAPIKey": c.SonarrAPIKey != "", "HasSyncAPIKey": c.SyncAPIKeyHash != ""})
}

func syncAPIKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (a *App) saveSyncAPIKeyHash(hash string) error {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	c := a.config()
	c.SyncAPIKeyHash = hash
	if err := persist(a.data+"/settings.json", c); err != nil {
		return err
	}
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	return nil
}

func (a *App) createSyncAPIKey(w http.ResponseWriter, r *http.Request) {
	key := random()
	if err := a.saveSyncAPIKeyHash(syncAPIKeyHash(key)); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to save sync API key")
		return
	}
	jsonOut(w, map[string]string{"apiKey": key})
}

func (a *App) revokeSyncAPIKey(w http.ResponseWriter, r *http.Request) {
	if err := a.saveSyncAPIKeyHash(""); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to revoke sync API key")
		return
	}
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) validSyncAPIKey(r *http.Request) bool {
	key := strings.TrimSpace(r.Header.Get("X-Api-Key"))
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); key == "" && strings.HasPrefix(auth, "Bearer ") {
		key = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	expected := a.config().SyncAPIKeyHash
	if key == "" || len(key) > 512 || expected == "" {
		return false
	}
	actual := syncAPIKeyHash(key)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

func validateArrURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Scheme == "http" || u.Scheme == "https") && len(raw) <= 2048
}

func validArrKey(value string) bool {
	return len(value) <= 512 && !strings.ContainsAny(value, "\r\n \t")
}

func (a *App) saveAutomationSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RadarrURL        string `json:"RadarrURL"`
		RadarrAPIKey     string `json:"RadarrAPIKey"`
		RadarrRootFolder string `json:"RadarrRootFolder"`
		RadarrQualityID  int    `json:"RadarrQualityID"`
		SonarrURL        string `json:"SonarrURL"`
		SonarrAPIKey     string `json:"SonarrAPIKey"`
		SonarrRootFolder string `json:"SonarrRootFolder"`
		SonarrQualityID  int    `json:"SonarrQualityID"`
		// Accept this field from older cached browser code, then ignore it.
		SonarrLanguageID int `json:"SonarrLanguageID"`
	}
	if !decode(w, r, &in) {
		return
	}
	in.RadarrURL, in.RadarrAPIKey = strings.TrimSpace(in.RadarrURL), strings.TrimSpace(in.RadarrAPIKey)
	in.SonarrURL, in.SonarrAPIKey = strings.TrimSpace(in.SonarrURL), strings.TrimSpace(in.SonarrAPIKey)
	old := a.config()
	if !validateArrURL(in.RadarrURL) || !validateArrURL(in.SonarrURL) || !validArrKey(in.RadarrAPIKey) || !validArrKey(in.SonarrAPIKey) {
		fail(w, http.StatusBadRequest, "Enter valid Radarr and Sonarr URLs and API keys")
		return
	}
	if in.RadarrURL != "" && in.RadarrURL == old.RadarrURL && in.RadarrAPIKey == "" {
		in.RadarrAPIKey = old.RadarrAPIKey
	}
	if in.SonarrURL != "" && in.SonarrURL == old.SonarrURL && in.SonarrAPIKey == "" {
		in.SonarrAPIKey = old.SonarrAPIKey
	}
	if in.RadarrURL != "" && in.RadarrAPIKey == "" || in.SonarrURL != "" && in.SonarrAPIKey == "" {
		fail(w, http.StatusBadRequest, "An API key is required when Radarr or Sonarr is enabled")
		return
	}
	a.syncMu.Lock()
	c := old
	c.RadarrURL, c.RadarrAPIKey = in.RadarrURL, in.RadarrAPIKey
	c.SonarrURL, c.SonarrAPIKey = in.SonarrURL, in.SonarrAPIKey
	if err := persist(a.data+"/settings.json", c); err != nil {
		a.syncMu.Unlock()
		fail(w, http.StatusInternalServerError, "Failed to save automation settings")
		return
	}
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	a.syncMu.Unlock()
	go a.syncArrBackground()
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) saveDashboardSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		LatestUpdatesDays         int      `json:"LatestUpdatesDays"`
		HiddenAllContentLibraries []string `json:"HiddenAllContentLibraries"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.LatestUpdatesDays < 1 || in.LatestUpdatesDays > 365 {
		fail(w, http.StatusBadRequest, "Latest updates period must be between 1 and 365 days")
		return
	}
	if len(in.HiddenAllContentLibraries) > 100 {
		fail(w, http.StatusBadRequest, "Too many hidden libraries")
		return
	}
	a.mu.RLock()
	knownLibraries := make(map[string]bool, len(a.catalog.Libraries))
	for _, library := range a.catalog.Libraries {
		knownLibraries[library.ID] = true
	}
	a.mu.RUnlock()
	hidden := make([]string, 0, len(in.HiddenAllContentLibraries))
	seen := map[string]bool{}
	for _, id := range in.HiddenAllContentLibraries {
		if !knownLibraries[id] || seen[id] {
			fail(w, http.StatusBadRequest, "Select libraries from the synchronized catalog")
			return
		}
		seen[id] = true
		hidden = append(hidden, id)
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	c := a.config()
	c.LatestUpdatesDays = in.LatestUpdatesDays
	c.HiddenAllContentLibraries = hidden
	if err := persist(a.data+"/settings.json", c); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to save dashboard settings")
		return
	}
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) saveNotificationSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AdminEmail           string `json:"AdminEmail"`
		SMTPHost             string `json:"SMTPHost"`
		SMTPPort             int    `json:"SMTPPort"`
		SMTPDisableTLS       bool   `json:"SMTPDisableTLS"`
		SMTPUsername         string `json:"SMTPUsername"`
		SMTPPassword         string `json:"SMTPPassword"`
		SMTPFrom             string `json:"SMTPFrom"`
		SlackWebhookURL      string `json:"SlackWebhookURL"`
		ClearSlackWebhook    bool   `json:"ClearSlackWebhook"`
		NotifyRequestsEmail  bool   `json:"NotifyRequestsEmail"`
		NotifyRequestsSlack  bool   `json:"NotifyRequestsSlack"`
		NotifyDownloadsEmail bool   `json:"NotifyDownloadsEmail"`
		NotifyDownloadsSlack bool   `json:"NotifyDownloadsSlack"`
		NotifyAvailableEmail bool   `json:"NotifyAvailableEmail"`
		NotifyAvailableSlack bool   `json:"NotifyAvailableSlack"`
	}
	if !decode(w, r, &in) {
		return
	}
	in.AdminEmail = strings.TrimSpace(in.AdminEmail)
	in.SMTPHost = strings.TrimSpace(in.SMTPHost)
	in.SMTPUsername = strings.TrimSpace(in.SMTPUsername)
	in.SMTPFrom = strings.TrimSpace(in.SMTPFrom)
	in.SlackWebhookURL = strings.TrimSpace(in.SlackWebhookURL)
	if strings.ContainsAny(in.SMTPUsername, "\r\n") || strings.ContainsAny(in.SMTPPassword, "\r\n") || !validSlackWebhook(in.SlackWebhookURL) {
		fail(w, http.StatusBadRequest, "Enter valid notification settings")
		return
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	c := a.config()
	if in.SMTPPassword == "" {
		in.SMTPPassword = c.SMTPPassword
	}
	if in.SMTPUsername != "" && in.SMTPPassword == "" {
		fail(w, http.StatusBadRequest, "Enter the SMTP password when SMTP authentication is enabled")
		return
	}
	emailSelected := in.NotifyRequestsEmail || in.NotifyDownloadsEmail || in.NotifyAvailableEmail
	if emailSelected && (in.AdminEmail == "" || !validEmail(in.AdminEmail) || in.SMTPHost == "" || strings.ContainsAny(in.SMTPHost, " /\\\r\n:@") || in.SMTPPort < 1 || in.SMTPPort > 65535 || !validEmail(in.SMTPFrom)) {
		fail(w, http.StatusBadRequest, "Complete the email settings for the selected email notifications")
		return
	}
	if in.ClearSlackWebhook {
		in.SlackWebhookURL = ""
	} else if in.SlackWebhookURL == "" {
		in.SlackWebhookURL = c.SlackWebhookURL
	}
	slackSelected := in.NotifyRequestsSlack || in.NotifyDownloadsSlack || in.NotifyAvailableSlack
	if slackSelected && in.SlackWebhookURL == "" {
		fail(w, http.StatusBadRequest, "Enter a Slack Incoming Webhook URL for the selected Slack notifications")
		return
	}
	c.AdminEmail, c.SMTPHost, c.SMTPPort, c.SMTPDisableTLS = in.AdminEmail, in.SMTPHost, in.SMTPPort, in.SMTPDisableTLS
	c.SMTPUsername, c.SMTPPassword, c.SMTPFrom = in.SMTPUsername, in.SMTPPassword, in.SMTPFrom
	c.SlackWebhookURL = in.SlackWebhookURL
	c.NotifyRequestsEmail, c.NotifyRequestsSlack = in.NotifyRequestsEmail, in.NotifyRequestsSlack
	c.NotifyDownloadsEmail, c.NotifyDownloadsSlack = in.NotifyDownloadsEmail, in.NotifyDownloadsSlack
	c.NotifyAvailableEmail, c.NotifyAvailableSlack = in.NotifyAvailableEmail, in.NotifyAvailableSlack
	if err := persist(a.data+"/settings.json", c); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to save notification settings")
		return
	}
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	jsonOut(w, map[string]bool{"ok": true})
}

func validSlackWebhook(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == "hooks.slack.com" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && strings.HasPrefix(u.EscapedPath(), "/services/") && len(raw) <= 2048
}

func (a *App) testNotificationSettings(w http.ResponseWriter, r *http.Request) {
	c := a.config()
	if c.AdminEmail == "" || c.SMTPHost == "" || c.SMTPPort < 1 || c.SMTPFrom == "" || (c.SMTPUsername != "" && c.SMTPPassword == "") {
		fail(w, http.StatusBadRequest, "Save complete email notification settings before sending a test")
		return
	}
	if err := sendTestEmail(c); err != nil {
		log.Printf("vloader: SMTP test email failed host=%q: %v", c.SMTPHost, err)
		fail(w, http.StatusBadGateway, "Test email failed; check the SMTP settings and vloader logs")
		return
	}
	log.Printf("vloader: SMTP test email sent successfully")
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) testSlackNotificationSettings(w http.ResponseWriter, r *http.Request) {
	c := a.config()
	if c.SlackWebhookURL == "" {
		fail(w, http.StatusBadRequest, "Save a Slack Incoming Webhook URL before sending a test")
		return
	}
	if err := sendSlackMessage(c, "vloader Slack notifications are working."); err != nil {
		log.Printf("vloader: Slack test notification failed: %s", redactSlackWebhookError(err.Error(), c.SlackWebhookURL))
		fail(w, http.StatusBadGateway, "Slack test failed; check the webhook URL and vloader logs")
		return
	}
	log.Printf("vloader: Slack test notification sent successfully")
	jsonOut(w, map[string]bool{"ok": true})
}

func validEmail(value string) bool {
	addr, err := mail.ParseAddress(value)
	return err == nil && addr.Address == value
}
func persist(file string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		log.Printf("vloader: unable to encode persisted state file=%s: %v", path.Base(file), e)
		return e
	}
	tmp := file + ".tmp"
	if e = os.WriteFile(tmp, b, 0600); e != nil {
		log.Printf("vloader: unable to write persisted state file=%s: %v", path.Base(file), e)
		return e
	}
	if e = os.Rename(tmp, file); e != nil {
		log.Printf("vloader: unable to replace persisted state file=%s: %v", path.Base(file), e)
		return e
	}
	return nil
}

func loadState(file string, dst any) error {
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read persisted state file %s: %w", path.Base(file), err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("decode persisted state file %s: %w", path.Base(file), err)
	}
	return nil
}

func removeLegacySettings(file string, cfg Config) error {
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read persisted state file %s for migration: %w", path.Base(file), err)
	}
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(b, &stored); err != nil {
		return fmt.Errorf("decode persisted state file %s for migration: %w", path.Base(file), err)
	}
	legacy := []string{"RadarrRootFolder", "RadarrQualityID", "SonarrRootFolder", "SonarrQualityID", "SonarrLanguageID", "TMDBAPIKey", "TVDBAPIKey", "TVDBPIN"}
	for _, key := range legacy {
		if _, exists := stored[key]; exists {
			log.Printf("vloader: removing obsolete setting %s", key)
			return persist(file, cfg)
		}
	}
	return nil
}

func (a *App) saveMediaServers(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MediaServers        []MediaServer `json:"mediaServers"`
		SyncEnabled         bool          `json:"syncEnabled"`
		SyncIntervalMinutes int           `json:"syncIntervalMinutes"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.MediaServers) == 0 || len(in.MediaServers) > 2 || in.SyncIntervalMinutes < 5 || in.SyncIntervalMinutes > 10080 {
		fail(w, http.StatusBadRequest, "Enter valid media server and sync settings")
		return
	}
	old := a.config()
	oldServers := map[string]MediaServer{}
	for _, server := range old.MediaServers {
		oldServers[server.ID] = server
	}
	if len(oldServers) == 0 && old.EmbyURL != "" {
		oldServers["emby"] = MediaServer{ID: "emby", Type: "emby", URL: old.EmbyURL, APIKey: old.APIKey, SourcePrefix: old.SourcePrefix, SourceMode: old.SourceMode}
	}
	seen := map[string]bool{}
	servers := make([]MediaServer, 0, len(in.MediaServers))
	for _, server := range in.MediaServers {
		server.ID, server.Type = strings.TrimSpace(server.ID), strings.TrimSpace(server.Type)
		server.URL, server.APIKey = strings.TrimSpace(server.URL), strings.TrimSpace(server.APIKey)
		server.SourcePrefix, server.SourceMode = strings.TrimSpace(server.SourcePrefix), strings.TrimSpace(server.SourceMode)
		if seen[server.ID] || (server.ID != "emby" && server.ID != "jellyfin") || server.Type != server.ID {
			fail(w, http.StatusBadRequest, "Media server types must be Emby or Jellyfin")
			return
		}
		seen[server.ID] = true
		if server.URL == "" {
			server.APIKey = ""
			if server.SourceMode == "" {
				server.SourceMode = "emby"
			}
			if server.SourcePrefix == "" {
				server.SourcePrefix = "/media"
			}
			servers = append(servers, server)
			continue
		}
		if server.APIKey == "" && oldServers[server.ID].URL == server.URL {
			server.APIKey = oldServers[server.ID].APIKey
		}
		if !validMediaServer(server) || server.APIKey == "" {
			fail(w, http.StatusBadRequest, "Enter a valid URL, API key and download source for each enabled server")
			return
		}
		servers = append(servers, server)
	}
	if !seen["emby"] || !seen["jellyfin"] {
		fail(w, http.StatusBadRequest, "Configure both Emby and Jellyfin entries")
		return
	}
	c := old
	c.MediaServers, c.SyncEnabled, c.SyncIntervalMinutes = servers, in.SyncEnabled, in.SyncIntervalMinutes
	for _, server := range servers {
		if server.ID == "emby" {
			c.EmbyURL, c.APIKey, c.SourcePrefix, c.SourceMode = server.URL, server.APIKey, server.SourcePrefix, server.SourceMode
		}
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if err := persist(a.data+"/settings.json", c); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to save media server settings")
		return
	}
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	if len(configuredMediaServers(c)) > 0 {
		go a.syncBackground()
	}
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) saveSettings(w http.ResponseWriter, r *http.Request) {
	var c Config
	if !decode(w, r, &c) {
		return
	}
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	old := a.config()
	if c.UpdateOIDC {
		// Authentication has its own form; do not make it depend on Emby/source
		// values sent by the browser. Preserve those settings exactly as stored.
		c.EmbyURL, c.APIKey, c.SourceMode, c.SourcePrefix = old.EmbyURL, old.APIKey, old.SourceMode, old.SourcePrefix
		c.SyncEnabled, c.SyncIntervalMinutes = old.SyncEnabled, old.SyncIntervalMinutes
	} else {
		u, err := url.Parse(c.EmbyURL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || (c.SourceMode != "emby" && c.SourceMode != "mount") || !strings.HasPrefix(c.SourcePrefix, "/") {
			fail(w, 400, "Invalid URL, source path or transfer mode")
			return
		}
	}
	if c.SyncIntervalMinutes == 0 {
		c.SyncIntervalMinutes = old.SyncIntervalMinutes
	}
	if c.SyncIntervalMinutes == 0 {
		c.SyncIntervalMinutes = 60
	}
	c.LatestUpdatesDays = old.LatestUpdatesDays
	if c.SyncIntervalMinutes < 5 || c.SyncIntervalMinutes > 10080 {
		fail(w, 400, "Sync interval must be between 5 minutes and 7 days")
		return
	}
	if !c.UpdateOIDC {
		c.OIDCIssuer, c.OIDCClientID, c.OIDCClientSecret, c.OIDCAllowedSubjects, c.OIDCAdminSubjects = old.OIDCIssuer, old.OIDCClientID, old.OIDCClientSecret, old.OIDCAllowedSubjects, old.OIDCAdminSubjects
		c.OIDCGroupsClaim, c.OIDCAllowedGroups, c.OIDCAdminGroups = old.OIDCGroupsClaim, old.OIDCAllowedGroups, old.OIDCAdminGroups
	}
	// Admin subject IDs remain environment-managed; the GUI edits group-based roles.
	c.OIDCAdminSubjects = old.OIDCAdminSubjects
	// Notifications are edited through their own admin-only form and must survive
	// saves from the connection and authentication forms.
	c.AdminEmail, c.SMTPHost, c.SMTPPort, c.SMTPDisableTLS = old.AdminEmail, old.SMTPHost, old.SMTPPort, old.SMTPDisableTLS
	c.SMTPUsername, c.SMTPPassword, c.SMTPFrom = old.SMTPUsername, old.SMTPPassword, old.SMTPFrom
	c.RadarrURL, c.RadarrAPIKey = old.RadarrURL, old.RadarrAPIKey
	c.SonarrURL, c.SonarrAPIKey = old.SonarrURL, old.SonarrAPIKey
	c.SyncAPIKeyHash = old.SyncAPIKeyHash
	if !c.UpdateOIDC && c.APIKey == "" {
		if c.EmbyURL != old.EmbyURL {
			fail(w, 400, "Enter the API key again when switching servers")
			return
		}
		c.APIKey = old.APIKey
	}
	if !c.UpdateOIDC && c.APIKey == "" {
		fail(w, 400, "API key is required")
		return
	}
	if c.OIDCClientSecret == "" {
		c.OIDCClientSecret = old.OIDCClientSecret
	}
	if c.OIDCGroupsClaim == "" {
		c.OIDCGroupsClaim = "groups"
	}
	if c.OIDCIssuer != "" && (c.OIDCClientID == "" || (c.OIDCAllowedSubjects == "" && c.OIDCAllowedGroups == "" && c.OIDCAdminGroups == "")) {
		fail(w, 400, "OIDC client ID and at least one allowed subject or group are required")
		return
	}
	if !a.localAuth && c.OIDCIssuer == "" {
		fail(w, 400, "OIDC cannot be removed while local authentication is disabled")
		return
	}
	if e := a.configureOIDC(c); e != nil {
		fail(w, 400, e.Error())
		return
	}
	if !a.localAuth && a.oauth == nil {
		fail(w, 400, "Configure OIDC before disabling local authentication")
		return
	}
	if e := persist(a.data+"/settings.json", c); e != nil {
		fail(w, 500, "Failed to save settings; check that the mounted data directory is writable by UID 10001")
		return
	}
	a.mu.Lock()
	a.cfg = c
	a.mu.Unlock()
	if c.EmbyURL != "" && (old.EmbyURL == "" || old.APIKey == "" || a.catalog.Updated.IsZero()) {
		go a.syncBackground()
	}
	jsonOut(w, map[string]bool{"ok": true})
}
func (a *App) emby(ctx context.Context, c Config, endpoint string) (*http.Response, error) {
	return a.mediaServerRequest(ctx, MediaServer{ID: "emby", Type: "emby", URL: c.EmbyURL, APIKey: c.APIKey}, endpoint)
}

func (a *App) mediaServerRequest(ctx context.Context, server MediaServer, endpoint string) (*http.Response, error) {
	if server.URL == "" || server.APIKey == "" {
		return nil, errors.New("Media server not configured")
	}
	req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(server.URL, "/")+endpoint, nil)
	if e != nil {
		return nil, e
	}
	// Jellyfin keeps Emby's compatible API-token header, so both supported
	// server types use this authenticated request path.
	req.Header.Set("X-Emby-Token", server.APIKey)
	client := *a.client
	if strings.HasSuffix(endpoint, "/Download") {
		client.Timeout = 0

	}
	res, e := client.Do(req)
	if e != nil {
		if host := req.URL.Hostname(); host != "" {
			log.Printf("vloader: Emby request failed host=%q: %v", host, e)
		} else {
			log.Printf("vloader: Emby request failed: %v", e)
		}
		return nil, errors.New("Unable to connect to Emby")
	}
	if res.StatusCode != 200 {
		log.Printf("vloader: Emby request returned HTTP %d host=%q", res.StatusCode, req.URL.Hostname())
		res.Body.Close()
		return nil, fmt.Errorf("Emby returned HTTP %d", res.StatusCode)
	}
	return res, nil
}
func (a *App) fetch(ctx context.Context, c Config, endpoint string, out any) error {
	return a.fetchMediaServer(ctx, MediaServer{ID: "emby", Type: "emby", URL: c.EmbyURL, APIKey: c.APIKey}, endpoint, out)
}

func (a *App) fetchMediaServer(ctx context.Context, server MediaServer, endpoint string, out any) error {
	res, e := a.mediaServerRequest(ctx, server, endpoint)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(out); err != nil {
		log.Printf("vloader: unable to decode Emby response: %v", err)
		return err
	}
	return nil
}
func (a *App) syncCatalog(w http.ResponseWriter, r *http.Request) {
	if !a.syncMu.TryLock() {
		log.Print("vloader: catalog sync event=skipped trigger=admin_manual reason=already_running")
		fail(w, 409, "Sync already in progress")
		return
	}
	defer a.syncMu.Unlock()
	next, status, err := a.runCatalogSync(r.Context(), "admin_manual")
	if err != nil {
		fail(w, status, err.Error())
		return
	}
	jsonOut(w, catalogForClient(next))
}

// catalogForClient omits the original Emby payload retained for lossless
// snapshots. The GUI already receives every field it uses explicitly; avoiding
// the duplicate raw object keeps large libraries reliable on mobile networks.
func catalogForClient(c Catalog) Catalog {
	latestEpisodeDates := make(map[string]time.Time)
	for _, item := range c.Items {
		if item.Type == "Episode" && item.SeriesID != "" && item.DateCreated.After(latestEpisodeDates[item.SeriesID]) {
			latestEpisodeDates[item.SeriesID] = item.DateCreated
		}
	}
	result := c
	result.Items = make([]Item, len(c.Items))
	copy(result.Items, c.Items)
	for i := range result.Items {
		result.Items[i].Metadata = nil
		if result.Items[i].Type == "Series" && latestEpisodeDates[result.Items[i].ID].After(result.Items[i].DateCreated) {
			result.Items[i].DateCreated = latestEpisodeDates[result.Items[i].ID]
		}
	}
	result.Libraries = make([]Item, len(c.Libraries))
	copy(result.Libraries, c.Libraries)
	for i := range result.Libraries {
		result.Libraries[i].Metadata = nil
	}
	return result
}

func catalogForViewer(c Catalog, cfg Config, admin bool) Catalog {
	if len(cfg.MediaServers) == 0 && c.SourceURL != "" && c.SourceURL != cfg.EmbyURL {
		return Catalog{}
	}
	result := catalogForClient(c)
	configured := map[string]bool{}
	for _, server := range configuredMediaServers(cfg) {
		configured[server.ID] = true
	}
	hidden := map[string]bool{}
	if !admin {
		for _, id := range cfg.HiddenAllContentLibraries {
			hidden[id] = true
		}
	}
	libraries := result.Libraries[:0]
	for _, library := range result.Libraries {
		serverID := catalogItemServerID(cfg, library)
		if configured[serverID] && !hidden[library.ID] {
			libraries = append(libraries, library)
		}
	}
	items := result.Items[:0]
	for _, item := range result.Items {
		serverID := catalogItemServerID(cfg, item)
		if configured[serverID] && !hidden[item.LibraryID] {
			items = append(items, item)
		}
	}
	result.Libraries, result.Items = libraries, items
	return result
}

// catalogItemServerID returns the configured source identity. Before the
// multi-server setting was introduced, Emby populated ServerID with its own
// internal GUID. Legacy catalogs must therefore always be treated as Emby.
func catalogItemServerID(cfg Config, item Item) string {
	if len(cfg.MediaServers) == 0 {
		return "emby"
	}
	if item.ServerID == "" {
		return "emby"
	}
	return item.ServerID
}

func (a *App) externalSync(w http.ResponseWriter, r *http.Request) {
	if !a.validSyncAPIKey(r) {
		fail(w, http.StatusUnauthorized, "Invalid API key")
		return
	}
	if !a.syncMu.TryLock() {
		log.Print("vloader: catalog sync event=skipped trigger=external_webhook reason=already_running")
		fail(w, http.StatusConflict, "Sync already in progress")
		return
	}
	// A full Emby catalog sync can take longer than a webhook proxy allows for
	// an upstream response. Acknowledge the authenticated request immediately
	// and keep the lock until the background sync has completed.
	go func() {
		defer a.syncMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if _, status, err := a.runCatalogSync(ctx, "external_webhook"); err != nil {
			log.Printf("vloader: external sync failed status=%d: %v", status, err)
		}
	}()
	log.Print("vloader: catalog sync event=accepted trigger=external_webhook")
	w.WriteHeader(http.StatusAccepted)
	jsonOut(w, map[string]bool{"ok": true, "queued": true})
}

func (a *App) runCatalogSync(ctx context.Context, trigger string) (result Catalog, statusCode int, syncErr error) {
	started := time.Now()
	c := a.config()
	servers := configuredMediaServers(c)
	log.Printf("vloader: catalog sync event=started trigger=%s servers=%d", trigger, len(servers))
	defer func() {
		duration := time.Since(started).Round(time.Millisecond)
		if syncErr != nil {
			log.Printf("vloader: catalog sync event=failed trigger=%s status=%d duration=%s", trigger, statusCode, duration)
			return
		}
		log.Printf("vloader: catalog sync event=completed trigger=%s libraries=%d items=%d duration=%s", trigger, len(result.Libraries), len(result.Items), duration)
	}()
	if len(servers) == 0 {
		return Catalog{}, http.StatusBadRequest, errors.New("No media server configured")
	}
	if err := a.syncArrCatalog(ctx, c); err != nil {
		log.Printf("vloader: could not refresh Arr catalog: %v", err)
	}
	next := Catalog{SourceURL: c.EmbyURL, Libraries: []Item{}, Items: []Item{}, Updated: time.Now()}
	if len(c.MediaServers) > 0 {
		next.SourceURL = "multiple"
	}
	for _, server := range servers {
		serverStarted := time.Now()
		serverLibraries, serverItems := 0, 0
		var libs struct{ Items []Item }
		if err := a.fetchMediaServer(ctx, server, "/Library/MediaFolders", &libs); err != nil {
			log.Printf("vloader: catalog sync event=server_failed source=%s stage=libraries duration=%s", server.Type, time.Since(serverStarted).Round(time.Millisecond))
			return Catalog{}, http.StatusBadGateway, err
		}
		for _, lib := range libs.Items {
			remoteLibraryID := lib.ID
			if len(c.MediaServers) > 0 {
				applyServerIdentity(&lib, server.ID)
			}
			next.Libraries = append(next.Libraries, lib)
			serverLibraries++
			for start := 0; ; {
				var page struct {
					Items            []Item
					TotalRecordCount int
				}
				q := url.Values{"ParentId": {remoteLibraryID}, "Recursive": {"true"}, "SortBy": {"DateCreated"}, "SortOrder": {"Descending"}, "Fields": {"Overview,Path,Genres,ProviderIds,MediaSources,MediaStreams,PremiereDate,DateCreated,ParentId,SeriesId,SeriesName,SeasonId,IndexNumber"}, "StartIndex": {fmt.Sprint(start)}, "Limit": {"500"}}
				if err := a.fetchMediaServer(ctx, server, "/Items?"+q.Encode(), &page); err != nil {
					log.Printf("vloader: catalog sync event=server_failed source=%s stage=items libraries=%d items=%d duration=%s", server.Type, serverLibraries, serverItems, time.Since(serverStarted).Round(time.Millisecond))
					return Catalog{}, http.StatusBadGateway, err
				}
				for _, item := range page.Items {
					item.LibraryID = remoteLibraryID
					if len(c.MediaServers) > 0 {
						applyServerIdentity(&item, server.ID)
					}
					next.Items = append(next.Items, item)
					serverItems++
				}
				start += len(page.Items)
				if start >= page.TotalRecordCount || len(page.Items) == 0 {
					break
				}
				if start > 100000 {
					log.Printf("vloader: catalog sync event=server_failed source=%s stage=item_limit libraries=%d items=%d duration=%s", server.Type, serverLibraries, serverItems, time.Since(serverStarted).Round(time.Millisecond))
					return Catalog{}, http.StatusUnprocessableEntity, errors.New("Library exceeds 100,000 items")
				}
			}
		}
		log.Printf("vloader: catalog sync event=server_completed source=%s libraries=%d items=%d duration=%s", server.Type, serverLibraries, serverItems, time.Since(serverStarted).Round(time.Millisecond))
	}
	if err := persist(a.data+"/catalog.json", next); err != nil {
		log.Printf("vloader: catalog sync event=persist_failed libraries=%d items=%d", len(next.Libraries), len(next.Items))
		return Catalog{}, http.StatusInternalServerError, errors.New("Failed to save the catalog")
	}
	log.Printf("vloader: catalog sync event=persisted libraries=%d items=%d", len(next.Libraries), len(next.Items))
	a.mu.Lock()
	a.catalog = next
	previousWishes := append([]Wish(nil), a.wishes...)
	notices, wishesChanged := a.resolveWishesLocked(next)
	if wishesChanged {
		if err := a.persistWishesLocked(); err != nil {
			log.Printf("failed to persist wish availability: %v", err)
			a.wishes = previousWishes
			for _, wish := range notices {
				delete(a.availabilityEmailQueued, wish.ID)
			}
			notices = nil
		}
	}
	a.mu.Unlock()
	for _, wish := range notices {
		a.enqueueAvailabilityNotice(wish)
	}
	return next, http.StatusOK, nil
}
func (a *App) sourceItem(id string, admin bool) (Item, MediaServer, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if len(a.cfg.MediaServers) == 0 && a.catalog.SourceURL != "" && a.catalog.SourceURL != a.cfg.EmbyURL {
		return Item{}, MediaServer{}, false
	}
	for _, v := range a.catalog.Items {
		if v.ID == id {
			if !admin {
				for _, hidden := range a.cfg.HiddenAllContentLibraries {
					if hidden == v.LibraryID {
						return Item{}, MediaServer{}, false
					}
				}
			}
			serverID := catalogItemServerID(a.cfg, v)
			server, ok := mediaServerByID(a.cfg, serverID)
			if !ok {
				return Item{}, MediaServer{}, false
			}
			return v, server, true
		}
	}
	return Item{}, MediaServer{}, false
}

func (a *App) seriesTitleFor(item Item) string {
	if item.Type != "Episode" {
		return ""
	}
	if title := strings.TrimSpace(item.SeriesName); title != "" {
		return title
	}
	if item.SeriesID == "" {
		return ""
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, candidate := range a.catalog.Items {
		if candidate.ID == item.SeriesID && candidate.Type == "Series" {
			return strings.TrimSpace(candidate.Name)
		}
	}
	return ""
}

func (a *App) item(id string) (Item, bool) { i, _, ok := a.sourceItem(id, true); return i, ok }
func (a *App) image(w http.ResponseWriter, r *http.Request) {
	id, kind := r.PathValue("id"), r.PathValue("kind")
	item, server, ok := a.sourceItem(id, a.role(r) == "admin")
	if !ok || (kind != "Primary" && kind != "Backdrop") {
		fail(w, 404, "Image not found")
		return
	}
	res, e := a.mediaServerRequest(r.Context(), server, "/Items/"+url.PathEscape(item.remoteID())+"/Images/"+kind+"?MaxWidth=1280&Quality=85")
	if e != nil {
		fail(w, 502, "Image unavailable")
		return
	}
	defer res.Body.Close()
	ct := res.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "image/") || strings.Contains(ct, "svg") {
		fail(w, 502, "Invalid image format")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if _, err := io.Copy(w, io.LimitReader(res.Body, 15<<20)); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("vloader: image transfer failed: %v", err)
	}
}
func relativeSource(prefix, p string) (string, error) {
	prefix = path.Clean(prefix)
	p = path.Clean(p)
	if prefix == "/" || !strings.HasPrefix(p, prefix+"/") {
		return "", errors.New("Path is outside the source")
	}
	rel := strings.TrimPrefix(p, prefix+"/")
	if !fs.ValidPath(rel) {
		return "", errors.New("Invalid source path")
	}
	return rel, nil
}
func (a *App) download(w http.ResponseWriter, r *http.Request) {
	item, server, ok := a.sourceItem(r.PathValue("id"), a.role(r) == "admin")
	if !ok || item.IsFolder {
		fail(w, 404, "File not found")
		return
	}
	if server.SourceMode == "mount" {
		rel, e := relativeSource(server.SourcePrefix, item.Path)
		if e != nil {
			fail(w, 403, e.Error())
			return
		}
		root, e := os.OpenRoot(a.mediaRoot)
		if e != nil {
			log.Printf("vloader: source root unavailable: %v", e)
			fail(w, 503, "Share unavailable")
			return
		}
		defer root.Close()
		file, e := root.Open(rel)
		if e != nil {
			log.Printf("vloader: source file open failed not_found=%t permission_denied=%t", errors.Is(e, os.ErrNotExist), errors.Is(e, os.ErrPermission))
			fail(w, 404, "Source file unavailable")
			return
		}
		defer file.Close()
		info, e := file.Stat()
		if e != nil || !info.Mode().IsRegular() {
			fail(w, 404, "Not a regular file")
			return
		}
		downloadID := a.startDownload(a.displayNameForUser(a.user(r)), item.Name, item.Type, info.Size())
		downloadWriter := &downloadResponseWriter{ResponseWriter: w, app: a, id: downloadID}
		defer func() { a.finishDownload(downloadID, downloadWriter.err != nil || r.Context().Err() != nil) }()
		a.enqueueDownloadNotice(a.config(), downloadNotice{User: a.displayNameForUser(a.user(r)), Title: item.Name, MediaType: item.Type, SeriesTitle: a.seriesTitleFor(item), StartedAt: time.Now().UTC()})
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name()}))
		http.ServeContent(downloadWriter, r, info.Name(), info.ModTime(), file)
		return
	}
	res, e := a.mediaServerRequest(r.Context(), server, "/Items/"+url.PathEscape(item.remoteID())+"/Download")
	if e != nil {
		fail(w, 502, "Emby download unavailable")
		return
	}
	defer res.Body.Close()
	name := path.Base(item.Path)
	if name == "." || name == "/" || name == "" {
		name = item.Name
	}
	total, _ := strconv.ParseInt(res.Header.Get("Content-Length"), 10, 64)
	downloadID := a.startDownload(a.displayNameForUser(a.user(r)), item.Name, item.Type, total)
	downloadWriter := &downloadResponseWriter{ResponseWriter: w, app: a, id: downloadID}
	cancelled := false
	defer func() {
		a.finishDownload(downloadID, cancelled || downloadWriter.err != nil || r.Context().Err() != nil)
	}()
	a.enqueueDownloadNotice(a.config(), downloadNotice{User: a.displayNameForUser(a.user(r)), Title: item.Name, MediaType: item.Type, SeriesTitle: a.seriesTitleFor(item), StartedAt: time.Now().UTC()})
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	if n := res.Header.Get("Content-Length"); n != "" {
		w.Header().Set("Content-Length", n)
	}
	if _, err := io.Copy(downloadWriter, res.Body); err != nil {
		cancelled = true
		if !errors.Is(err, context.Canceled) {
			log.Printf("vloader: download transfer failed: %v", err)
		}
	}
}

type downloadResponseWriter struct {
	http.ResponseWriter
	app *App
	id  string
	err error
}

func (w *downloadResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.err = err
	}
	if n > 0 {
		w.app.addDownloadedBytes(w.id, int64(n))
	}
	return n, err
}

func (a *App) startDownload(user, title, mediaType string, total int64) string {
	id := random()
	startedAt := time.Now().UTC()
	a.downloadMu.Lock()
	a.activeDownloads[id] = &activeDownload{ID: id, User: user, Title: title, MediaType: mediaType, StartedAt: startedAt, TotalBytes: total}
	a.downloadMu.Unlock()
	return id
}

func (a *App) addDownloadedBytes(id string, bytes int64) {
	a.downloadMu.Lock()
	if download := a.activeDownloads[id]; download != nil {
		download.LoadedBytes += bytes
	}
	a.downloadMu.Unlock()
}

func (a *App) finishDownload(id string, cancelled bool) {
	a.downloadMu.Lock()
	download := a.activeDownloads[id]
	delete(a.activeDownloads, id)
	if download != nil {
		status := "completed"
		if cancelled {
			status = "cancelled"
		}
		entry := downloadHistoryEntry{ID: id, User: download.User, Title: download.Title, MediaType: download.MediaType, StartedAt: download.StartedAt, FinishedAt: time.Now().UTC(), TotalBytes: download.TotalBytes, LoadedBytes: download.LoadedBytes, Status: status}
		a.downloadHistory = append([]downloadHistoryEntry{entry}, a.downloadHistory...)
		if len(a.downloadHistory) > downloadHistoryLimit {
			a.downloadHistory = a.downloadHistory[:downloadHistoryLimit]
		}
		if err := persist(a.data+"/download-history.json", a.downloadHistory); err != nil {
			log.Printf("vloader: failed to persist download history: %v", err)
		}
	}
	a.downloadMu.Unlock()
}

func (a *App) listActiveDownloads(w http.ResponseWriter, _ *http.Request) {
	a.downloadMu.RLock()
	items := make([]activeDownload, 0, len(a.activeDownloads))
	for _, download := range a.activeDownloads {
		copy := *download
		items = append(items, copy)
	}
	a.downloadMu.RUnlock()
	slices.SortFunc(items, func(left, right activeDownload) int { return right.StartedAt.Compare(left.StartedAt) })
	jsonOut(w, map[string]any{"items": items})
}

func (a *App) listDownloadHistory(w http.ResponseWriter, _ *http.Request) {
	a.downloadMu.RLock()
	items := append([]downloadHistoryEntry(nil), a.downloadHistory...)
	a.downloadMu.RUnlock()
	jsonOut(w, map[string]any{"items": items})
}

func (a *App) deleteDownloadHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		fail(w, http.StatusNotFound, "Download history entry not found")
		return
	}
	a.downloadMu.Lock()
	defer a.downloadMu.Unlock()
	for i, entry := range a.downloadHistory {
		if entry.ID != id {
			continue
		}
		updated := append([]downloadHistoryEntry(nil), a.downloadHistory[:i]...)
		updated = append(updated, a.downloadHistory[i+1:]...)
		if err := persist(a.data+"/download-history.json", updated); err != nil {
			log.Printf("vloader: failed to persist deleted download history entry: %v", err)
			fail(w, http.StatusInternalServerError, "Could not delete download history entry")
			return
		}
		a.downloadHistory = updated
		jsonOut(w, map[string]bool{"deleted": true})
		return
	}
	fail(w, http.StatusNotFound, "Download history entry not found")
}
