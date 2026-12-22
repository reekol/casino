package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const catalogLabelPrefix = "casino.instance.catalog."

var catalogNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
var catalogIDAlphabet = []byte("ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789")

type dockerContainerSummary struct {
	ID    string `json:"Id"`
	State string `json:"State"`
}

type dockerContainerInspect struct {
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

type discoveredGame struct {
	Name                 string
	ConfigurationURL     string
	BroadcastReceiverURL string
	Description          string
	Icon                 string
	Href                 string
	DemoURL              string
	Running              bool
}

type catalogRegistry map[string]string

type catalogGame struct {
	Name              string            `json:"name"`
	Stars             string            `json:"stars"`
	Tags              []string          `json:"tags"`
	Description       string            `json:"descr"`
	Badge             string            `json:"badge"`
	Symbol            string            `json:"symbol"`
	Colors            map[string]string `json:"colors"`
	MarkerColorName   string            `json:"markerColorName"`
	MarkerColor       string            `json:"markerColor"`
	ID                string            `json:"id"`
	LaunchURL         string            `json:"launch_url"`
	ThumbnailURL      string            `json:"thumbnail_url"`
	CatalogHref          string            `json:"catalog_href,omitempty"`
	ConfigurationURL     string            `json:"configuration_url,omitempty"`
	BroadcastReceiverURL string            `json:"broadcast_receiver_url,omitempty"`
	DefaultThumbnail     string            `json:"default_thumbnail_url"`
	RTP               string            `json:"rtp,omitempty"`
	MacRoundMultiplier string           `json:"mac_round_multiplier,omitempty"`
	ConfigHeight      string            `json:"config_height,omitempty"`
	ConfigNumberOfReels string          `json:"config_number_of_reels,omitempty"`
}

func (s *server) startCatalogDiscovery() {
	host := strings.TrimSpace(os.Getenv("RR_DOCKER_HOST"))
	if host == "" {
		log.Printf("Docker catalog discovery disabled: RR_DOCKER_HOST is not configured")
		return
	}
	client, baseURL, err := dockerAPIClient(host)
	if err != nil {
		log.Printf("Docker catalog discovery disabled: %v", err)
		return
	}
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := s.reconcileDockerCatalog(ctx, client, baseURL)
			cancel()
			if err != nil {
				log.Printf("Docker catalog reconciliation failed: %v", err)
			}
			time.Sleep(15 * time.Second)
		}
	}()
}

func dockerAPIClient(host string) (*http.Client, string, error) {
	if strings.HasPrefix(host, "unix://") {
		socket := strings.TrimPrefix(host, "unix://")
		if socket == "" {
			return nil, "", fmt.Errorf("RR_DOCKER_HOST has an empty Unix socket path")
		}
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
		}}
		return &http.Client{Transport: transport, Timeout: 12 * time.Second}, "http://docker", nil
	}
	u, err := url.Parse(host)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, "", fmt.Errorf("RR_DOCKER_HOST must be unix:///path or an http(s) Docker socket-proxy URL")
	}
	return &http.Client{Timeout: 12 * time.Second}, strings.TrimRight(host, "/"), nil
}

