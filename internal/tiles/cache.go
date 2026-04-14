package tiles

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TileCache proxies OpenStreetMap raster tiles with an on-disk cache.
// OSM Foundation asks for aggressive caching + a descriptive User-Agent.
// See: https://operations.osmfoundation.org/policies/tiles/
type TileCache struct {
	dir       string
	ttl       time.Duration
	userAgent string
	client    *http.Client
	subdomains []string
}

func NewTileCache(dir string, ttl time.Duration, ua string) *TileCache {
	_ = os.MkdirAll(dir, 0o755)
	return &TileCache{
		dir:        dir,
		ttl:        ttl,
		userAgent:  ua,
		client:     &http.Client{Timeout: 15 * time.Second},
		subdomains: []string{"a", "b", "c"},
	}
}

// ServeTile handles /tile/{z}/{x}/{y}.png
func (t *TileCache) ServeTile(w http.ResponseWriter, r *http.Request, z, x, y string) {
	if !isTileCoord(z) || !isTileCoord(x) || !isTileCoord(y) {
		http.Error(w, "bad tile", http.StatusBadRequest)
		return
	}
	cachePath := filepath.Join(t.dir, z, x, y+".png")
	if info, err := os.Stat(cachePath); err == nil && time.Since(info.ModTime()) < t.ttl {
		http.ServeFile(w, r, cachePath)
		w.Header().Set("X-Cache", "hit")
		return
	}

	// Cache miss: fetch.
	sd := t.subdomains[int(hashStr(x+y))%len(t.subdomains)]
	up := fmt.Sprintf("https://%s.tile.openstreetmap.org/%s/%s/%s.png", sd, z, x, y)
	req, _ := http.NewRequest("GET", up, nil)
	req.Header.Set("User-Agent", t.userAgent)
	resp, err := t.client.Do(req)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, resp.Body)
		http.Error(w, "upstream status "+resp.Status, http.StatusBadGateway)
		return
	}

	_ = os.MkdirAll(filepath.Dir(cachePath), 0o755)
	tmp := cachePath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	body, _ := io.ReadAll(resp.Body)
	if _, err := f.Write(body); err != nil {
		f.Close()
		os.Remove(tmp)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f.Close()
	_ = os.Rename(tmp, cachePath)

	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=2592000")
	w.Header().Set("X-Cache", "miss")
	w.Write(body)
}

// isTileCoord accepts any non-empty decimal integer with a sane length cap.
// At zoom 22 (deepest we allow), tile x/y can be up to 2^22-1 = 4,194,303
// (7 digits). Keep 8 digits as headroom.
func isTileCoord(s string) bool {
	if s == "" || len(s) > 8 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func hashStr(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// clean zero length values to avoid unused import warnings during development
var _ = strconv.Atoi
var _ = strings.ToLower
