package publish

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"soci-html-cdn/sites"
	"strings"
	"testing"
)

func TestPublishCreatesAndReplaces(t *testing.T) {
	service := newService(t, allAvailable)

	result, err := service.Publish("my-site", false, FillFromArchive(zipOf(t, map[string]string{
		"index.html": "<html>v1</html>",
		"old.css":    "a{}",
	})))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if result.Replaced {
		t.Fatal("the first publish should not report a replacement")
	}
	if result.Files != 2 {
		t.Fatalf("got %v files, want 2", result.Files)
	}

	result, err = service.Publish("my-site", false, FillFromArchive(zipOf(t, map[string]string{"index.html": "<html>v2</html>"})))
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if !result.Replaced {
		t.Fatal("the second publish should report a replacement")
	}
	if body := read(t, service.Store, "my-site", "index.html"); body != "<html>v2</html>" {
		t.Fatalf("got %q, want the v2 body", body)
	}
	if _, err := os.Stat(filepath.Join(service.Store.Root, "html", "my-site", "old.css")); !os.IsNotExist(err) {
		t.Fatal("the replace should not leave v1 files behind")
	}
}

func TestPublishRejectsBadSlug(t *testing.T) {
	service := newService(t, allAvailable)
	for _, slug := range []string{"", "../escape", "UPPER", "has space", "api"} {
		_, err := service.Publish(slug, false, FillFromArchive(zipOf(t, map[string]string{"index.html": "<html></html>"})))
		if err == nil {
			t.Fatalf("expected %q to be rejected", slug)
		}
		if StatusOf(err) != http.StatusBadRequest {
			t.Fatalf("slug %q: got status %v, want 400", slug, StatusOf(err))
		}
	}
}

func TestPublishRequiresIndexHTML(t *testing.T) {
	service := newService(t, allAvailable)

	_, err := service.Publish("my-site", false, FillFromArchive(zipOf(t, map[string]string{"about.html": "<html></html>"})))
	if err == nil || StatusOf(err) != http.StatusBadRequest {
		t.Fatalf("got %v (status %v), want a 400", err, StatusOf(err))
	}
	if !strings.Contains(err.Error(), "index.html") {
		t.Fatalf("the error should name index.html, got: %v", err)
	}
	if service.Store.Exists("my-site") {
		t.Fatal("a rejected publish must not create the site directory")
	}
}

func TestPublishLeavesTheLiveSiteAloneWhenExtractionFails(t *testing.T) {
	service := newService(t, allAvailable)
	mustPublish(t, service, "my-site", map[string]string{"index.html": "<html>v1</html>"})

	if _, err := service.Publish("my-site", false, FillFromArchive([]byte("not an archive"))); err == nil {
		t.Fatal("expected a junk body to be rejected")
	}
	if body := read(t, service.Store, "my-site", "index.html"); body != "<html>v1</html>" {
		t.Fatalf("got %q, want the live site untouched", body)
	}
}

func TestPublishRefusesSlugOwnedByAPost(t *testing.T) {
	service := newService(t, ownedBy("taken"))

	_, err := service.Publish("taken", false, FillFromArchive(zipOf(t, map[string]string{"index.html": "<html></html>"})))
	if err == nil || StatusOf(err) != http.StatusConflict {
		t.Fatalf("got %v (status %v), want a 409", err, StatusOf(err))
	}
	if service.Store.Exists("taken") {
		t.Fatal("the refused publish must not have written anything")
	}

	if _, err := service.Publish("taken", true, FillFromArchive(zipOf(t, map[string]string{"index.html": "<html>forced</html>"}))); err != nil {
		t.Fatalf("force should override the ownership check, got: %v", err)
	}
	if body := read(t, service.Store, "taken", "index.html"); body != "<html>forced</html>" {
		t.Fatalf("got %q, want the forced body", body)
	}
}

func TestPublishFailsClosedWhenTheAPIIsDown(t *testing.T) {
	service := newService(t, func(string) (bool, error) { return false, fmt.Errorf("connection refused") })

	_, err := service.Publish("my-site", false, FillFromArchive(zipOf(t, map[string]string{"index.html": "<html></html>"})))
	if err == nil || StatusOf(err) != http.StatusBadGateway {
		t.Fatalf("got %v (status %v), want a 502", err, StatusOf(err))
	}
	if service.Store.Exists("my-site") {
		t.Fatal("nothing should be written when ownership cannot be checked")
	}

	if _, err := service.Publish("my-site", true, FillFromArchive(zipOf(t, map[string]string{"index.html": "<html></html>"}))); err != nil {
		t.Fatalf("force should skip the unreachable check, got: %v", err)
	}
}