func (s *server) reconcileDockerCatalog(ctx context.Context, client *http.Client, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/containers/json?all=1", nil)
	if err != nil { return err }
	resp, err := client.Do(req)
	if err != nil { return err }
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK { return fmt.Errorf("Docker list returned HTTP %d", resp.StatusCode) }
	var containers []dockerContainerSummary
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&containers); err != nil { return fmt.Errorf("decode Docker container list: %w", err) }

	discovered := make(map[string]discoveredGame)
	groupMatches, runningGames, stoppedGames := 0, 0, 0
	for _, container := range containers {
		if container.ID == "" { continue }
		inspectReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/containers/"+url.PathEscape(container.ID)+"/json", nil)
		if err != nil { return err }
		inspectResp, err := client.Do(inspectReq)
		if err != nil { return err }
		if inspectResp.StatusCode != http.StatusOK { inspectResp.Body.Close(); return fmt.Errorf("Docker inspect for %s returned HTTP %d", container.ID, inspectResp.StatusCode) }
		var inspected dockerContainerInspect
		decodeErr := json.NewDecoder(io.LimitReader(inspectResp.Body, 2<<20)).Decode(&inspected)
		inspectResp.Body.Close()
		if decodeErr != nil { return fmt.Errorf("decode Docker inspect for %s: %w", container.ID, decodeErr) }
		labels := inspected.Config.Labels
		group := strings.TrimSpace(labels[catalogLabelPrefix+"group"])
		if group != "Games" {
			continue
		}
		groupMatches++
		name := strings.TrimSpace(labels[catalogLabelPrefix+"name"])
		if !catalogNamePattern.MatchString(name) { log.Printf("ignoring game container with invalid catalog name %q", name); continue }
		game := discoveredGame{
			Name: name,
			Description: strings.TrimSpace(labels[catalogLabelPrefix+"description"]),
			Icon: strings.TrimSpace(labels[catalogLabelPrefix+"icon"]),
			Href: strings.TrimSpace(labels[catalogLabelPrefix+"href"]),
			DemoURL: strings.TrimSpace(labels[catalogLabelPrefix+"integUrlDemo"]),
			ConfigurationURL: strings.TrimSpace(labels[catalogLabelPrefix+"configuration"]),
			BroadcastReceiverURL: strings.TrimSpace(labels[catalogLabelPrefix+"broadcastReceiver"]),
			Running: strings.EqualFold(container.State, "running"),
		}
		// Optional modal destinations must never make an otherwise valid game disappear.
		// Their frontend template path may differ from the Docker container name.
		if game.ConfigurationURL != "" && !validOptionalCatalogURL(game.ConfigurationURL, "/static/games.html") {
			log.Printf("ignoring invalid optional configuration URL for %s", name)
			game.ConfigurationURL = ""
		}
		if game.BroadcastReceiverURL != "" && !validOptionalCatalogURL(game.BroadcastReceiverURL, "/broadcastReceiver") {
			log.Printf("ignoring invalid optional broadcast receiver URL for %s", name)
			game.BroadcastReceiverURL = ""
		}
		if err := validateCatalogGame(game); err != nil {
			log.Printf("ignoring catalog labels for %s: %v (required labels: %sname, %sicon, %shref, %sintegUrlDemo)", name, err, catalogLabelPrefix, catalogLabelPrefix, catalogLabelPrefix, catalogLabelPrefix)
			continue
		}
		if game.Running { runningGames++ } else { stoppedGames++ }
		if previous, ok := discovered[name]; !ok || game.Running { discovered[name] = game } else { _ = previous }
	}
	log.Printf("Docker catalog scan: containers=%d group_matches=%d valid_games=%d running=%d stopped=%d", len(containers), groupMatches, len(discovered), runningGames, stoppedGames)
	if len(containers) > 0 && groupMatches == 0 {
		log.Printf("no containers have label %sgroup=Games; catalog will be empty", catalogLabelPrefix)
	}

	s.mu.Lock()
	if err := s.writeDiscoveredCatalog(discovered); err != nil {
		s.mu.Unlock()
		return err
	}
	version, err := catalogFingerprint(s.root)
	if err == nil && version != s.catalogVersion {
		s.catalogVersion = version
		s.catalogHub.broadcast(catalogEvent{Type: "catalog.updated", Version: version})
	}
	s.mu.Unlock()
	return err
}

func validOptionalCatalogURL(raw, suffix string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	path := strings.TrimRight(u.Path, "/")
	return strings.HasSuffix(path, suffix)
}

func validateCatalogGame(g discoveredGame) error {
	check := func(raw, suffix string) error {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("label URL must be an absolute HTTPS URL")
		}
		if !strings.HasSuffix(u.Path, suffix) || !strings.Contains(u.Path, "/fe/"+g.Name+"/") {
			return fmt.Errorf("label URL has an unexpected path")
		}
		return nil
	}
	if err := check(g.Icon, "/ui/build/assets/thumbnail.avif"); err != nil { return fmt.Errorf("icon: %w", err) }
	if err := check(g.Href, "/demoInteg"); err != nil { return fmt.Errorf("href: %w", err) }
	if err := check(g.DemoURL, "/demoPlayApi"); err != nil { return fmt.Errorf("integUrlDemo: %w", err) }
	return nil
}

