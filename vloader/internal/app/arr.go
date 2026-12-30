package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type arrMovieLookup struct {
	Title     string     `json:"title"`
	TitleSlug string     `json:"titleSlug"`
	TMDBID    int        `json:"tmdbId"`
	IMDBID    string     `json:"imdbId"`
	Year      int        `json:"year"`
	Overview  string     `json:"overview"`
	Genres    []string   `json:"genres"`
	InCinemas string     `json:"inCinemas"`
	Status    string     `json:"status"`
	HasFile   bool       `json:"hasFile"`
	Monitored bool       `json:"monitored"`
	Images    []arrImage `json:"images"`
}

type arrSeriesLookup struct {
	Title      string   `json:"title"`
	TitleSlug  string   `json:"titleSlug"`
	TVDBID     int      `json:"tvdbId"`
	TMDBID     int      `json:"tmdbId"`
	IMDBID     string   `json:"imdbId"`
	Year       int      `json:"year"`
	Overview   string   `json:"overview"`
	Genres     []string `json:"genres"`
	FirstAired string   `json:"firstAired"`
	Status     string   `json:"status"`
	Monitored  bool     `json:"monitored"`
	Statistics struct {
		EpisodeFileCount  int `json:"episodeFileCount"`
		EpisodeCount      int `json:"episodeCount"`
		TotalEpisodeCount int `json:"totalEpisodeCount"`
	} `json:"statistics"`
	Images []arrImage `json:"images"`
}

// arrCatalog stores only identifiers and availability state from the configured
// automation services. In particular, Arr paths and full provider payloads are
// never copied into the vloader snapshot.
type arrCatalog struct {
	Radarr          []arrMovieRecord  `json:"radarr"`
	Sonarr          []arrSeriesRecord `json:"sonarr"`
	RadarrUpdatedAt time.Time         `json:"radarrUpdatedAt,omitempty"`
	SonarrUpdatedAt time.Time         `json:"sonarrUpdatedAt,omitempty"`
}

type arrMovieRecord struct {
	Title     string `json:"title"`
	Year      int    `json:"year,omitempty"`
	TMDBID    int    `json:"tmdbId,omitempty"`
	IMDBID    string `json:"imdbId,omitempty"`
	Status    string `json:"status,omitempty"`
	HasFile   bool   `json:"hasFile"`
	Monitored bool   `json:"monitored"`
}

type arrSeriesRecord struct {
	Title             string `json:"title"`
	Year              int    `json:"year,omitempty"`
	TVDBID            int    `json:"tvdbId,omitempty"`
	TMDBID            int    `json:"tmdbId,omitempty"`
	IMDBID            string `json:"imdbId,omitempty"`
	Status            string `json:"status,omitempty"`
	Monitored         bool   `json:"monitored"`
	EpisodeFileCount  int    `json:"episodeFileCount"`
	EpisodeCount      int    `json:"episodeCount"`
	TotalEpisodeCount int    `json:"totalEpisodeCount"`
}

type arrImage struct {
	CoverType string `json:"coverType"`
	RemoteURL string `json:"remoteUrl"`
}

type arrSearchResult struct {
	Title      string `json:"title"`
	Type       string `json:"type"`
	Year       int    `json:"year,omitempty"`
	Overview   string `json:"overview,omitempty"`
	Source     string `json:"source"`
	ExternalID string `json:"externalId"`
	ImageURL   string `json:"imageUrl,omitempty"`
}

const arrResponseLimit = 64 << 20

type arrRootFolder struct {
	Path string `json:"path"`
}

type arrProfile struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type arrDefaults struct {
	RootFolder string
	QualityID  int
}

type arrApprovalOptions struct {
	Roots           []string     `json:"roots"`
	QualityProfiles []arrProfile `json:"qualityProfiles"`
}

func boundedSearchText(value string, limit int) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return value
}

func safeArrImageURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "image.tmdb.org" && host != "artworks.thetvdb.com" {
		return ""
	}
	return u.String()
}

