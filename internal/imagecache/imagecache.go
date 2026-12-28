// SPDX-License-Identifier: GPL-3.0-or-later

// Package imagecache fetches remote images (covers) once and keeps them on
// disk, so browsers never fetch from metadata or source sites themselves:
// that would leak users' addresses and referrers, and many sites refuse
// hotlinking anyway.
package imagecache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// MaxBytes caps one image.
const MaxBytes = 15 << 20

// ErrNotImage is a response that isn't an image.
var ErrNotImage = errors.New("imagecache: not an image")

// Cache is a directory of fetched images, keyed by a hash of their URL.
// It is rebuildable: deleting the directory only costs refetches.
type Cache struct {
	dir string
	hc  *http.Client

	mu      sync.Mutex
	flights map[string]*flight
}

// flight is an image on its way, for everyone who asked for it.
type flight struct {
	callers  int
	fetching bool               // its turn has come: it goes on without callers
	giveUp   context.CancelFunc // ends the wait for its turn
	done     chan struct{}      // closed when img and err are set
	img      Image
	err      error
}

// fetchTimeout is how long an image waits for its turn at most, and how long
// its fetch may take then.
const fetchTimeout = 30 * time.Second

// New returns a cache in dir.
func New(dir string) *Cache {
	return &Cache{dir: dir, flights: map[string]*flight{}, hc: &http.Client{
		Timeout: fetchTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			MaxIdleConnsPerHost:   4,
		},
	}}
}

// SetHTTPClient replaces the HTTP client (tests).
func (c *Cache) SetHTTPClient(hc *http.Client) { c.hc = hc }

// Image is a cached image.
type Image struct {
	Path        string
	ContentType string
	ModTime     time.Time
}

func (c *Cache) paths(rawURL string) (data, meta string) {
	sum := sha256.Sum256([]byte(rawURL))
	key := hex.EncodeToString(sum[:])
	base := filepath.Join(c.dir, key[:2], key)
	return base, base + ".type"
}

// Fetcher produces an image: its content type and bytes.
type Fetcher func(ctx context.Context) (contentType string, body io.Reader, err error)

// Turn waits until an image may be fetched. done is called after the fetch.
type Turn func(ctx context.Context) (done func(), err error)

// Get returns the image at rawURL, fetching it over HTTP on first use.
func (c *Cache) Get(ctx context.Context, rawURL string) (Image, error) {
	return c.GetWith(ctx, rawURL, func(ctx context.Context) (string, io.Reader, error) {
		return c.fetchHTTP(ctx, rawURL)
	})
}

// GetWith returns the image cached under key, calling fetch on first use.
// Concurrent requests for the same key share one fetch.
func (c *Cache) GetWith(ctx context.Context, key string, fetch Fetcher) (Image, error) {
	return c.get(ctx, key, 0, nil, fetch)
}

// GetInTurn is GetWith for an image that has to wait for its turn first. When
// everyone who asked for it leaves before that, it isn't fetched.
func (c *Cache) GetInTurn(ctx context.Context, key string, turn Turn, fetch Fetcher) (Image, error) {
	return c.get(ctx, key, 0, turn, fetch)
}

// GetFresh is GetWith for images that may change: one cached longer than
// maxAge (0: forever) is fetched again, and kept when that fails.
func (c *Cache) GetFresh(ctx context.Context, key string, maxAge time.Duration, fetch Fetcher) (Image, error) {
	return c.get(ctx, key, maxAge, nil, fetch)
}