func (s *server) writeDiscoveredCatalog(discovered map[string]discoveredGame) error {
	registryPath := env("RR_CATALOG_REGISTRY", filepath.Join(s.root, "game_registry.json"))
	if err := os.MkdirAll(filepath.Dir(registryPath), 0755); err != nil { return fmt.Errorf("create catalog registry directory: %w", err) }
	registry := catalogRegistry{}
	if data, err := os.ReadFile(registryPath); err == nil {
		if err := json.Unmarshal(data, &registry); err != nil { return fmt.Errorf("parse game_registry.json: %w", err) }
	} else if !os.IsNotExist(err) { return err }

	existing := make(map[string]catalogGame)
	for i := 1; ; i++ {
		path := filepath.Join(s.root, fmt.Sprintf("games_page_(%d).json", i))
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) { break }
		if err != nil { return err }
		var page []catalogGame
		if err := json.Unmarshal(data, &page); err != nil { return fmt.Errorf("parse %s: %w", filepath.Base(path), err) }
		for _, game := range page {
			existing[game.Name] = game
			if game.Name != "" && game.ID != "" {
				if _, ok := registry[game.Name]; !ok { registry[game.Name] = game.ID }
			}
		}
	}
	usedIDs := make(map[string]bool)
	for _, id := range registry { usedIDs[id] = true }
	for name := range discovered {
		if registry[name] == "" {
			id, err := newCatalogID(usedIDs)
			if err != nil { return err }
			registry[name] = id
			usedIDs[id] = true
		}
	}

	names := make([]string, 0, len(discovered))
	for name := range discovered { names = append(names, name) }
	sort.Strings(names)
	games := make([]catalogGame, 0, len(names))
	type gameMetrics struct { RTP, MacRoundMultiplier, ConfigHeight, ConfigNumberOfReels string }
	metricsByName := make(map[string]gameMetrics, len(names))
	var metricsMu sync.Mutex
	var metricsWG sync.WaitGroup
	metricsSlots := make(chan struct{}, 8)
	for _, name := range names {
		source := discovered[name]
		metricsWG.Add(1)
		go func(gameName string, gameSource discoveredGame) {
			defer metricsWG.Done()
			metricsSlots <- struct{}{}
			defer func() { <-metricsSlots }()
			rtp, multiplier, height, reels := fetchGameConfiguration(gameSource.ConfigurationURL, gameSource.Href, gameName)
			metricsMu.Lock()
			metricsByName[gameName] = gameMetrics{RTP: rtp, MacRoundMultiplier: multiplier, ConfigHeight: height, ConfigNumberOfReels: reels}
			metricsMu.Unlock()
		}(name, source)
	}
	metricsWG.Wait()
	for _, name := range names {
		source := discovered[name]
		game, ok := existing[name]
		if !ok {
			game = catalogGame{Stars:"★★★★★", Tags:[]string{"new"}, Description:"Casino Game", Badge:"NEW", Symbol:"🎰",
				Colors:map[string]string{"--c1":"#315b2a","--c2":"#111d17","--glow":"#a6e56b66"},
				MarkerColorName:"Amber", MarkerColor:"#ffc45e", DefaultThumbnail:"/thumbnails/default.svg"}
		}
		game.Name = name
		game.ID = registry[name]
		game.LaunchURL = "/g:"+game.ID
		game.ThumbnailURL = source.Icon
		game.CatalogHref = source.Href
		game.ConfigurationURL = source.ConfigurationURL
		game.BroadcastReceiverURL = source.BroadcastReceiverURL
		metrics := metricsByName[name]
		game.RTP, game.MacRoundMultiplier = metrics.RTP, metrics.MacRoundMultiplier
		game.ConfigHeight, game.ConfigNumberOfReels = metrics.ConfigHeight, metrics.ConfigNumberOfReels
		if game.DefaultThumbnail == "" { game.DefaultThumbnail = "/thumbnails/default.svg" }
		if game.Description != "" { game.Description = source.Description } else if source.Description != "" { game.Description = source.Description }
		tags := make([]string, 0, len(game.Tags)+1)
		for _, tag := range game.Tags { if !strings.EqualFold(tag, "Maintenance") { tags = append(tags, tag) } }
		if !source.Running { tags = append(tags, "Maintenance") }
		game.Tags = tags
		if !source.Running { game.Badge = "Maintenance" } else if game.Badge == "Maintenance" { game.Badge = "" }
		games = append(games, game)
	}
	registryData, _ := json.MarshalIndent(registry, "", "  ")
	if err := writeCatalogFile(filepath.Dir(registryPath), filepath.Base(registryPath), append(registryData, '\n')); err != nil { return err }

	integrationsPath := filepath.Join(s.root, "integrations.json")
	integrations := map[string]gameIntegration{}
	if data, err := os.ReadFile(integrationsPath); err == nil {
		if err := json.Unmarshal(data, &integrations); err != nil { return fmt.Errorf("parse integrations.json: %w", err) }
	} else if !os.IsNotExist(err) { return err }
	activeIntegrations := make(map[string]gameIntegration, len(games))
	for _, game := range games {
		integration, ok := integrations[game.ID]
		if !ok {
			timer := 5
			integration = gameIntegration{Handler:"handler_json", HandlerParam:".url", LaunchTimer:&timer, Method:"POST", Endpoint:discovered[game.Name].DemoURL, Headers:[]string{"Content-Type: application/json"}, Body:""}
		} else {
			// The provider's label is authoritative for the demo integration URL.
			integration.Endpoint = discovered[game.Name].DemoURL
		}
		activeIntegrations[game.ID] = integration
	}
	integrationData, _ := json.MarshalIndent(activeIntegrations, "", "  ")
	if err := writeCatalogFile(s.root, "integrations.json", append(integrationData, '\n')); err != nil { return err }

	pageNames := make([]string, 0, (len(games)+8)/9)
	for i := 0; i*9 < len(games); i++ {
		pageNames = append(pageNames, fmt.Sprintf("games_page_(%d).json", i+1))
		end := (i+1)*9; if end > len(games) { end = len(games) }
		data, _ := json.MarshalIndent(games[i*9:end], "", "  ")
		if err := writeCatalogFile(s.root, fmt.Sprintf("games_page_(%d).json", i+1), append(data, '\n')); err != nil { return err }
	}
	indexData, _ := json.MarshalIndent(map[string]any{"pages": pageNames}, "", "  ")
	if err := writeCatalogFile(s.root, "games_index.json", append(indexData, '\n')); err != nil { return err }

	for i := (len(games)+8)/9 + 1; ; i++ {
		path := filepath.Join(s.root, fmt.Sprintf("games_page_(%d).json", i))
		if _, err := os.Stat(path); os.IsNotExist(err) { break } else if err != nil { return err }
		if err := os.Remove(path); err != nil { return err }
	}

	// Keep all 20 random layouts synchronized, including when fewer than nine games remain.
	for layout := 0; layout < 20; layout++ {
		selection := make([]catalogGame, 0, 9)
		if len(games) < 9 {
			selection = append(selection, games...)
		} else {
			start := (layout*7) % len(games)
			for offset := 0; len(selection) < 9; offset++ {
				candidate := games[(start+offset)%len(games)]
				duplicate := false
				for _, chosen := range selection { if chosen.ID == candidate.ID { duplicate = true; break } }
				if !duplicate { selection = append(selection, candidate) }
			}
		}
		data, _ := json.MarshalIndent(selection, "", "  ")
		if err := writeCatalogFile(s.root, fmt.Sprintf("random_(%d).json", layout+1), append(data, '\n')); err != nil { return err }
	}
	return nil
}


