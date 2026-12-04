package mcpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"soci-html-cdn/apikey"
	"soci-html-cdn/publish"
	"soci-html-cdn/sites"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testKey = "test-key-that-is-long-enough-xx"

func TestHandlerRequiresAKey(t *testing.T) {
	server, _ := newServer(t)
	handler := server.Handler()

	for _, header := range []string{"", "Bearer wrong-key-but-long-enough"} {
		r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("authorization %q: got %v, want 401", header, w.Code)
		}
		if !strings.Contains(w.Body.String(), "API key") {
			t.Fatalf("expected an API key error, got %v", w.Body)
		}
	}
}

func TestToolsAreAdvertised(t *testing.T) {
	session, _ := connect(t)

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	found := map[string]bool{}
	for _, tool := range tools.Tools {
		found[tool.Name] = true
		if tool.Description == "" {
			t.Fatalf("tool %v has no description", tool.Name)
		}
	}
	for _, name := range []string{"publish_site", "list_sites", "get_site", "delete_site"} {
		if !found[name] {
			t.Fatalf("tool %v is not advertised", name)
		}
	}
}

func TestPublishSiteLifecycle(t *testing.T) {
	session, store := connect(t)

	result := call(t, session, "publish_site", map[string]any{
		"slug":           "mcp-demo",
		"archive_base64": base64.StdEncoding.EncodeToString(zipOf(t, map[string]string{"index.html": "<html>v1</html>"})),
	})
	if result.IsError {
		t.Fatalf("publish failed: %v", resultText(result))
	}
	var site SiteOutput
	unmarshal(t, result.StructuredContent, &site)
	if site.Slug != "mcp-demo" || site.URL != "https://html.non.io/mcp-demo" || site.Replaced {
		t.Fatalf("unexpected output: %+v", site)
	}
	if body := read(t, store, "mcp-demo", "index.html"); body != "<html>v1</html>" {
		t.Fatalf("got %q", body)
	}

	replaced := call(t, session, "publish_site", map[string]any{
		"slug":           "mcp-demo",
		"archive_base64": base64.StdEncoding.EncodeToString(zipOf(t, map[string]string{"index.html": "<html>v2</html>"})),
	})
	unmarshal(t, replaced.StructuredContent, &site)
	if !site.Replaced {
		t.Fatal("expected the replace to be reported")
	}
	if body := read(t, store, "mcp-demo", "index.html"); body != "<html>v2</html>" {
		t.Fatalf("got %q", body)
	}

	listed := call(t, session, "list_sites", map[string]any{})
	var list ListOutput
	unmarshal(t, listed.StructuredContent, &list)
	if list.Count != 1 || len(list.Sites) != 1 || list.Sites[0].Slug != "mcp-demo" {
		t.Fatalf("unexpected list: %+v", list)
	}

	got := call(t, session, "get_site", map[string]any{"slug": "mcp-demo"})
	unmarshal(t, got.StructuredContent, &site)
	if site.Files != 1 {
		t.Fatalf("got %v files, want 1", site.Files)
	}

	deleted := call(t, session, "delete_site", map[string]any{"slug": "mcp-demo"})
	if deleted.IsError {
		t.Fatalf("delete failed: %v", resultText(deleted))
	}
	if store.Exists("mcp-demo") {
		t.Fatal("expected the site to be gone")
	}

	if missing := call(t, session, "get_site", map[string]any{"slug": "mcp-demo"}); !missing.IsError {
		t.Fatal("expected a tool error for a missing site")
	}
}

// Failures come back as tool errors with readable text rather than protocol
// faults, so the agent can correct itself and retry.
func TestToolErrorsAreReadable(t *testing.T) {
	session, store := connect(t)
	valid := base64.StdEncoding.EncodeToString(zipOf(t, map[string]string{"index.html": "<html></html>"}))

	cases := []struct {
		name      string
		arguments map[string]any
		contains  string
	}{
		{"bad slug", map[string]any{"slug": "Bad Slug", "archive_base64": valid}, "lowercase"},
		{"reserved slug", map[string]any{"slug": "api", "archive_base64": valid}, "reserved"},
		{"no content", map[string]any{"slug": "demo"}, "archive_base64 or archive_url"},
		{"both sources", map[string]any{"slug": "demo", "archive_base64": valid, "archive_url": "https://example.com/a.zip"}, "not both"},
		{"not base64", map[string]any{"slug": "demo", "archive_base64": "!!!!not base64!!!!"}, "not valid base64"},
		{"not an archive", map[string]any{"slug": "demo", "archive_base64": base64.StdEncoding.EncodeToString([]byte("<!DOCTYPE html>"))}, "archive"},
		{"no index.html", map[string]any{"slug": "demo", "archive_base64": base64.StdEncoding.EncodeToString(zipOf(t, map[string]string{"about.html": "x"}))}, "index.html"},
		{"private url", map[string]any{"slug": "demo", "archive_url": "http://127.0.0.1:1/site.zip"}, "could not fetch"},
		{"file url", map[string]any{"slug": "demo", "archive_url": "file:///etc/passwd"}, "http or https"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := call(t, session, "publish_site", tc.arguments)
			if !result.IsError {
				t.Fatalf("expected a tool error, got %v", resultText(result))
			}
			if !strings.Contains(resultText(result), tc.contains) {
				t.Fatalf("expected the error to mention %q, got %q", tc.contains, resultText(result))
			}
			if store.Exists("demo") {
				t.Fatal("a failed publish must not create the site")
			}
		})
	}
}