func selectArrPoster(images []arrImage) string {
	for _, kind := range []string{"poster", "banner", "fanart"} {
		for _, image := range images {
			if strings.EqualFold(image.CoverType, kind) {
				if safe := safeArrImageURL(image.RemoteURL); safe != "" {
					return "/api/request-image?url=" + url.QueryEscape(safe)
				}
			}
		}
	}
	return ""
}

func arrEndpoint(base, endpoint string) string {
	return strings.TrimRight(base, "/") + "/api/v3/" + strings.TrimLeft(endpoint, "/")
}

func (a *App) arrRequest(ctx context.Context, base, apiKey, method, endpoint string, body any, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, arrEndpoint(base, endpoint), reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Api-Key", apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *a.client
	client.Timeout = 15 * time.Second
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("connection failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if res.StatusCode == http.StatusBadRequest {
			var issues []struct {
				PropertyName string `json:"propertyName"`
				ErrorCode    string `json:"errorCode"`
			}
			if json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&issues) == nil {
				var fields []string
				for _, issue := range issues {
					field := strings.TrimSpace(issue.PropertyName)
					code := strings.TrimSpace(issue.ErrorCode)
					if len(field) > 0 && len(field) <= 80 && len(code) <= 80 && strings.IndexFunc(field+code, func(r rune) bool {
						return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.')
					}) == -1 {
						fields = append(fields, field+" ("+code+")")
					}
					if len(fields) == 5 {
						break
					}
				}
				if len(fields) > 0 {
					return res.StatusCode, fmt.Errorf("API returned HTTP %d; invalid fields: %s", res.StatusCode, strings.Join(fields, ", "))
				}
			}
		}
		return res.StatusCode, fmt.Errorf("API returned HTTP %d", res.StatusCode)
	}
	if out == nil {
		return res.StatusCode, nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, arrResponseLimit)).Decode(out); err != nil {
		return res.StatusCode, fmt.Errorf("invalid API response: %w", err)
	}
	return res.StatusCode, nil
}

func hasConfiguredArr(cfg Config) bool {
	return cfg.RadarrURL != "" && cfg.RadarrAPIKey != "" || cfg.SonarrURL != "" && cfg.SonarrAPIKey != ""
}

func arrSnapshotFresh(updated time.Time, cfg Config) bool {
	if updated.IsZero() {
		return false
	}
	interval := time.Duration(cfg.SyncIntervalMinutes) * time.Minute
	if interval < 5*time.Minute {
		interval = time.Hour
	}
	return time.Since(updated) <= interval
}

func (a *App) arrCatalogNeedsRefresh() bool {
	cfg := a.config()
	a.mu.RLock()
	defer a.mu.RUnlock()
	interval := time.Duration(cfg.SyncIntervalMinutes) * time.Minute
	if interval < 5*time.Minute {
		interval = time.Hour
	}
	now := time.Now()
	if cfg.RadarrURL != "" && cfg.RadarrAPIKey != "" && (a.arrCatalog.RadarrUpdatedAt.IsZero() || now.Sub(a.arrCatalog.RadarrUpdatedAt) >= interval) {
		return true
	}
	if cfg.SonarrURL != "" && cfg.SonarrAPIKey != "" && (a.arrCatalog.SonarrUpdatedAt.IsZero() || now.Sub(a.arrCatalog.SonarrUpdatedAt) >= interval) {
		return true
	}
	return cfg.RadarrURL == "" && len(a.arrCatalog.Radarr) > 0 || cfg.SonarrURL == "" && len(a.arrCatalog.Sonarr) > 0
}