func (c *Cache) get(ctx context.Context, key string, maxAge time.Duration, turn Turn, fetch Fetcher) (Image, error) {
	data, meta := c.paths(key)
	now := func() (img Image, cached, fresh bool) {
		img, cached = c.cached(data, meta)
		return img, cached, cached && (maxAge <= 0 || time.Since(img.ModTime) < maxAge)
	}
	if img, _, fresh := now(); fresh {
		return img, nil
	}
	c.mu.Lock()
	f := c.flights[data]
	if f == nil {
		// It outlives a cancelled caller: others may wait for it.
		fctx := context.WithoutCancel(ctx)
		wait, giveUp := context.WithTimeout(fctx, fetchTimeout)
		// Without a turn to wait for it is always fetched, as those who left
		// may ask again.
		f = &flight{fetching: turn == nil, giveUp: giveUp, done: make(chan struct{})}
		c.flights[data] = f
		go c.fly(f, data, func() (Image, error) {
			stale, cached, fresh := now()
			if fresh {
				return stale, nil
			}
			img, err := c.fetch(fctx, wait, f, turn, fetch, data, meta)
			if err != nil && cached {
				return stale, nil // better an old image than none
			}
			return img, err
		})
	}
	f.callers++
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.img, f.err
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if f.callers--; f.callers == 0 && !f.fetching {
		f.giveUp()
		c.land(f, data)
	}
	return Image{}, ctx.Err()
}

// fly runs get, the work of f, and hands out what it gives.
func (c *Cache) fly(f *flight, data string, get func() (Image, error)) {
	defer func() {
		if p := recover(); p != nil {
			f.err = fmt.Errorf("imagecache: fetch: panic: %v", p)
		}
		f.giveUp()
		c.mu.Lock()
		c.land(f, data)
		c.mu.Unlock()
		close(f.done)
	}()
	f.img, f.err = get()
}

// land lets the next one who asks start anew. Call with c.mu held.
func (c *Cache) land(f *flight, data string) {
	if c.flights[data] == f {
		delete(c.flights, data)
	}
}

// fetch fetches and stores an image when its turn has come; wait ends the
// wait for that.
func (c *Cache) fetch(ctx, wait context.Context, f *flight, turn Turn, fetch Fetcher, data, meta string) (Image, error) {
	if turn != nil {
		done, err := turn(wait)
		if err != nil {
			return Image{}, err
		}
		defer done()
		c.mu.Lock()
		f.fetching = f.callers > 0
		wanted := f.fetching
		c.mu.Unlock()
		if !wanted {
			return Image{}, context.Canceled
		}
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	ct, body, err := fetch(ctx)
	if err != nil {
		return Image{}, err
	}
	if rc, ok := body.(io.Closer); ok {
		defer rc.Close()
	}
	return c.store(ct, body, data, meta)
}

func (c *Cache) cached(data, meta string) (Image, bool) {
	st, err := os.Stat(data)
	if err != nil {
		return Image{}, false
	}
	ct, err := os.ReadFile(meta) //nolint:gosec // path built from a hash
	if err != nil {
		return Image{}, false
	}
	return Image{Path: data, ContentType: string(ct), ModTime: st.ModTime()}, true
}

func (c *Cache) fetchHTTP(ctx context.Context, rawURL string) (string, io.Reader, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", nil, fmt.Errorf("imagecache: unsupported URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/*;q=0.8")
	res, err := c.hc.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("imagecache: fetch: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return "", nil, fmt.Errorf("imagecache: fetch: status %d", res.StatusCode)
	}
	return res.Header.Get("Content-Type"), res.Body, nil
}

// store checks the content type and writes the image atomically.
func (c *Cache) store(contentType string, body io.Reader, data, meta string) (Image, error) {
	ct, _, _ := mime.ParseMediaType(contentType)
	if !strings.HasPrefix(ct, "image/") || ct == "image/svg+xml" {
		// SVG can carry scripts; it is never served from our origin.
		return Image{}, ErrNotImage
	}
	if err := os.MkdirAll(filepath.Dir(data), 0o750); err != nil {
		return Image{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(data), ".tmp-*")
	if err != nil {
		return Image{}, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, io.LimitReader(body, MaxBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Image{}, fmt.Errorf("imagecache: fetch: %w", err)
	}
	if n > MaxBytes {
		return Image{}, fmt.Errorf("imagecache: image larger than %d bytes", MaxBytes)
	}
	if err := os.WriteFile(meta, []byte(ct), 0o600); err != nil {
		return Image{}, err
	}
	if err := os.Rename(tmp.Name(), data); err != nil {
		return Image{}, err
	}
	st, err := os.Stat(data)
	if err != nil {
		return Image{}, err
	}
	return Image{Path: data, ContentType: ct, ModTime: st.ModTime()}, nil
}