func TestPublishRejectsOversizedInlineArchive(t *testing.T) {
	session, _ := connect(t)

	result := call(t, session, "publish_site", map[string]any{
		"slug":           "huge",
		"archive_base64": strings.Repeat("A", (MaxInlineBytes/3*4)+1024),
	})
	if !result.IsError {
		t.Fatal("expected an oversized inline archive to be rejected")
	}
	if !strings.Contains(resultText(result), "archive_url") {
		t.Fatalf("the error should point at archive_url, got %q", resultText(result))
	}
}

func TestPublishRefusesSlugOwnedByAPostUnlessForced(t *testing.T) {
	session, store := connect(t)
	archive := base64.StdEncoding.EncodeToString(zipOf(t, map[string]string{"index.html": "<html></html>"}))

	result := call(t, session, "publish_site", map[string]any{"slug": "taken", "archive_base64": archive})
	if !result.IsError || !strings.Contains(resultText(result), "live Nonio post") {
		t.Fatalf("expected a refusal naming the post, got %v (error=%v)", resultText(result), result.IsError)
	}
	if store.Exists("taken") {
		t.Fatal("the refused publish must not have written anything")
	}

	forced := call(t, session, "publish_site", map[string]any{"slug": "taken", "archive_base64": archive, "force": true})
	if forced.IsError {
		t.Fatalf("force should override the check, got %v", resultText(forced))
	}

	if deleted := call(t, session, "delete_site", map[string]any{"slug": "taken"}); !deleted.IsError {
		t.Fatal("expected the delete to be refused too")
	}
	if deleted := call(t, session, "delete_site", map[string]any{"slug": "taken", "force": true}); deleted.IsError {
		t.Fatalf("forced delete failed: %v", resultText(deleted))
	}
}

func TestPublishAcceptsBase64Variants(t *testing.T) {
	session, _ := connect(t)
	archive := zipOf(t, map[string]string{"index.html": "<html></html>"})

	variants := map[string]string{
		"standard":    base64.StdEncoding.EncodeToString(archive),
		"unpadded":    base64.RawStdEncoding.EncodeToString(archive),
		"url safe":    base64.RawURLEncoding.EncodeToString(archive),
		"wrapped":     wrap(base64.StdEncoding.EncodeToString(archive), 76),
		"data prefix": "data:application/zip;base64," + base64.StdEncoding.EncodeToString(archive),
	}
	for name, encoded := range variants {
		t.Run(name, func(t *testing.T) {
			result := call(t, session, "publish_site", map[string]any{"slug": "variant", "archive_base64": encoded})
			if result.IsError {
				t.Fatalf("%v rejected: %v", name, resultText(result))
			}
		})
	}
}

func TestPublishFromURL(t *testing.T) {
	// FetchArchive refuses non-public addresses, which an httptest server
	// always is, so the url path is exercised through the fetch tests in the
	// publish package. Here we only confirm the tool reports that refusal
	// rather than hanging or panicking.
	session, _ := connect(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipOf(t, map[string]string{"index.html": "<html></html>"}))
	}))
	defer upstream.Close()

	result := call(t, session, "publish_site", map[string]any{"slug": "remote", "archive_url": upstream.URL + "/site.zip"})
	if !result.IsError {
		t.Fatal("expected a loopback url to be refused")
	}
}

func newServer(t *testing.T) (*Server, *sites.Store) {
	t.Helper()

	store := &sites.Store{Root: t.TempDir(), PublicBase: "https://html.non.io"}
	keys, _ := apikey.Parse(testKey)
	service := &publish.Service{
		Store:         store,
		SlugAvailable: func(slug string) (bool, error) { return slug != "taken", nil },
	}
	return &Server{Service: service, Keys: keys, Version: "test"}, store
}

func connect(t *testing.T) (*mcp.ClientSession, *sites.Store) {
	t.Helper()

	server, store := newServer(t)
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   httpServer.URL,
		HTTPClient: &http.Client{Transport: bearerTransport{key: testKey}},
	}
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session, store
}

type bearerTransport struct{ key string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(clone)
}

func call(t *testing.T, session *mcp.ClientSession, name string, arguments map[string]any) *mcp.CallToolResult {
	t.Helper()

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("call %v: %v", name, err)
	}
	return result
}

func resultText(result *mcp.CallToolResult) string {
	parts := make([]string, 0, len(result.Content))
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func unmarshal(t *testing.T, structured any, into any) {
	t.Helper()

	raw, err := json.Marshal(structured)
	if err != nil {
		t.Fatalf("re-marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode %v: %v", string(raw), err)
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

func wrap(text string, width int) string {
	var builder strings.Builder
	for len(text) > width {
		builder.WriteString(text[:width])
		builder.WriteString("\n")
		text = text[width:]
	}
	builder.WriteString(text)
	return builder.String()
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
