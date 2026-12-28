package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	New(Options{Log: discard()}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestHomePage(t *testing.T) {
	rec := get(t, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("Content-Security-Policy = %q", csp)
	}
	for _, link := range []string{
		"https://play.google.com/store/apps/details?id=com.armanmaurya.internetradio",
		"https://f-droid.org/en/packages/com.armanmaurya.internetradio/",
		"/device",
	} {
		if !strings.Contains(rec.Body.String(), `href="`+link+`"`) {
			t.Errorf("no link to %s", link)
		}
	}
}

func TestHomePageStylesheet(t *testing.T) {
	rec := get(t, "/static/site.css")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/css; charset=utf-8" {
		t.Errorf("status = %d, Content-Type = %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestUnknownPathIsStillNotFound(t *testing.T) {
	for _, path := range []string{"/nothing", "/static/", "/index.html"} {
		rec := get(t, path)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
			t.Errorf("%s: status = %d, body = %s", path, rec.Code, rec.Body)
		}
	}
}
