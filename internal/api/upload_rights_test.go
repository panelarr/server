// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
)

// heldFile gives nothing until it is released: an upload that takes long.
type heldFile struct {
	release <-chan struct{}
	r       io.Reader
}

func (f *heldFile) Read(p []byte) (int, error) {
	<-f.release
	return f.r.Read(p)
}

// waitUploads waits until the server is reading as many uploads as n.
func waitUploads(t *testing.T, h *harness, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		files, err := filepath.Glob(filepath.Join(h.uploads, "panelarr-import-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d uploads held by the server, want %d", len(files), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An upload is judged again when the file has arrived: a session, key or
// account that stopped being good meanwhile creates nothing.
func TestUploadIsJudgedAgainWhenTheFileHasArrived(t *testing.T) {
	t.Parallel()
	const list = `{"name":"Held","items":[{"ref":"1","title":"The Lantern Keeper"}]}`
	kinds := []struct {
		name, path string
		file       []byte
	}{
		{"backup", "/api/v1/me/imports", importBackup().File()},
		{"list", listsPath + "/upload", []byte(list)},
	}
	cases := []struct {
		name string
		// key uploads with an API key instead of the session.
		key    bool
		change func(t *testing.T, f importFixture)
		status int
		code   string
	}{
		{"session ended", false, func(t *testing.T, f importFixture) {
			call[any](f.user, http.MethodPost, "/api/v1/auth/logout", nil, http.StatusNoContent)
		}, http.StatusUnauthorized, "unauthenticated"},
		{"account disabled", false, disableReader, http.StatusUnauthorized, "unauthenticated"},
		{"key revoked", true, func(t *testing.T, f importFixture) {
			keys := call[apigen.ApiKeyList](f.user, http.MethodGet, "/api/v1/me/api-keys", nil, http.StatusOK)
			call[any](f.user, http.MethodDelete, "/api/v1/me/api-keys/"+keys.ApiKeys[0].Id.String(), nil, http.StatusNoContent)
		}, http.StatusUnauthorized, "invalid_api_key"},
		{"account of the key disabled", true, disableReader, http.StatusUnauthorized, "invalid_api_key"},
	}
	for _, kind := range kinds {
		for _, tc := range cases {
			t.Run(kind.name+", "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newImportFixture(t, false)
				// A second client, so that logging out doesn't touch the
				// one the upload is sent with.
				uploader := f.user
				if tc.key {
					uploader = f.h.keyClient(f.user.newAPIKey("read", "write"))
				}
				release := make(chan struct{})
				answer := make(chan response, 1)
				go func() {
					answer <- uploader.uploadTo(kind.path, "file", &heldFile{release, bytes.NewReader(kind.file)})
				}()
				waitUploads(t, f.h, 1)
				tc.change(t, f)
				close(release)
				res := <-answer
				if res.status != tc.status || res.problem(t).Code != tc.code {
					t.Errorf("answer %d %s, want %d %s", res.status, res.body, tc.status, tc.code)
				}
				waitUploads(t, f.h, 0)
				nothingImported(t, f.h, f.userID)
			})
		}
	}
}

func disableReader(t *testing.T, f importFixture) {
	t.Helper()
	call[apigen.User](f.admin, http.MethodPatch, "/api/v1/users/"+f.userID.String(), map[string]any{"disabled": true}, http.StatusOK)
}

func nothingImported(t *testing.T, h *harness, user uuid.UUID) {
	t.Helper()
	n, err := h.st.CountImports(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d imports were created", n)
	}
	if left, err := os.ReadDir(h.uploads); err != nil || len(left) != 0 {
		t.Errorf("files left: %v, %v", left, err)
	}
}
