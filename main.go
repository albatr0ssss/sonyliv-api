package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
)

const (
	sourceURL   = "http://103.151.60.162:2122/watch/list"
	streamBase  = "http://103.151.60.162:2122/play"
	deviceParam = "web-8y3u6q2c"
	cacheTTL    = 1 * time.Hour
)

// Channel represents each channel object in the source JSON
type Channel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Group  string `json:"group"`
	Logo   string `json:"logo"`
	Online bool   `json:"online"`
}

// WatchListResponse represents the root JSON payload
type WatchListResponse struct {
	Name     string    `json:"name"`
	Version  string    `json:"version"`
	Token    string    `json:"token"`
	Buffer   int       `json:"buffer"`
	Channels []Channel `json:"channels"`
}

// PlaylistCache handles thread-safe 1-hour caching
type PlaylistCache struct {
	mu        sync.RWMutex
	content   string
	expiresAt time.Time
}

var (
	cache      = &PlaylistCache{}
	httpClient *resty.Client
)

func init() {
	httpClient = resty.New().
		SetTimeout(10*time.Second).
		SetRetryCount(2).
		SetRetryWaitTime(500*time.Millisecond).
		SetHeader("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
}

// fetchAndBuildPlaylist fetches live JSON via Resty and formats it into M3U
func fetchAndBuildPlaylist() (string, error) {
	var data WatchListResponse

	resp, err := httpClient.R().
		SetResult(&data).
		Get(sourceURL)

	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	if resp.IsError() {
		return "", fmt.Errorf("upstream returned status %d", resp.StatusCode())
	}
	if data.Token == "" {
		return "", fmt.Errorf("empty token received from source")
	}

	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")

	for _, ch := range data.Channels {
		// Skip offline channels if needed, or keep all online ones
		if !ch.Online {
			continue
		}

		// Clean channel name and group to prevent M3U formatting issues
		name := strings.TrimSpace(ch.Name)
		group := strings.TrimSpace(ch.Group)
		if group == "" {
			group = "Live TV"
		}

		// Write EXTINF metadata line
		sb.WriteString(fmt.Sprintf("#EXTINF:-1 tvg-id=\"%s\" tvg-logo=\"%s\" group-title=\"%s\",%s\n",
			ch.ID, ch.Logo, group, name))

		// Construct stream URL using dynamic channel ID and token
		streamURL := fmt.Sprintf("%s/%s/web.m3u8?device=%s&token=%s\n",
			streamBase, ch.ID, deviceParam, data.Token)
		sb.WriteString(streamURL)
	}

	return sb.String(), nil
}

// getPlaylist returns cached M3U if valid, otherwise refreshes it
func getPlaylist() (string, bool, error) {
	// Fast path: check read lock for valid cache
	cache.mu.RLock()
	if cache.content != "" && time.Now().Before(cache.expiresAt) {
		content := cache.content
		cache.mu.RUnlock()
		return content, true, nil
	}
	cache.mu.RUnlock()

	// Slow path: acquire write lock to refresh cache
	cache.mu.Lock()
	defer cache.mu.Unlock()

	// Double-check in case another concurrent request already refreshed it
	if cache.content != "" && time.Now().Before(cache.expiresAt) {
		return cache.content, true, nil
	}

	log.Println("[INFO] Cache expired or empty. Fetching fresh playlist from upstream...")
	playlist, err := fetchAndBuildPlaylist()
	if err != nil {
		// Fallback to stale cache if upstream temporarily fails
		if cache.content != "" {
			log.Printf("[WARN] Upstream fetch failed (%v), serving stale cache.", err)
			return cache.content, true, nil
		}
		return "", false, err
	}

	cache.content = playlist
	cache.expiresAt = time.Now().Add(cacheTTL)
	log.Printf("[INFO] Playlist updated and cached until %s", cache.expiresAt.Format(time.RFC3339))

	return playlist, false, nil
}

func playlistHandler(w http.ResponseWriter, r *http.Request) {
	playlist, fromCache, err := getPlaylist()
	if err != nil {
		log.Printf("[ERROR] Failed to generate playlist: %v", err)
		http.Error(w, "Failed to generate playlist", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline; filename=\"channels.m3u\"")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if fromCache {
		w.Header().Set("X-Cache", "HIT")
	} else {
		w.Header().Set("X-Cache", "MISS")
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(playlist))
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/channels.m3u", playlistHandler)
	mux.HandleFunc("/health", healthHandler)

	server := &http.Server{
		Addr:         ":" + port,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
	}

	log.Printf("[INFO] Server starting on port %s...", port)
	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("[FATAL] Server crashed: %v", err)
	}
}
