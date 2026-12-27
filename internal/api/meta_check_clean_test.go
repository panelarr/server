// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// What the metadata service says about a failed check is cleaned before it is
// shown.
func TestMetaCheckFailedDetailIsCleaned(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()

	// Answers every gRPC call with an error.
	bad := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "13")
		w.Header().Set("Grpc-Message", "open http://user:hunter2@db.example.com/x failed, password: hunter3"+strings.Repeat(" again", 100)+" the end")
	}))
	bad.Config.Protocols = new(http.Protocols)
	bad.Config.Protocols.SetUnencryptedHTTP2(true)
	bad.Start()
	t.Cleanup(bad.Close)

	p := admin.expectProblem(http.MethodPut, "/api/v1/system/meta", map[string]string{"url": bad.URL, "api_key": "x"}, 422, "meta_check_failed")
	if p.Detail == nil {
		t.Fatalf("problem %+v", p)
	}
	d := *p.Detail
	for _, want := range []string{"answered with an error", "(URL)", "password: (hidden)", "…", "the end."} {
		if !strings.Contains(d, want) {
			t.Errorf("detail lacks %q: %s", want, d)
		}
	}
	if strings.Contains(d, "hunter") || len(d) > 450 {
		t.Errorf("detail not cleaned: %s", d)
	}
}
