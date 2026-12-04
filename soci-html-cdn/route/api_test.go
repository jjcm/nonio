package route

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"soci-html-cdn/apikey"
	"soci-html-cdn/publish"
	"soci-html-cdn/sites"
	"strings"
	"testing"
)

const testKey = "test-key-that-is-long-enough-xx"

func TestAPIRequiresAKey(t *testing.T) {
	api, _ := newAPI(t)
	handler := api.Handler()

	cases := []struct {
		name   string
		method string
		path   string
		header string
	}{
		{"list without a key", http.MethodGet, "/api/sites", ""},
		{"list with a wrong key", http.MethodGet, "/api/sites", "Bearer wrong-key-but-long-enough"},
		{"get without a key", http.MethodGet, "/api/sites/demo", ""},
		{"publish without a key", http.MethodPut, "/api/sites/demo", ""},
		{"delete without a key", http.MethodDelete, "/api/sites/demo", ""},
		{"unknown endpoint without a key", http.MethodGet, "/api/whatever", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("body"))
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			if w.Code != http.StatusUnauthorized {
				t.Fatalf("got %v, want 401", w.Code)
			}
			if w.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("expected a WWW-Authenticate challenge")
			}
		})
	}
}

func TestAPIAcceptsAValidKey(t *testing.T) {
	api, _ := newAPI(t)
	for _, header := range []string{"Authorization", "X-API-Key"} {
		value := testKey
		if header == "Authorization" {
			value = "Bearer " + testKey
		}
		r := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
		r.Header.Set(header, value)
		w := httptest.NewRecorder()
		api.Handler().ServeHTTP(w, r)

		if w.Code != http.StatusOK {
			t.Fatalf("%v: got %v, want 200 (%v)", header, w.Code, w.Body)
		}
	}
}