func (a *App) syncArrCatalog(ctx context.Context, cfg Config) error {
	a.mu.RLock()
	next := a.arrCatalog
	a.mu.RUnlock()
	var changed bool
	var syncErrors []error
	now := time.Now().UTC()
	syncStarted := time.Now()
	log.Printf("vloader: Arr catalog sync event=started radarr=%t sonarr=%t", cfg.RadarrURL != "" && cfg.RadarrAPIKey != "", cfg.SonarrURL != "" && cfg.SonarrAPIKey != "")

	if cfg.RadarrURL == "" || cfg.RadarrAPIKey == "" {
		if len(next.Radarr) > 0 || !next.RadarrUpdatedAt.IsZero() {
			next.Radarr = nil
			next.RadarrUpdatedAt = now
			changed = true
		}
	} else {
		serviceStarted := time.Now()
		var movies []arrMovieLookup
		status, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "movie", nil, &movies)
		if err != nil {
			log.Printf("vloader: Arr catalog sync event=service_failed service=radarr status=%d duration=%s", status, time.Since(serviceStarted).Round(time.Millisecond))
			syncErrors = append(syncErrors, fmt.Errorf("Radarr catalog lookup failed: %w", err))
		} else if len(movies) > 100000 {
			log.Printf("vloader: Arr catalog sync event=service_failed service=radarr reason=record_limit duration=%s", time.Since(serviceStarted).Round(time.Millisecond))
			syncErrors = append(syncErrors, errors.New("Radarr catalog exceeds 100,000 movies"))
		} else {
			next.Radarr = make([]arrMovieRecord, 0, len(movies))
			for _, movie := range movies {
				title := strings.TrimSpace(movie.Title)
				if title == "" || len([]rune(title)) > 180 {
					continue
				}
				imdbID := ""
				if imdbIDPattern.MatchString(movie.IMDBID) {
					imdbID = movie.IMDBID
				}
				next.Radarr = append(next.Radarr, arrMovieRecord{Title: title, Year: movie.Year, TMDBID: movie.TMDBID, IMDBID: imdbID, Status: boundedSearchText(movie.Status, 32), HasFile: movie.HasFile, Monitored: movie.Monitored})
			}
			next.RadarrUpdatedAt = now
			changed = true
			log.Printf("vloader: Arr catalog sync event=service_completed service=radarr records=%d duration=%s", len(next.Radarr), time.Since(serviceStarted).Round(time.Millisecond))
		}
	}

	if cfg.SonarrURL == "" || cfg.SonarrAPIKey == "" {
		if len(next.Sonarr) > 0 || !next.SonarrUpdatedAt.IsZero() {
			next.Sonarr = nil
			next.SonarrUpdatedAt = now
			changed = true
		}
	} else {
		serviceStarted := time.Now()
		var series []arrSeriesLookup
		status, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodGet, "series", nil, &series)
		if err != nil {
			log.Printf("vloader: Arr catalog sync event=service_failed service=sonarr status=%d duration=%s", status, time.Since(serviceStarted).Round(time.Millisecond))
			syncErrors = append(syncErrors, fmt.Errorf("Sonarr catalog lookup failed: %w", err))
		} else if len(series) > 100000 {
			log.Printf("vloader: Arr catalog sync event=service_failed service=sonarr reason=record_limit duration=%s", time.Since(serviceStarted).Round(time.Millisecond))
			syncErrors = append(syncErrors, errors.New("Sonarr catalog exceeds 100,000 series"))
		} else {
			next.Sonarr = make([]arrSeriesRecord, 0, len(series))
			for _, show := range series {
				title := strings.TrimSpace(show.Title)
				if title == "" || len([]rune(title)) > 180 {
					continue
				}
				imdbID := ""
				if imdbIDPattern.MatchString(show.IMDBID) {
					imdbID = show.IMDBID
				}
				next.Sonarr = append(next.Sonarr, arrSeriesRecord{Title: title, Year: show.Year, TVDBID: show.TVDBID, TMDBID: show.TMDBID, IMDBID: imdbID, Status: boundedSearchText(show.Status, 32), Monitored: show.Monitored, EpisodeFileCount: show.Statistics.EpisodeFileCount, EpisodeCount: show.Statistics.EpisodeCount, TotalEpisodeCount: show.Statistics.TotalEpisodeCount})
			}
			next.SonarrUpdatedAt = now
			changed = true
			log.Printf("vloader: Arr catalog sync event=service_completed service=sonarr records=%d duration=%s", len(next.Sonarr), time.Since(serviceStarted).Round(time.Millisecond))
		}
	}

	if changed {
		if err := persist(a.data+"/arr-catalog.json", next); err != nil {
			log.Printf("vloader: Arr catalog sync event=persist_failed duration=%s", time.Since(syncStarted).Round(time.Millisecond))
			return errors.Join(append(syncErrors, fmt.Errorf("save Arr catalog: %w", err))...)
		}
		a.mu.Lock()
		a.arrCatalog = next
		a.mu.Unlock()
		log.Printf("vloader: Arr catalog sync event=persisted radarr_records=%d sonarr_records=%d duration=%s", len(next.Radarr), len(next.Sonarr), time.Since(syncStarted).Round(time.Millisecond))
		a.autoApproveAlreadyQueuedWishes(next, cfg)
	} else {
		log.Printf("vloader: Arr catalog sync event=unchanged duration=%s", time.Since(syncStarted).Round(time.Millisecond))
	}
	if len(syncErrors) > 0 {
		log.Printf("vloader: Arr catalog sync event=partial_failure duration=%s failed_services=%d", time.Since(syncStarted).Round(time.Millisecond), len(syncErrors))
	}
	return errors.Join(syncErrors...)
}