// fetchGameConfiguration reads the optional per-container configuration URL.
// The URL must remain on the same HTTPS host and game path as the catalog href.
func fetchGameConfiguration(raw, gameHref, gameName string) (string, string, string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" { return "", "", "", "" }
	cfgURL, err := url.Parse(raw)
	if err != nil || cfgURL.Scheme != "https" || cfgURL.Host == "" || cfgURL.User != nil || cfgURL.Fragment != "" {
		log.Printf("ignoring invalid configuration URL for %s", gameName)
		return "", "", "", ""
	}
	hrefURL, err := url.Parse(gameHref)
	if err != nil || !strings.EqualFold(cfgURL.Host, hrefURL.Host) || !strings.Contains(cfgURL.Path, "/fe/"+gameName+"/") {
		log.Printf("ignoring configuration URL outside the game host/path for %s", gameName)
		return "", "", "", ""
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(cfgURL.String())
	if err != nil { log.Printf("read configuration for %s: %v", gameName, err); return "", "", "", "" }
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 { return "", "", "", "" }
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil || len(data) > 1<<20 { return "", "", "", "" }
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var payload any
	if decoder.Decode(&payload) != nil { return "", "", "", "" }
	return findConfigurationMetric(payload, "rtp"), findConfigurationMetric(payload, "macroundmultiplier"), findEngineGridMetric(payload, "height"), findEngineGridMetric(payload, "reels")
}


func findEngineGridMetric(value any, wanted string) string {
	switch item := value.(type) {
	case map[string]any:
		for key, child := range item {
			if strings.EqualFold(key, "engine") {
				if engine, ok := child.(map[string]any); ok {
					switch wanted {
					case "height":
						for engineKey, engineValue := range engine {
							if strings.EqualFold(engineKey, "height") {
								switch v := engineValue.(type) {
								case json.Number:
									return v.String()
								case string:
									return strings.TrimSpace(v)
								}
							}
						}
					case "reels":
						for engineKey, engineValue := range engine {
							if strings.EqualFold(engineKey, "reels") {
								if reels, ok := engineValue.([]any); ok {
									return strconv.Itoa(len(reels))
								}
							}
						}
					}
				}
			}
		}
		for _, child := range item {
			if found := findEngineGridMetric(child, wanted); found != "" {
				return found
			}
		}
	case []any:
		for _, child := range item {
			if found := findEngineGridMetric(child, wanted); found != "" {
				return found
			}
		}
	}
	return ""
}

func findConfigurationMetric(value any, wanted string) string {
	normalize := func(key string) string {
		return strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(key))
	}
	readScalar := func(value any) string {
		switch v := value.(type) {
		case json.Number:
			return v.String()
		case string:
			return strings.TrimSpace(v)
		}
		return ""
	}
	switch item := value.(type) {
	case map[string]any:
		for key, child := range item {
			normalized := normalize(key)
			if normalized == wanted {
				if result := readScalar(child); result != "" { return result }
			}
			// Support dimensions nested under a Config object, e.g.
			// "Config": {"Height": 3, "number of reels": 5}.
			if normalized == "config" {
				if config, ok := child.(map[string]any); ok {
					nestedKey := ""
					switch wanted {
					case "configheight":
						nestedKey = "height"
					case "confignumberofreels":
						nestedKey = "numberofreels"
					}
					for configKey, configValue := range config {
						if normalize(configKey) == nestedKey {
							if result := readScalar(configValue); result != "" { return result }
						}
					}
				}
			}
		}
		for _, child := range item {
			if found := findConfigurationMetric(child, wanted); found != "" { return found }
		}
	case []any:
		for _, child := range item {
			if found := findConfigurationMetric(child, wanted); found != "" { return found }
		}
	}
	return ""
}