func TestPublishEnforcesArchiveLimits(t *testing.T) {
	service := newService(t, allAvailable)

	cases := map[string][]byte{
		"not an archive": []byte("<!DOCTYPE html><html></html>"),
		"empty body":     nil,
		"zip bomb":       zipOf(t, map[string]string{"index.html": strings.Repeat("A", 8<<20)}),
		"too many files": zipOf(t, manyFiles(20_000)),
		"blocked type":   zipOf(t, map[string]string{"index.html": "<html></html>", "payload.exe": "MZ"}),
		"traversal":      zipOf(t, map[string]string{"../escape.html": "nope"}),
	}
	for name, archive := range cases {
		t.Run(name, func(t *testing.T) {
			// The bomb case only trips the ratio check when the archive looks
			// small on the wire, which ExtractZip derives from the byte count,
			// so highly compressible content is the realistic shape here.
			_, err := service.Publish("limits", false, FillFromArchive(archive))
			if err == nil {
				t.Fatal("expected the archive to be rejected")
			}
			if StatusOf(err) != http.StatusBadRequest {
				t.Fatalf("got status %v, want 400 (%v)", StatusOf(err), err)
			}
			if service.Store.Exists("limits") {
				t.Fatal("a rejected archive must not create the site")
			}
		})
	}
}

func TestPublishAcceptsOversizedArchiveOnlyUpToTheCap(t *testing.T) {
	service := newService(t, allAvailable)
	oversized := make([]byte, (50<<20)+1)

	_, err := service.Publish("big", false, FillFromArchive(oversized))
	if err == nil || !strings.Contains(err.Error(), "maximum compressed size") {
		t.Fatalf("got %v, want a compressed size rejection", err)
	}
}

func TestDelete(t *testing.T) {
	service := newService(t, allAvailable)
	mustPublish(t, service, "doomed", map[string]string{"index.html": "<html></html>"})

	if _, err := service.Delete("doomed", false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if service.Store.Exists("doomed") {
		t.Fatal("expected the site to be gone")
	}

	_, err := service.Delete("doomed", false)
	if err == nil || StatusOf(err) != http.StatusNotFound {
		t.Fatalf("got %v (status %v), want a 404", err, StatusOf(err))
	}
}

func TestDeleteRefusesSlugOwnedByAPost(t *testing.T) {
	service := newService(t, allAvailable)
	mustPublish(t, service, "taken", map[string]string{"index.html": "<html></html>"})
	// A post claims the slug after the site was published.
	service.SlugAvailable = ownedBy("taken")

	_, err := service.Delete("taken", false)
	if err == nil || StatusOf(err) != http.StatusConflict {
		t.Fatalf("got %v (status %v), want a 409", err, StatusOf(err))
	}
	if !service.Store.Exists("taken") {
		t.Fatal("the refused delete must not have removed anything")
	}

	if _, err := service.Delete("taken", true); err != nil {
		t.Fatalf("force should override the ownership check, got: %v", err)
	}
}

func TestInfoAndList(t *testing.T) {
	service := newService(t, allAvailable)
	if list, err := service.List(); err != nil || len(list) != 0 {
		t.Fatalf("got %v %v, want an empty list", list, err)
	}

	mustPublish(t, service, "one", map[string]string{"index.html": "<html></html>"})
	mustPublish(t, service, "two", map[string]string{"index.html": "<html></html>"})

	list, err := service.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("got %v sites (%v), want 2", len(list), err)
	}

	info, err := service.Info("one")
	if err != nil || info.Slug != "one" {
		t.Fatalf("got %+v (%v), want the site named one", info, err)
	}

	if _, err := service.Info("missing"); err == nil || StatusOf(err) != http.StatusNotFound {
		t.Fatalf("got %v (status %v), want a 404", err, StatusOf(err))
	}
	if _, err := service.Info("../escape"); err == nil || StatusOf(err) != http.StatusBadRequest {
		t.Fatalf("got %v (status %v), want a 400", err, StatusOf(err))
	}
}

func TestStatusOfUntypedError(t *testing.T) {
	if got := StatusOf(fmt.Errorf("boom")); got != http.StatusInternalServerError {
		t.Fatalf("got %v, want 500", got)
	}
}

func newService(t *testing.T, available func(string) (bool, error)) *Service {
	t.Helper()
	return &Service{
		Store:         &sites.Store{Root: t.TempDir(), PublicBase: "https://html.non.io"},
		SlugAvailable: available,
	}
}

func allAvailable(string) (bool, error) { return true, nil }

func ownedBy(owned ...string) func(string) (bool, error) {
	return func(slug string) (bool, error) {
		for _, taken := range owned {
			if slug == taken {
				return false, nil
			}
		}
		return true, nil
	}
}

func mustPublish(t *testing.T, service *Service, slug string, files map[string]string) {
	t.Helper()
	if _, err := service.Publish(slug, false, FillFromArchive(zipOf(t, files))); err != nil {
		t.Fatalf("publish %v: %v", slug, err)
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

func manyFiles(count int) map[string]string {
	files := map[string]string{"index.html": "<html></html>"}
	for i := 0; i < count; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = "x"
	}
	return files
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	if files == nil {
		return nil
	}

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