func (a *App) autoApproveAlreadyQueuedWishes(catalog arrCatalog, cfg Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := append([]Wish(nil), a.wishes...)
	changed := false
	approvedCount := 0
	for i := range next {
		if next[i].Status != "pending" || !arrCatalogContainsWish(catalog, cfg, next[i]) {
			continue
		}
		next[i].Status = "approved"
		next[i].AlreadyInQueue = true
		next[i].UpdatedAt = time.Now().UTC()
		changed = true
		approvedCount++
	}
	if !changed {
		return
	}
	if err := persist(a.data+"/wishes.json", next); err != nil {
		log.Printf("vloader: could not save automatically approved requests: %v", err)
		return
	}
	a.wishes = next
	log.Printf("vloader: request event=auto_approved_already_queued count=%d", approvedCount)
}

func arrCatalogContainsWish(catalog arrCatalog, cfg Config, wish Wish) bool {
	if wish.Type == "Movie" && cfg.RadarrURL != "" && cfg.RadarrAPIKey != "" && arrSnapshotFresh(catalog.RadarrUpdatedAt, cfg) {
		for _, movie := range catalog.Radarr {
			if wish.ExternalID != "" {
				switch wish.Source {
				case "tmdb":
					if movie.TMDBID > 0 && fmt.Sprint(movie.TMDBID) == wish.ExternalID {
						return true
					}
				case "imdb":
					if strings.EqualFold(movie.IMDBID, wish.ExternalID) {
						return true
					}
				}
				continue
			}
			if normalizedTitle(movie.Title) != "" && normalizedTitle(movie.Title) == normalizedTitle(wish.Title) {
				return true
			}
		}
	}
	if wish.Type == "Series" && cfg.SonarrURL != "" && cfg.SonarrAPIKey != "" && arrSnapshotFresh(catalog.SonarrUpdatedAt, cfg) {
		for _, series := range catalog.Sonarr {
			if wish.ExternalID != "" {
				switch wish.Source {
				case "tvdb":
					if series.TVDBID > 0 && fmt.Sprint(series.TVDBID) == wish.ExternalID {
						return true
					}
				case "tmdb":
					if series.TMDBID > 0 && fmt.Sprint(series.TMDBID) == wish.ExternalID {
						return true
					}
				case "imdb":
					if strings.EqualFold(series.IMDBID, wish.ExternalID) {
						return true
					}
				}
				continue
			}
			if normalizedTitle(series.Title) != "" && normalizedTitle(series.Title) == normalizedTitle(wish.Title) {
				return true
			}
		}
	}
	return false
}

