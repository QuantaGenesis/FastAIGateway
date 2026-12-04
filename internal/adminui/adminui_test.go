package adminui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesStaticAssets(t *testing.T) {
	h := Handler()
	for _, tc := range []struct {
		path        string
		wantCode    int
		wantContain string
	}{
		{"/admin", http.StatusOK, "<title>Fast AI gateway</title>"},
		{"/admin/", http.StatusOK, "/admin/style.css"},
		{"/admin/style.css", http.StatusOK, "--primary:"},
		{"/admin/js/api.js", http.StatusOK, "FG.api"},
		{"/admin/js/components.js", http.StatusOK, "FG.cooldownBadge"},
		{"/admin/js/examples.js", http.StatusOK, "FG.requestExamples"},
		{"/admin/js/pages.js", http.StatusOK, "FG.pages.combos"},
		{"/admin/js/app.js", http.StatusOK, "FG.pages"},
		{"/other", http.StatusNotFound, ""},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: got status %d, want %d", tc.path, rec.Code, tc.wantCode)
		}
		if tc.wantContain != "" && !strings.Contains(rec.Body.String(), tc.wantContain) {
			t.Fatalf("%s: body missing %q", tc.path, tc.wantContain)
		}
	}
}
