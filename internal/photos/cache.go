package photos

import (
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PhotoCache proxies arbitrary aircraft photo URLs with an on-disk cache,
// restricted to known photo hosts for safety.
type PhotoCache struct {
	dir       string
	ttl       time.Duration
	userAgent string
	client    *http.Client

	allowedHosts map[string]bool
}

func NewPhotoCache(dir string, ttl time.Duration, ua string) *PhotoCache {
	_ = os.MkdirAll(dir, 0o755)
	return &PhotoCache{
		dir:       dir,
		ttl:       ttl,
		userAgent: ua,
		client:    &http.Client{Timeout: 15 * time.Second},
		allowedHosts: map[string]bool{
			"www.planespotters.net":   true,
			"tiles.planespotters.net": true,
			"cdn.planespotters.net":   true,
			"www.jetphotos.com":       true,
			"cdn.jetphotos.com":       true,
			"airport-data.com":        true,
			"www.airport-data.com":    true,
		},
	}
}

// ServePhoto handles /photo?url=<urlencoded>
func (p *PhotoCache) ServePhoto(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	if raw == "" {
		http.Error(w, "missing url", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		http.Error(w, "bad url", http.StatusBadRequest)
		return
	}
	if !p.allowedHosts[strings.ToLower(u.Host)] {
		http.Error(w, "host not allowed: "+u.Host, http.StatusForbidden)
		return
	}

	sum := sha1.Sum([]byte(raw))
	key := hex.EncodeToString(sum[:])
	ext := filepath.Ext(u.Path)
	if ext == "" || len(ext) > 5 {
		ext = ".jpg"
	}
	cachePath := filepath.Join(p.dir, key[:2], key+ext)

	if info, err := os.Stat(cachePath); err == nil && time.Since(info.ModTime()) < p.ttl {
		http.ServeFile(w, r, cachePath)
		w.Header().Set("X-Cache", "hit")
		return
	}

	req, _ := http.NewRequest("GET", raw, nil)
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "image/*")
	resp, err := p.client.Do(req)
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

	body, _ := io.ReadAll(resp.Body)
	_ = os.MkdirAll(filepath.Dir(cachePath), 0o755)
	tmp := cachePath + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err == nil {
		_ = os.Rename(tmp, cachePath)
	}

	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/jpeg"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=2592000")
	w.Header().Set("X-Cache", "miss")
	w.Write(body)
}
