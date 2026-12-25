package httpapi

import (
	"encoding/json"
	"net/http"
)

var appLinks = []struct {
	pkg          string
	fingerprints []string
}{
	{"com.armanmaurya.internetradio", []string{"CE:A0:D7:86:39:36:FD:A4:48:46:D3:70:1F:47:07:6E:E5:B0:C7:FE:F3:37:71:2D:17:85:A9:87:95:FB:BA:95"}},
	{"com.armanmaurya.internetradio.nightly", []string{"3A:8A:8B:9E:D1:18:AC:3D:CA:2D:EE:D3:69:2D:33:44:67:64:BA:1F:44:6E:CF:D6:A1:77:B3:66:A5:D4:C1:AD"}},
}

var assetLinksJSON = func() []byte {
	type target struct {
		Namespace    string   `json:"namespace"`
		PackageName  string   `json:"package_name"`
		Fingerprints []string `json:"sha256_cert_fingerprints"`
	}
	type statement struct {
		Relation []string `json:"relation"`
		Target   target   `json:"target"`
	}
	var statements []statement
	for _, l := range appLinks {
		statements = append(statements, statement{
			Relation: []string{"delegate_permission/common.handle_all_urls"},
			Target:   target{Namespace: "android_app", PackageName: l.pkg, Fingerprints: l.fingerprints},
		})
	}
	body, err := json.Marshal(statements)
	if err != nil {
		panic(err)
	}
	return body
}()

func assetLinks(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Write(assetLinksJSON)
}