func arrLookupTerm(wish Wish) string {
	if wish.ExternalID != "" && (wish.Source == "imdb" || wish.Source == "tmdb" || wish.Source == "tvdb") {
		return wish.Source + ":" + wish.ExternalID
	}
	return wish.Title
}

func (a *App) fetchArrWishMetadata(ctx context.Context, cfg Config, wish Wish) (WishMetadata, error) {
	query := url.Values{"term": {arrLookupTerm(wish)}}
	if wish.Type == "Movie" {
		var matches []arrMovieLookup
		if _, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "movie/lookup?"+query.Encode(), nil, &matches); err != nil {
			return WishMetadata{}, err
		}
		for _, match := range matches {
			if wish.ExternalID == "" || fmt.Sprint(match.TMDBID) == wish.ExternalID {
				return WishMetadata{Title: match.Title, Overview: boundedSearchText(match.Overview, 2000), PosterURL: selectArrPoster(match.Images), ReleaseDate: match.InCinemas, Genres: match.Genres}, nil
			}
		}
	} else if wish.Type == "Series" {
		var matches []arrSeriesLookup
		if _, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodGet, "series/lookup?"+query.Encode(), nil, &matches); err != nil {
			return WishMetadata{}, err
		}
		for _, match := range matches {
			if wish.ExternalID == "" || fmt.Sprint(match.TVDBID) == wish.ExternalID {
				return WishMetadata{Title: match.Title, Overview: boundedSearchText(match.Overview, 2000), PosterURL: selectArrPoster(match.Images), ReleaseDate: match.FirstAired, Genres: match.Genres}, nil
			}
		}
	}
	return WishMetadata{}, fmt.Errorf("Arr did not find request metadata")
}

func (a *App) searchWishes(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	mediaType := strings.TrimSpace(r.URL.Query().Get("type"))
	if len([]rune(query)) < 2 || len([]rune(query)) > 100 || (mediaType != "Movie" && mediaType != "Series") {
		fail(w, http.StatusBadRequest, "Enter 2 to 100 characters and choose Movie or Series")
		return
	}
	cfg := a.config()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	values := url.Values{"term": {query}}
	results := make([]arrSearchResult, 0, 20)
	if mediaType == "Movie" {
		if cfg.RadarrURL == "" || cfg.RadarrAPIKey == "" {
			fail(w, http.StatusFailedDependency, "Radarr search is not configured")
			return
		}
		var matches []arrMovieLookup
		if _, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "movie/lookup?"+values.Encode(), nil, &matches); err != nil {
			log.Printf("vloader: Radarr request search failed: %v", err)
			fail(w, http.StatusBadGateway, "Radarr search failed")
			return
		}
		for _, match := range matches {
			title := strings.TrimSpace(match.Title)
			if match.TMDBID < 1 || title == "" || len([]rune(title)) > 180 {
				continue
			}
			results = append(results, arrSearchResult{Title: title, Type: "Movie", Year: match.Year, Overview: boundedSearchText(match.Overview, 500), Source: "tmdb", ExternalID: fmt.Sprint(match.TMDBID), ImageURL: selectArrPoster(match.Images)})
			if len(results) == 20 {
				break
			}
		}
	} else {
		if cfg.SonarrURL == "" || cfg.SonarrAPIKey == "" {
			fail(w, http.StatusFailedDependency, "Sonarr search is not configured")
			return
		}
		var matches []arrSeriesLookup
		if _, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodGet, "series/lookup?"+values.Encode(), nil, &matches); err != nil {
			log.Printf("vloader: Sonarr request search failed: %v", err)
			fail(w, http.StatusBadGateway, "Sonarr search failed")
			return
		}
		for _, match := range matches {
			title := strings.TrimSpace(match.Title)
			if match.TVDBID < 1 || title == "" || len([]rune(title)) > 180 {
				continue
			}
			results = append(results, arrSearchResult{Title: title, Type: "Series", Year: match.Year, Overview: boundedSearchText(match.Overview, 500), Source: "tvdb", ExternalID: fmt.Sprint(match.TVDBID), ImageURL: selectArrPoster(match.Images)})
			if len(results) == 20 {
				break
			}
		}
	}
	jsonOut(w, map[string]any{"items": results})
}

