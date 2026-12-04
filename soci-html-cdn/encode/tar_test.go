package encode

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractTarAllowsValidArchive(t *testing.T) {
	archive := buildTar(t, map[string]string{
		"index.html":      "<!DOCTYPE html><html><body>ok</body></html>",
		"assets/app.js":   "console.log(1)",
		"assets/site.css": "body{}",
	})
	destDir := t.TempDir()

	if err := ExtractTar(bytes.NewReader(archive), int64(len(archive)), destDir); err != nil {
		t.Fatalf("expected valid tar to extract, got: %v", err)
	}
	if !HasIndexHTML(destDir) {
		t.Fatal("expected extracted directory to contain index.html")
	}
	if _, err := os.Stat(filepath.Join(destDir, "assets", "app.js")); err != nil {
		t.Fatalf("expected nested entry to be extracted: %v", err)
	}
}

func TestExtractTarAcceptsGzip(t *testing.T) {
	archive := gzipBytes(t, buildTar(t, map[string]string{"index.html": "<html></html>"}))
	destDir := t.TempDir()

	if err := ExtractTar(bytes.NewReader(archive), int64(len(archive)), destDir); err != nil {
		t.Fatalf("expected tar.gz to extract, got: %v", err)
	}
	if !HasIndexHTML(destDir) {
		t.Fatal("expected extracted directory to contain index.html")
	}
}

// `tar czf site.tgz .` names the archive root "./" and prefixes every entry
// with "./", which is how most people build a tarball.
func TestExtractTarAcceptsDotSlashEntries(t *testing.T) {
	buf := &bytes.Buffer{}
	writer := tar.NewWriter(buf)
	if err := writer.WriteHeader(&tar.Header{Name: "./", Mode: 0755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatalf("write root header: %v", err)
	}
	body := "<html>ok</html>"
	if err := writer.WriteHeader(&tar.Header{Name: "./index.html", Mode: 0644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write entry header: %v", err)
	}
	if _, err := io.WriteString(writer, body); err != nil {
		t.Fatalf("write entry: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}

	destDir := t.TempDir()
	if err := ExtractTar(bytes.NewReader(buf.Bytes()), int64(buf.Len()), destDir); err != nil {
		t.Fatalf("expected a ./-rooted tar to extract, got: %v", err)
	}
	if !HasIndexHTML(destDir) {
		t.Fatal("expected ./index.html to land at the root")
	}
}

func TestExtractTarRejectsPathTraversal(t *testing.T) {
	for _, name := range []string{"../escape.html", "/etc/passwd", "a/../../escape.html"} {
		archive := buildTar(t, map[string]string{name: "nope"})
		if err := ExtractTar(bytes.NewReader(archive), int64(len(archive)), t.TempDir()); err == nil {
			t.Fatalf("expected %q to be rejected", name)
		}
	}
}

func TestExtractTarRejectsSymlinks(t *testing.T) {
	buf := &bytes.Buffer{}
	writer := tar.NewWriter(buf)
	if err := writer.WriteHeader(&tar.Header{Name: "index.html", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0777}); err != nil {
		t.Fatalf("write symlink header: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}

	err := ExtractTar(bytes.NewReader(buf.Bytes()), int64(buf.Len()), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("expected symlink entry to be rejected, got: %v", err)
	}
}

func TestExtractTarRejectsTooManyFiles(t *testing.T) {
	files := make(map[string]string, maxZipFiles+1)
	for i := 0; i <= maxZipFiles; i++ {
		files[fmt.Sprintf("file-%d.txt", i)] = "x"
	}
	archive := buildTar(t, files)

	err := ExtractTar(bytes.NewReader(archive), int64(len(archive)), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Fatalf("expected too-many-files rejection, got: %v", err)
	}
}

func TestExtractTarRejectsBombRatio(t *testing.T) {
	archive := gzipBytes(t, buildTar(t, map[string]string{"index.html": strings.Repeat("A", 4<<20)}))

	err := ExtractTar(bytes.NewReader(archive), 1024, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "compression ratio") {
		t.Fatalf("expected compression ratio rejection, got: %v", err)
	}
}

func TestExtractTarRejectsBlockedExtension(t *testing.T) {
	archive := buildTar(t, map[string]string{"index.html": "<html></html>", "run.exe": "MZ"})

	err := ExtractTar(bytes.NewReader(archive), int64(len(archive)), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "disallowed file type") {
		t.Fatalf("expected disallowed file type rejection, got: %v", err)
	}
}

func TestExtractTarRejectsEmptyArchive(t *testing.T) {
	archive := buildTar(t, nil)

	err := ExtractTar(bytes.NewReader(archive), int64(len(archive)), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "no files") {
		t.Fatalf("expected empty archive rejection, got: %v", err)
	}
}

func TestDetectArchive(t *testing.T) {
	zipped := buildZip(t, map[string]string{"index.html": "<html></html>"})
	tarred := buildTar(t, map[string]string{"index.html": "<html></html>"})

	cases := []struct {
		name string
		data []byte
		want ArchiveKind
	}{
		{"zip", zipped, ArchiveZip},
		{"tar", tarred, ArchiveTar},
		{"tar.gz", gzipBytes(t, tarred), ArchiveTar},
		{"html", []byte("<!DOCTYPE html>"), ArchiveUnknown},
		{"empty", nil, ArchiveUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectArchive(tc.data); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractArchiveRoutesByFormat(t *testing.T) {
	for name, archive := range map[string][]byte{
		"zip":    buildZip(t, map[string]string{"index.html": "<html></html>"}),
		"tar":    buildTar(t, map[string]string{"index.html": "<html></html>"}),
		"tar.gz": gzipBytes(t, buildTar(t, map[string]string{"index.html": "<html></html>"})),
	} {
		destDir := t.TempDir()
		if err := ExtractArchive(archive, destDir); err != nil {
			t.Fatalf("%v: %v", name, err)
		}
		if !HasIndexHTML(destDir) {
			t.Fatalf("%v: expected index.html", name)
		}
	}

	if err := ExtractArchive([]byte("<!DOCTYPE html>"), t.TempDir()); err == nil {
		t.Fatal("expected a bare html body to be rejected as an archive")
	}
}

func buildTar(t *testing.T, files map[string]string) []byte {
	t.Helper()

	buf := &bytes.Buffer{}
	writer := tar.NewWriter(buf)
	for name, contents := range files {
		header := &tar.Header{Name: name, Mode: 0644, Size: int64(len(contents)), Typeflag: tar.TypeReg}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := io.WriteString(writer, contents); err != nil {
			t.Fatalf("write tar entry: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	return buf.Bytes()
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()

	buf := &bytes.Buffer{}
	writer := gzip.NewWriter(buf)
	if _, err := writer.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}