func newCatalogID(used map[string]bool) (string, error) {
	for attempt := 0; attempt < 100; attempt++ {
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil { return "", err }
		id := make([]byte, 8)
		for i, b := range raw { id[i] = catalogIDAlphabet[int(b)%len(catalogIDAlphabet)] }
		candidate := string(id)
		if !used[candidate] { return candidate, nil }
	}
	return "", fmt.Errorf("could not allocate a unique casino game ID")
}

func writeCatalogFile(dir, name string, data []byte) error {
	path := filepath.Join(dir, name)
	if current, err := os.ReadFile(path); err == nil {
		if string(current) == string(data) {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return atomicReplace(dir, name, data)
}


// catalogFingerprint changes only when the generated catalog JSON changes.
func catalogFingerprint(root string) (string, error) {
	h := sha256.New()
	data, err := os.ReadFile(filepath.Join(root, "games_index.json"))
	if err != nil { return "", err }
	_, _ = h.Write([]byte("games_index.json"))
	_, _ = h.Write(data)
	for i := 1; ; i++ {
		name := fmt.Sprintf("games_page_(%d).json", i)
		data, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) { break }
		if err != nil { return "", err }
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(data)
	}
	for i := 1; i <= 20; i++ {
		name := fmt.Sprintf("random_(%d).json", i)
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil { return "", err }
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}


type catalogPageResponse struct {
	Games []catalogGame `json:"games"`
	Total int `json:"total"`
	Page int `json:"page"`
	PageSize int `json:"page_size"`
	TotalPages int `json:"total_pages"`
}

func (s *server) catalogPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "use GET to browse the game catalog")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > 120 {
		writeError(w, http.StatusBadRequest, "search query is too long")
		return
	}
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 { page = 1 }
	pageSize, err := strconv.Atoi(r.URL.Query().Get("page_size"))
	if err != nil || pageSize < 1 { pageSize = 9 }
	if pageSize > 500 { pageSize = 500 }

	s.mu.Lock()
	defer s.mu.Unlock()
	var all []catalogGame
	for i := 1; ; i++ {
		path := filepath.Join(s.root, fmt.Sprintf("games_page_(%d).json", i))
		data, readErr := os.ReadFile(path)
		if os.IsNotExist(readErr) { break }
		if readErr != nil {
			writeError(w, http.StatusInternalServerError, "could not read game catalog")
			return
		}
		var games []catalogGame
		if json.Unmarshal(data, &games) != nil {
			writeError(w, http.StatusInternalServerError, "game catalog data is invalid")
			return
		}
		all = append(all, games...)
	}
	needle := strings.ToLower(query)
	filter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("filter")))
	if filter == "" { filter = "all" }
	if filter != "all" && filter != "new" && filter != "favorites" {
		writeError(w, http.StatusBadRequest, "invalid catalog filter")
		return
	}
	favoriteNames := map[string]bool{}
	if raw := r.URL.Query().Get("favorite_names"); raw != "" {
		var names []string
		if len(raw) > 16000 || json.Unmarshal([]byte(raw), &names) != nil {
			writeError(w, http.StatusBadRequest, "invalid favorite list")
			return
		}
		for _, name := range names {
			if len(name) <= 200 { favoriteNames[strings.ToLower(name)] = true }
		}
	}
	filtered := make([]catalogGame, 0, len(all))
	for _, game := range all {
		if needle != "" && !strings.Contains(strings.ToLower(game.Name), needle) { continue }
		if filter == "new" {
			isNew := false
			for _, tag := range game.Tags { if strings.EqualFold(tag, "new") { isNew = true; break } }
			if !isNew { continue }
		}
		if filter == "favorites" && !favoriteNames[strings.ToLower(game.Name)] { continue }
		filtered = append(filtered, game)
	}
	total := len(filtered)
	shuffle := r.URL.Query().Get("shuffle") == "1"
	if shuffle {
		// Cryptographically sourced Fisher-Yates shuffle; the category/search
		// filters above are applied before selecting the requested page size.
		for i := len(filtered) - 1; i > 0; i-- {
			j, randomErr := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
			if randomErr != nil {
				writeError(w, http.StatusInternalServerError, "could not shuffle game catalog")
				return
			}
			swapIndex := int(j.Int64())
			filtered[i], filtered[swapIndex] = filtered[swapIndex], filtered[i]
		}
		page = 1
	}
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 { totalPages = 1 }
	if page > totalPages { page = totalPages }
	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total { start = total }
	if end > total { end = total }
	result := catalogPageResponse{Games: filtered[start:end], Total: total, Page: page, PageSize: pageSize, TotalPages: totalPages}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(result)
}
