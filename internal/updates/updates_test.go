package updates

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type releaseTransport string

func (body releaseTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func TestConfirmedRequest(t *testing.T) {
	t.Setenv("CC_UPDATE_DIR", "")
	h := Handler(context.Background(), t.TempDir(), "1.9.0").(*handler)
	for _, dir := range []string{"state", "requests"} {
		if err := os.MkdirAll(filepath.Join(h.root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	host := `{"version":"v1.9.0","mode":"docker","phase":"idle","previous":"v1.8.0"}`
	if err := os.WriteFile(filepath.Join(h.root, "state", "status.json"), []byte(host), 0o600); err != nil {
		t.Fatal(err)
	}
	h.client.Transport = releaseTransport(`{"tag_name":"v1.10.0"}`)
	post := func(path, body, origin string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/updates/"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d, want %d: %s", path, w.Code, want, w.Body)
		}
	}
	post("check", "{}", "", 200)
	valid := `{"version":"v1.10.0","confirm":true}`
	post("upgrade", valid, "https://other.example", 403)
	post("upgrade", `{"version":"v1.10.0"}`, "", 400)
	post("upgrade", `{"version":"v1.10.0\n","confirm":true}`, "", 400)
	post("upgrade", `{"version":"v2.0.0","confirm":true}`, "", 409)
	post("rollback", `{"version":"v1.7.0","confirm":true}`, "", 409)
	post("upgrade", valid, "https://example.com", 202)
	post("upgrade", valid, "", 409)
	data, err := os.ReadFile(filepath.Join(h.root, "requests", "request"))
	if err != nil || string(data) != "upgrade v1.10.0\n" {
		t.Fatalf("request = %q, err = %v", data, err)
	}
}