func TestPublishLifecycle(t *testing.T) {
	api, store := newAPI(t)
	handler := api.Handler()

	created := do(t, handler, request(t, http.MethodPut, "/api/sites/my-demo", zipOf(t, map[string]string{
		"index.html":    "<html>v1</html>",
		"assets/app.js": "console.log(1)",
	})))
	if created.Code != http.StatusCreated {
		t.Fatalf("got %v, want 201 (%v)", created.Code, created.Body)
	}
	var result struct {
		Slug     string `json:"slug"`
		URL      string `json:"url"`
		Files    int    `json:"files"`
		Replaced bool   `json:"replaced"`
	}
	decode(t, created, &result)
	if result.Slug != "my-demo" || result.Files != 2 || result.Replaced {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.URL != "https://html.non.io/my-demo" {
		t.Fatalf("got url %q", result.URL)
	}

	replaced := do(t, handler, request(t, http.MethodPut, "/api/sites/my-demo", zipOf(t, map[string]string{"index.html": "<html>v2</html>"})))
	if replaced.Code != http.StatusOK {
		t.Fatalf("got %v, want 200 (%v)", replaced.Code, replaced.Body)
	}
	decode(t, replaced, &result)
	if !result.Replaced {
		t.Fatal("expected the replace to be reported")
	}
	if body := read(t, store, "my-demo", "index.html"); body != "<html>v2</html>" {
		t.Fatalf("got %q, want the v2 body", body)
	}
	if _, err := os.Stat(filepath.Join(store.Root, "html", "my-demo", "assets", "app.js")); !os.IsNotExist(err) {
		t.Fatal("the replace should not leave v1 files behind")
	}

	listed := do(t, handler, request(t, http.MethodGet, "/api/sites", nil))
	var list struct {
		Sites []sites.Info `json:"sites"`
		Count int          `json:"count"`
	}
	decode(t, listed, &list)
	if list.Count != 1 || len(list.Sites) != 1 || list.Sites[0].Slug != "my-demo" {
		t.Fatalf("unexpected list: %+v", list)
	}

	info := do(t, handler, request(t, http.MethodGet, "/api/sites/my-demo", nil))
	if info.Code != http.StatusOK {
		t.Fatalf("got %v, want 200", info.Code)
	}

	deleted := do(t, handler, request(t, http.MethodDelete, "/api/sites/my-demo", nil))
	if deleted.Code != http.StatusOK {
		t.Fatalf("got %v, want 200 (%v)", deleted.Code, deleted.Body)
	}
	if store.Exists("my-demo") {
		t.Fatal("expected the site to be gone")
	}
	if missing := do(t, handler, request(t, http.MethodGet, "/api/sites/my-demo", nil)); missing.Code != http.StatusNotFound {
		t.Fatalf("got %v, want 404", missing.Code)
	}
}

func TestPublishAcceptsPOSTAndTarball(t *testing.T) {
	api, store := newAPI(t)

	response := do(t, api.Handler(), request(t, http.MethodPost, "/api/sites/tarred", tarGzOf(t, map[string]string{"index.html": "<html>tar</html>"})))
	if response.Code != http.StatusCreated {
		t.Fatalf("got %v, want 201 (%v)", response.Code, response.Body)
	}
	if body := read(t, store, "tarred", "index.html"); body != "<html>tar</html>" {
		t.Fatalf("got %q", body)
	}
}

func TestPublishAcceptsMultipart(t *testing.T) {
	api, store := newAPI(t)
	handler := api.Handler()

	t.Run("loose files", func(t *testing.T) {
		body, contentType := multipartBody(t, map[string][]byte{
			"index.html": []byte("<html>loose</html>"),
			"site.css":   []byte("body{}"),
		})
		r := request(t, http.MethodPut, "/api/sites/loose", body)
		r.Header.Set("Content-Type", contentType)
		if response := do(t, handler, r); response.Code != http.StatusCreated {
			t.Fatalf("got %v, want 201 (%v)", response.Code, response.Body)
		}
		if body := read(t, store, "loose", "index.html"); body != "<html>loose</html>" {
			t.Fatalf("got %q", body)
		}
		if body := read(t, store, "loose", "site.css"); body != "body{}" {
			t.Fatalf("got %q", body)
		}
	})

	t.Run("zip part", func(t *testing.T) {
		body, contentType := multipartBody(t, map[string][]byte{
			"site.zip": zipOf(t, map[string]string{"index.html": "<html>zipped</html>"}),
		})
		r := request(t, http.MethodPut, "/api/sites/zipped", body)
		r.Header.Set("Content-Type", contentType)
		if response := do(t, handler, r); response.Code != http.StatusCreated {
			t.Fatalf("got %v, want 201 (%v)", response.Code, response.Body)
		}
		if body := read(t, store, "zipped", "index.html"); body != "<html>zipped</html>" {
			t.Fatalf("got %q", body)
		}
	})

	// mime/multipart already reduces a part's filename to its base name, so a
	// traversal attempt lands flat inside the site rather than escaping it.
	t.Run("multipart cannot escape the staging directory", func(t *testing.T) {
		body, contentType := multipartBody(t, map[string][]byte{
			"index.html":          []byte("<html></html>"),
			"../../../escape.css": []byte("nope"),
		})
		r := request(t, http.MethodPut, "/api/sites/escapee", body)
		r.Header.Set("Content-Type", contentType)
		if response := do(t, handler, r); response.Code != http.StatusCreated {
			t.Fatalf("got %v, want 201 (%v)", response.Code, response.Body)
		}
		if _, err := os.Stat(filepath.Join(store.Root, "html", "escape.css")); !os.IsNotExist(err) {
			t.Fatal("the part escaped into the html directory")
		}
		if body := read(t, store, "escapee", "escape.css"); body != "nope" {
			t.Fatalf("got %q, want the part flattened into the site", body)
		}
	})
}

func TestPublishRejectsBadInput(t *testing.T) {
	api, _ := newAPI(t)
	handler := api.Handler()

	cases := []struct {
		name string
		slug string
		body []byte
		want int
	}{
		{"empty body", "demo", nil, http.StatusBadRequest},
		{"not an archive", "demo", []byte("<!DOCTYPE html>"), http.StatusBadRequest},
		{"no index.html", "demo", zipOf(t, map[string]string{"about.html": "<html></html>"}), http.StatusBadRequest},
		{"uppercase slug", "Demo", zipOf(t, map[string]string{"index.html": "<html></html>"}), http.StatusBadRequest},
		{"dotted slug", "a.b", zipOf(t, map[string]string{"index.html": "<html></html>"}), http.StatusBadRequest},
		{"reserved slug", "api", zipOf(t, map[string]string{"index.html": "<html></html>"}), http.StatusBadRequest},
		{"blocked file type", "demo", zipOf(t, map[string]string{"index.html": "<html></html>", "x.exe": "MZ"}), http.StatusBadRequest},
		{"zip traversal", "demo", zipOf(t, map[string]string{"../escape.html": "nope"}), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := do(t, handler, request(t, http.MethodPut, "/api/sites/"+tc.slug, tc.body))
			if response.Code != tc.want {
				t.Fatalf("got %v, want %v (%v)", response.Code, tc.want, response.Body)
			}
			if !strings.Contains(response.Body.String(), `"error"`) {
				t.Fatalf("expected a json error body, got %v", response.Body)
			}
		})
	}
}

