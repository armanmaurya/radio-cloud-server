package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAssetLinks(t *testing.T) {
	h := New(Options{Log: discard()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/assetlinks.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	const want = `[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"com.armanmaurya.internetradio","sha256_cert_fingerprints":["CE:A0:D7:86:39:36:FD:A4:48:46:D3:70:1F:47:07:6E:E5:B0:C7:FE:F3:37:71:2D:17:85:A9:87:95:FB:BA:95"]}},` +
		`{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"com.armanmaurya.internetradio.nightly","sha256_cert_fingerprints":["3A:8A:8B:9E:D1:18:AC:3D:CA:2D:EE:D3:69:2D:33:44:67:64:BA:1F:44:6E:CF:D6:A1:77:B3:66:A5:D4:C1:AD"]}}]`
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %s\nwant %s", got, want)
	}
}