func (a *App) requestImage(w http.ResponseWriter, r *http.Request) {
	remote := safeArrImageURL(r.URL.Query().Get("url"))
	if remote == "" {
		fail(w, http.StatusBadRequest, "Invalid request image")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, remote, nil)
	if err != nil {
		fail(w, http.StatusBadRequest, "Invalid request image")
		return
	}
	client := *a.client
	client.Timeout = 15 * time.Second
	res, err := client.Do(req)
	if err != nil || res.StatusCode != http.StatusOK {
		if res != nil {
			res.Body.Close()
		}
		fail(w, http.StatusBadGateway, "Request image unavailable")
		return
	}
	defer res.Body.Close()
	contentType := res.Header.Get("Content-Type")
	if !strings.HasPrefix(strings.ToLower(contentType), "image/") {
		fail(w, http.StatusBadGateway, "Invalid request image response")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = io.Copy(w, io.LimitReader(res.Body, 10<<20))
}

func (a *App) automationRoots(w http.ResponseWriter, r *http.Request) {
	options, err := a.loadAutomationOptions(r.Context())
	if err != nil {
		log.Printf("vloader: automation options lookup failed: %v", err)
		fail(w, http.StatusBadGateway, "Could not load destination folders")
		return
	}
	result := map[string][]string{"Movie": options["Movie"].Roots, "Series": options["Series"].Roots}
	jsonOut(w, result)
}

func (a *App) automationOptions(w http.ResponseWriter, r *http.Request) {
	options, err := a.loadAutomationOptions(r.Context())
	if err != nil {
		log.Printf("vloader: automation options lookup failed: %v", err)
		fail(w, http.StatusBadGateway, "Could not load approval options")
		return
	}
	jsonOut(w, options)
}

func (a *App) loadAutomationOptions(parent context.Context) (map[string]arrApprovalOptions, error) {
	cfg := a.config()
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	result := map[string]arrApprovalOptions{"Movie": {}, "Series": {}}
	for mediaType, service := range map[string]struct{ base, key string }{
		"Movie": {cfg.RadarrURL, cfg.RadarrAPIKey}, "Series": {cfg.SonarrURL, cfg.SonarrAPIKey},
	} {
		if service.base == "" || service.key == "" {
			continue
		}
		var roots []arrRootFolder
		if _, err := a.arrRequest(ctx, service.base, service.key, http.MethodGet, "rootfolder", nil, &roots); err != nil {
			return nil, fmt.Errorf("%s root folder lookup failed: %w", mediaType, err)
		}
		var qualityProfiles []arrProfile
		if _, err := a.arrRequest(ctx, service.base, service.key, http.MethodGet, "qualityprofile", nil, &qualityProfiles); err != nil {
			return nil, fmt.Errorf("%s quality profile lookup failed: %w", mediaType, err)
		}
		options := arrApprovalOptions{QualityProfiles: usableProfiles(qualityProfiles)}
		if len(options.QualityProfiles) == 0 {
			return nil, fmt.Errorf("%s has no usable quality profile", mediaType)
		}
		seen := map[string]bool{}
		for _, root := range roots {
			folder := strings.TrimSpace(root.Path)
			if folder != "" && !seen[folder] {
				options.Roots = append(options.Roots, folder)
				seen[folder] = true
			}
		}
		result[mediaType] = options
	}
	return result, nil
}

func usableProfiles(profiles []arrProfile) []arrProfile {
	result := make([]arrProfile, 0, len(profiles))
	seen := map[int]bool{}
	for _, profile := range profiles {
		if profile.ID < 1 || seen[profile.ID] {
			continue
		}
		profile.Name = strings.TrimSpace(profile.Name)
		if profile.Name == "" {
			profile.Name = fmt.Sprintf("Profile %d", profile.ID)
		}
		result = append(result, profile)
		seen[profile.ID] = true
	}
	return result
}

func selectedProfileID(profiles []arrProfile, selected int, label string, required bool) (int, error) {
	if selected < 1 {
		if required {
			return 0, fmt.Errorf("select a %s", label)
		}
		return 0, nil
	}
	for _, profile := range profiles {
		if profile.ID == selected {
			return selected, nil
		}
	}
	return 0, fmt.Errorf("select a valid %s", label)
}

func (a *App) dispatchWish(ctx context.Context, wish Wish, rootFolder string, qualityProfileID int) error {
	cfg := a.config()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	switch wish.Type {
	case "Movie":
		if cfg.RadarrURL == "" {
			return fmt.Errorf("Radarr is not configured")
		}
		return a.dispatchRadarr(ctx, cfg, wish, rootFolder, qualityProfileID)
	case "Series":
		if cfg.SonarrURL == "" {
			return fmt.Errorf("Sonarr is not configured")
		}
		return a.dispatchSonarr(ctx, cfg, wish, rootFolder, qualityProfileID)
	default:
		return fmt.Errorf("unsupported request type %q", wish.Type)
	}
}

func (a *App) dispatchRadarr(ctx context.Context, cfg Config, wish Wish, rootFolder string, qualityProfileID int) error {
	var matches []arrMovieLookup
	query := url.Values{"term": {arrLookupTerm(wish)}}
	if _, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "movie/lookup?"+query.Encode(), nil, &matches); err != nil {
		return fmt.Errorf("Radarr lookup failed: %w", err)
	}
	var selected *arrMovieLookup
	for i := range matches {
		candidate := &matches[i]
		if wish.ExternalID != "" {
			matchesID := wish.Source == "imdb" && strings.EqualFold(candidate.IMDBID, wish.ExternalID) || wish.Source != "imdb" && fmt.Sprint(candidate.TMDBID) == wish.ExternalID
			if matchesID {
				selected = candidate
				break
			}
			continue
		}
		if normalizedTitle(candidate.Title) == normalizedTitle(wish.Title) {
			selected = candidate
			break
		}
		if selected == nil {
			selected = candidate
		}
	}
	if selected == nil || selected.TMDBID < 1 {
		return fmt.Errorf("Radarr did not find a matching movie")
	}
	defaults, err := a.resolveRadarrDefaults(ctx, cfg, rootFolder, qualityProfileID)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"title": selected.Title, "tmdbId": selected.TMDBID, "year": selected.Year,
		"titleSlug":        selected.TitleSlug,
		"qualityProfileId": defaults.QualityID, "rootFolderPath": defaults.RootFolder,
		"monitored": true, "addOptions": map[string]any{"searchForMovie": true},
	}
	status, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodPost, "movie", payload, nil)
	if err != nil && status == http.StatusBadRequest && err.Error() == "API returned HTTP 400; invalid fields: TmdbId (MovieExistsValidator)" {
		var existing []arrMovieLookup
		query := url.Values{"tmdbId": {fmt.Sprint(selected.TMDBID)}}
		if _, lookupErr := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "movie?"+query.Encode(), nil, &existing); lookupErr != nil {
			return fmt.Errorf("Radarr could not verify existing movie: %w", lookupErr)
		}
		for _, movie := range existing {
			if movie.TMDBID == selected.TMDBID {
				return nil
			}
		}
	}
	if err != nil && status != http.StatusConflict {
		return fmt.Errorf("Radarr add failed: %w", err)
	}
	return nil
}