func TestPublishRejectsOversizedBody(t *testing.T) {
	api, store := newAPI(t)
	oversized := bytes.Repeat([]byte("A"), (50<<20)+1024)

	response := do(t, api.Handler(), request(t, http.MethodPut, "/api/sites/huge", oversized))
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %v, want 413 (%v)", response.Code, response.Body)
	}
	if store.Exists("huge") {
		t.Fatal("a rejected body must not create the site")
	}
}

func TestSlugOwnedByAPostNeedsForce(t *testing.T) {
	api, store := newAPI(t)
	api.Service.SlugAvailable = func(slug string) (bool, error) { return slug != "taken", nil }
	handler := api.Handler()
	archive := zipOf(t, map[string]string{"index.html": "<html>forced</html>"})

	if response := do(t, handler, request(t, http.MethodPut, "/api/sites/taken", archive)); response.Code != http.StatusConflict {
		t.Fatalf("got %v, want 409 (%v)", response.Code, response.Body)
	}
	if store.Exists("taken") {
		t.Fatal("the refused publish must not have written anything")
	}

	if response := do(t, handler, request(t, http.MethodPut, "/api/sites/taken?force=true", archive)); response.Code != http.StatusCreated {
		t.Fatalf("got %v, want 201 (%v)", response.Code, response.Body)
	}
	if response := do(t, handler, request(t, http.MethodDelete, "/api/sites/taken", nil)); response.Code != http.StatusConflict {
		t.Fatalf("delete: got %v, want 409", response.Code)
	}
	if response := do(t, handler, request(t, http.MethodDelete, "/api/sites/taken?force=1", nil)); response.Code != http.StatusOK {
		t.Fatalf("forced delete: got %v, want 200 (%v)", response.Code, response.Body)
	}
}

func TestMethodAndRouteErrors(t *testing.T) {
	api, _ := newAPI(t)
	handler := api.Handler()

	cases := map[string]*http.Request{
		"unknown endpoint": request(t, http.MethodGet, "/api/nope", nil),
		"delete the list":  request(t, http.MethodDelete, "/api/sites", nil),
		"put the list":     request(t, http.MethodPut, "/api/sites", nil),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			if response := do(t, handler, r); response.Code == http.StatusOK {
				t.Fatalf("expected a failure, got 200 (%v)", response.Body)
			}
		})
	}
}

func TestIsTrue(t *testing.T) {
	for _, value := range []string{"1", "true", "TRUE", " yes ", "on"} {
		if !isTrue(value) {
			t.Fatalf("expected %q to be true", value)
		}
	}
	for _, value := range []string{"", "0", "false", "no", "maybe"} {
		if isTrue(value) {
			t.Fatalf("expected %q to be false", value)
		}
	}
}

func newAPI(t *testing.T) (*API, *sites.Store) {
	t.Helper()

	store := &sites.Store{Root: t.TempDir(), PublicBase: "https://html.non.io"}
	keys, _ := apikey.Parse(testKey)
	service := &publish.Service{Store: store, SlugAvailable: func(string) (bool, error) { return true, nil }}
	return &API{Service: service, Keys: keys}, store
}

func request(t *testing.T, method string, path string, body []byte) *http.Request {
	t.Helper()

	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testKey)
	return r
}

func do(t *testing.T, handler http.Handler, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func decode(t *testing.T, response *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(response.Body.Bytes(), into); err != nil {
		t.Fatalf("decode %v: %v", response.Body, err)
	}
}

func read(t *testing.T, store *sites.Store, slug string, name string) string {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(store.Root, "html", slug, name))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(body)
}

func multipartBody(t *testing.T, files map[string][]byte) ([]byte, string) {
	t.Helper()

	buf := &bytes.Buffer{}
	writer := multipart.NewWriter(buf)
	for name, contents := range files {
		part, err := writer.CreateFormFile("files", name)
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := part.Write(contents); err != nil {
			t.Fatalf("write form file: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return buf.Bytes(), writer.FormDataContentType()
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()

	buf := &bytes.Buffer{}
	writer := zip.NewWriter(buf)
	for name, contents := range files {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		if _, err := io.WriteString(entry, contents); err != nil {
			t.Fatalf("write zip entry: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	return buf.Bytes()
}

func tarGzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()

	raw := &bytes.Buffer{}
	tarWriter := tar.NewWriter(raw)
	for name, contents := range files {
		header := &tar.Header{Name: name, Mode: 0644, Size: int64(len(contents)), Typeflag: tar.TypeReg}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := io.WriteString(tarWriter, contents); err != nil {
			t.Fatalf("write tar entry: %v", err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}

	compressed := &bytes.Buffer{}
	gzipWriter := gzip.NewWriter(compressed)
	if _, err := gzipWriter.Write(raw.Bytes()); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return compressed.Bytes()
}
