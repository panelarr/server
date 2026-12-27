// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/panelarr/source-api/sdk/plugin"
)

// iconClient fetches icons. It stops at a redirect to another address: where
// an icon may be fetched from depends on it (see [Host.icon]).
var iconClient = &http.Client{
	Timeout: callTimeout,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxIconRedirects || !sameAddress(req.URL, via[0].URL) {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

const maxIconRedirects = 10

func sameAddress(a, b *url.URL) bool { return a.Scheme == b.Scheme && a.Host == b.Host }

// Icon fetches a package's icon from ref, its icon URL as the plugin gave it:
// a path relative to the plugin's address (served by the plugin over HTTP with
// the API's credentials), or an absolute URL. The plugin's key goes only to
// the plugin's own address. Icons never go through the image RPC, which is
// for covers and pages.
func (h *Host) Icon(ctx context.Context, id, pkg, ref string) (string, io.Reader, error) {
	profile, err := h.profileOf(ctx, id, pkg, "")
	if err != nil {
		return "", nil, err
	}
	return h.icon(ctx, id, ref, noSource, profile)
}

// profileOf is the ID of the network profile in force for a source, or for a
// package when sourceID is empty; "" for none, and for a plugin that doesn't
// take profiles.
func (h *Host) profileOf(ctx context.Context, pluginID, pkg, sourceID string) (string, error) {
	p, _, err := h.enabled(ctx, pluginID)
	if err != nil {
		return "", err
	}
	if h.net == nil || !AcceptsProfiles(p.Info) {
		return "", nil
	}
	res, err := h.net.Resolver(ctx)
	if err != nil {
		return "", err
	}
	return res.Source(sourceID, pluginID, pkg).ProfileID, nil
}

// icon fetches an icon for sc. From the plugin's own address it is a request
// to the plugin like any other. From anywhere else the server fetches it
// itself: through the proxy of the network profile when there is one, and not
// at all (ErrNotFound) when the profile has no proxy, since an icon isn't
// worth a request that leaves the profile out.
func (h *Host) icon(ctx context.Context, id, ref string, sc scope, profile string) (string, io.Reader, error) {
	p, _, err := h.enabled(ctx, id)
	if err != nil {
		return "", nil, err
	}
	base, err := url.Parse(p.Url)
	if err != nil {
		return "", nil, err
	}
	rel, err := url.Parse(ref)
	if err != nil {
		return "", nil, ErrNotFound
	}
	u := base.ResolveReference(rel)
	if sameAddress(u, base) {
		key, err := h.open(p.ApiKey)
		if err != nil {
			return "", nil, err
		}
		var (
			ct   string
			data []byte
			next *url.URL
		)
		err = h.use(ctx, id, sc, func(ctx context.Context, r request) error {
			header := http.Header{}
			if key != "" {
				header.Set("Authorization", "Bearer "+key)
			}
			if r.instance != "" {
				header.Set(plugin.ExpectInstanceHeader, r.instance)
			}
			var err error
			ct, data, next, err = fetchIcon(ctx, iconClient, u, header)
			return err
		})
		if err != nil {
			return "", nil, err
		}
		if next == nil {
			return ct, bytes.NewReader(data), nil
		}
		u = next
	}
	hc, err := h.outsideClient(ctx, profile)
	if err != nil {
		return "", nil, err
	}
	if hc != iconClient {
		defer hc.CloseIdleConnections()
	}
	for range maxIconRedirects {
		ct, data, next, err := fetchIcon(ctx, hc, u, http.Header{})
		if err != nil && profile != "" && !errors.Is(err, ErrNotFound) {
			// The error may quote the proxy.
			return "", nil, errors.New("plugins: icon: the request through the network profile's proxy failed")
		}
		if err != nil {
			return "", nil, err
		}
		if next == nil {
			return ct, bytes.NewReader(data), nil
		}
		u = next
	}
	return "", nil, errors.New("plugins: icon: too many redirects")
}

// outsideClient reaches addresses other than a plugin's under a network
// profile ("" for none).
func (h *Host) outsideClient(ctx context.Context, profile string) (*http.Client, error) {
	if profile == "" {
		return iconClient, nil
	}
	prof, err := h.net.SourceProfile(ctx, profile, false)
	if err != nil {
		return nil, err
	}
	px := prof.GetProxy()
	if px == nil {
		return nil, fmt.Errorf("%w: icons elsewhere aren't fetched without the network profile", ErrNotFound)
	}
	pu, err := url.Parse(px.GetUrl())
	if err != nil {
		return nil, errors.New("plugins: icon: the proxy's address is unusable")
	}
	if px.GetUsername() != "" {
		pu.User = url.UserPassword(px.GetUsername(), px.GetPassword())
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(pu)
	return &http.Client{Transport: tr, Timeout: callTimeout, CheckRedirect: iconClient.CheckRedirect}, nil
}

// fetchIcon gets one icon. next is where it redirected to, at another address.
func fetchIcon(ctx context.Context, hc *http.Client, u *url.URL, header http.Header) (ct string, data []byte, next *url.URL, err error) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", nil, nil, ErrNotFound
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", nil, nil, err
	}
	req.Header = header
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/*;q=0.8")
	res, err := hc.Do(req)
	if err != nil {
		return "", nil, nil, fmt.Errorf("plugins: icon: %w", err)
	}
	defer res.Body.Close()
	if plugin.InstanceChangedResponse(res) {
		return "", nil, nil, plugin.ErrInstanceChanged()
	}
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		// E.g. a plugin hiding sources in a language turned off.
		return "", nil, nil, fmt.Errorf("%w: no icon there", ErrNotFound)
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if next, err = res.Location(); err == nil && !sameAddress(next, res.Request.URL) {
			return "", nil, next, nil
		}
		fallthrough
	default:
		return "", nil, nil, fmt.Errorf("plugins: icon: status %d", res.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(res.Body, MaxIconBytes+1))
	if err != nil {
		return "", nil, nil, fmt.Errorf("plugins: icon: %w", err)
	}
	if len(data) > MaxIconBytes {
		return "", nil, nil, fmt.Errorf("plugins: icon larger than %d bytes", MaxIconBytes)
	}
	return res.Header.Get("Content-Type"), data, nil, nil
}