func (a *App) dispatchSonarr(ctx context.Context, cfg Config, wish Wish, rootFolder string, qualityProfileID int) error {
	var matches []arrSeriesLookup
	query := url.Values{"term": {arrLookupTerm(wish)}}
	if _, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodGet, "series/lookup?"+query.Encode(), nil, &matches); err != nil {
		return fmt.Errorf("Sonarr lookup failed: %w", err)
	}
	var selected *arrSeriesLookup
	for i := range matches {
		candidate := &matches[i]
		if wish.ExternalID != "" {
			matchesID := wish.Source == "imdb" && strings.EqualFold(candidate.IMDBID, wish.ExternalID) || wish.Source != "imdb" && fmt.Sprint(candidate.TVDBID) == wish.ExternalID
			if matchesID {
				selected = candidate
				break
			}
			continue
		}
		if normalizedTitle(candidate.Title) == normalizedTitle(wish.Title) {
			selected = candidate
			break
		}
		if selected == nil {
			selected = candidate
		}
	}
	if selected == nil || selected.TVDBID < 1 {
		return fmt.Errorf("Sonarr did not find a matching series")
	}
	defaults, err := a.resolveSonarrDefaults(ctx, cfg, rootFolder, qualityProfileID)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"title": selected.Title, "tvdbId": selected.TVDBID, "year": selected.Year,
		"titleSlug":        selected.TitleSlug,
		"qualityProfileId": defaults.QualityID,
		"rootFolderPath":   defaults.RootFolder, "monitored": true, "seasonFolder": true,
		"seriesType": "standard", "addOptions": map[string]any{"monitor": "all", "searchForMissingEpisodes": true},
	}
	status, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodPost, "series", payload, nil)
	if err != nil && status != http.StatusConflict {
		return fmt.Errorf("Sonarr add failed: %w", err)
	}
	return nil
}

func selectRootFolder(roots []arrRootFolder, selected string) (string, bool) {
	selected = strings.TrimSpace(selected)
	if selected == "" {
		return "", false
	}
	for _, root := range roots {
		if strings.TrimSpace(root.Path) == selected {
			return selected, true
		}
	}
	return "", false
}

func (a *App) resolveRadarrDefaults(ctx context.Context, cfg Config, selectedRoot string, qualityProfileID int) (arrDefaults, error) {
	var roots []arrRootFolder
	if _, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "rootfolder", nil, &roots); err != nil {
		return arrDefaults{}, fmt.Errorf("Radarr has no usable root folder")
	}
	rootFolder, ok := selectRootFolder(roots, selectedRoot)
	if !ok {
		return arrDefaults{}, fmt.Errorf("select a valid Radarr root folder")
	}
	var profiles []arrProfile
	if _, err := a.arrRequest(ctx, cfg.RadarrURL, cfg.RadarrAPIKey, http.MethodGet, "qualityprofile", nil, &profiles); err != nil {
		return arrDefaults{}, fmt.Errorf("Radarr has no usable quality profile")
	}
	qualityID, err := selectedProfileID(usableProfiles(profiles), qualityProfileID, "Radarr quality profile", true)
	if err != nil {
		return arrDefaults{}, err
	}
	return arrDefaults{RootFolder: rootFolder, QualityID: qualityID}, nil
}

func (a *App) resolveSonarrDefaults(ctx context.Context, cfg Config, selectedRoot string, qualityProfileID int) (arrDefaults, error) {
	var roots []arrRootFolder
	if _, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodGet, "rootfolder", nil, &roots); err != nil {
		return arrDefaults{}, fmt.Errorf("Sonarr has no usable root folder")
	}
	rootFolder, ok := selectRootFolder(roots, selectedRoot)
	if !ok {
		return arrDefaults{}, fmt.Errorf("select a valid Sonarr root folder")
	}
	var profiles []arrProfile
	if _, err := a.arrRequest(ctx, cfg.SonarrURL, cfg.SonarrAPIKey, http.MethodGet, "qualityprofile", nil, &profiles); err != nil {
		return arrDefaults{}, fmt.Errorf("Sonarr has no usable quality profile")
	}
	qualityID, err := selectedProfileID(usableProfiles(profiles), qualityProfileID, "Sonarr quality profile", true)
	if err != nil {
		return arrDefaults{}, err
	}
	return arrDefaults{RootFolder: rootFolder, QualityID: qualityID}, nil
}
