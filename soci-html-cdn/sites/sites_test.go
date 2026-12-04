package sites

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestValidateSlugAccepts(t *testing.T) {
	for _, slug := range []string{"a", "my-site", "my_site", "site123", "a-b-c-d", strings.Repeat("a", MaxSlugLength)} {
		got, err := ValidateSlug(slug)
		if err != nil {
			t.Fatalf("expected %q to be accepted, got: %v", slug, err)
		}
		if got != slug {
			t.Fatalf("got %q, want %q", got, slug)
		}
	}
	if got, _ := ValidateSlug("  spaced  "); got != "spaced" {
		t.Fatalf("expected surrounding whitespace to be trimmed, got %q", got)
	}
}

func TestValidateSlugRejects(t *testing.T) {
	bad := []string{
		"", "   ",
		"..", ".", "../etc", "a/../b", "a/b", "a\\b", "/abs", "abs/",
		".hidden", "trailing-", "-leading", "double--dash", "under__score",
		"UPPER", "Mixed", "spa ce", "ta\tb", "emoji😀", "dot.name", "percent%20",
		"null\x00byte", "colon:name", "new\nline",
		strings.Repeat("a", MaxSlugLength+1),
		"api", "mcp", "temp", "html", "static", "upload", "move", "delete",
	}
	for _, slug := range bad {
		if _, err := ValidateSlug(slug); err == nil {
			t.Fatalf("expected %q to be rejected", slug)
		}
	}
}

func TestValidateSlugCannotEscapeTheHTMLDirectory(t *testing.T) {
	store := newStore(t)
	for _, slug := range []string{"../escape", "..", "a/../../escape", "/etc/passwd"} {
		if _, err := ValidateSlug(slug); err == nil {
			t.Fatalf("expected %q to be rejected before it reaches the filesystem", slug)
		}
	}
	// Belt and braces: a validated slug always resolves inside files/html.
	for _, slug := range []string{"a", "my-site", "z9"} {
		clean := filepath.Clean(store.siteDir(slug))
		if filepath.Dir(clean) != filepath.Clean(store.htmlDir()) {
			t.Fatalf("slug %q resolved outside files/html: %v", slug, clean)
		}
	}
}

func TestPublishAndInfo(t *testing.T) {
	store := newStore(t)
	publish(t, store, "my-site", map[string]string{
		"index.html":    "<html>v1</html>",
		"assets/app.js": "console.log(1)",
	})

	info, err := store.Info("my-site")
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if info.Files != 2 {
		t.Fatalf("got %v files, want 2", info.Files)
	}
	if want := int64(len("<html>v1</html>") + len("console.log(1)")); info.Bytes != want {
		t.Fatalf("got %v bytes, want %v", info.Bytes, want)
	}
	if info.URL != "https://html.non.io/my-site" {
		t.Fatalf("got url %q", info.URL)
	}
	if info.ModifiedAt.IsZero() {
		t.Fatal("expected a modification time")
	}
}

func TestInfoMissingSite(t *testing.T) {
	store := newStore(t)
	if _, err := store.Info("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestList(t *testing.T) {
	store := newStore(t)
	if list, err := store.List(); err != nil || len(list) != 0 {
		t.Fatalf("expected an empty list before anything is published, got %v %v", list, err)
	}

	publish(t, store, "one", map[string]string{"index.html": "1"})
	publish(t, store, "two", map[string]string{"index.html": "2"})
	if err := os.MkdirAll(filepath.Join(store.htmlDir(), ".hidden"), 0755); err != nil {
		t.Fatalf("mkdir hidden: %v", err)
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("got %v sites, want 2 (hidden directories must be skipped)", len(list))
	}
	for _, info := range list {
		if info.Slug != "one" && info.Slug != "two" {
			t.Fatalf("unexpected slug %q", info.Slug)
		}
	}
}

func TestDelete(t *testing.T) {
	store := newStore(t)
	publish(t, store, "doomed", map[string]string{"index.html": "bye"})

	existed, err := store.Delete("doomed")
	if err != nil || !existed {
		t.Fatalf("delete: existed=%v err=%v", existed, err)
	}
	if store.Exists("doomed") {
		t.Fatal("expected the site directory to be gone")
	}

	existed, err = store.Delete("doomed")
	if err != nil || existed {
		t.Fatalf("deleting a missing site should be a no-op, got existed=%v err=%v", existed, err)
	}
	assertNoScratchLeft(t, store)
}

func TestCommitReplacesWholeTree(t *testing.T) {
	store := newStore(t)
	publish(t, store, "site", map[string]string{
		"index.html": "<html>v1</html>",
		"stale.html": "gone in v2",
	})
	publish(t, store, "site", map[string]string{"index.html": "<html>v2</html>"})

	if body := read(t, filepath.Join(store.siteDir("site"), "index.html")); body != "<html>v2</html>" {
		t.Fatalf("got %q, want the v2 body", body)
	}
	if _, err := os.Stat(filepath.Join(store.siteDir("site"), "stale.html")); !os.IsNotExist(err) {
		t.Fatal("a replace must not leave files from the previous version behind")
	}
	assertNoScratchLeft(t, store)
}

// A reader hammering index.html across a replace must only ever see a complete
// version of the site: the old body, the new body, or (for the microseconds
// between the two renames) no file at all. A truncated or mixed read is a bug.
func TestReplaceIsNeverHalfWritten(t *testing.T) {
	store := newStore(t)
	const old, new = "<html>old</html>", "<html>new-and-longer</html>"
	publish(t, store, "site", map[string]string{"index.html": old, "a.css": "a{}", "b.css": "b{}"})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			body, err := os.ReadFile(filepath.Join(store.siteDir("site"), "index.html"))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				t.Errorf("unexpected read error: %v", err)
				return
			}
			if string(body) != old && string(body) != new {
				t.Errorf("read a half-written index.html: %q", body)
				return
			}
		}
	}()

	for i := 0; i < 50; i++ {
		publish(t, store, "site", map[string]string{"index.html": new, "a.css": "a{}", "b.css": "b{}"})
		publish(t, store, "site", map[string]string{"index.html": old, "a.css": "a{}", "b.css": "b{}"})
	}
	close(stop)
	wg.Wait()
	assertNoScratchLeft(t, store)
}

func TestFailedPublishLeavesTheLiveSiteAlone(t *testing.T) {
	store := newStore(t)
	publish(t, store, "site", map[string]string{"index.html": "<html>v1</html>"})

	// A staging directory that was never populated, discarded the way a handler
	// discards one after extraction fails.
	staging, err := store.Stage()
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	staging.Discard()

	if body := read(t, filepath.Join(store.siteDir("site"), "index.html")); body != "<html>v1</html>" {
		t.Fatalf("got %q, want the live site untouched", body)
	}
	assertNoScratchLeft(t, store)
}

func TestCommitRollsBackWhenTheSwapFails(t *testing.T) {
	store := newStore(t)
	publish(t, store, "site", map[string]string{"index.html": "<html>v1</html>"})

	staging, err := store.Stage()
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	write(t, filepath.Join(staging.Dir, "index.html"), "<html>v2</html>")
	// Pull the staged directory out from under Commit so its second rename
	// fails; the live site must come back.
	os.RemoveAll(staging.Dir)

	if _, err := staging.Commit("site"); err == nil {
		t.Fatal("expected the commit to fail")
	}
	if body := read(t, filepath.Join(store.siteDir("site"), "index.html")); body != "<html>v1</html>" {
		t.Fatalf("got %q, want the original site restored", body)
	}
}

func TestCommitReportsWhetherItReplaced(t *testing.T) {
	store := newStore(t)

	staging, _ := store.Stage()
	write(t, filepath.Join(staging.Dir, "index.html"), "1")
	if replaced, err := staging.Commit("site"); err != nil || replaced {
		t.Fatalf("first publish: replaced=%v err=%v", replaced, err)
	}

	staging, _ = store.Stage()
	write(t, filepath.Join(staging.Dir, "index.html"), "2")
	if replaced, err := staging.Commit("site"); err != nil || !replaced {
		t.Fatalf("second publish: replaced=%v err=%v", replaced, err)
	}
}

func TestCleanScratch(t *testing.T) {
	store := newStore(t)
	stale, _ := store.Stage()
	fresh, _ := store.Stage()
	keep := filepath.Join(store.tempDir(), "a-real-jwt-upload")
	if err := os.MkdirAll(keep, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{stale.Dir, keep} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}

	if removed := store.CleanScratch(time.Hour); removed != 1 {
		t.Fatalf("removed %v, want 1", removed)
	}
	if _, err := os.Stat(stale.Dir); !os.IsNotExist(err) {
		t.Fatal("expected the stale staging directory to be removed")
	}
	for _, dir := range []string{fresh.Dir, keep} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("expected %v to survive: %v", dir, err)
		}
	}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Root: t.TempDir(), PublicBase: "https://html.non.io"}
}

func publish(t *testing.T, store *Store, slug string, files map[string]string) {
	t.Helper()

	staging, err := store.Stage()
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	defer staging.Discard()
	for name, contents := range files {
		write(t, filepath.Join(staging.Dir, filepath.FromSlash(name)), contents)
	}
	if _, err := staging.Commit(slug); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func write(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatalf("write %v: %v", path, err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %v: %v", path, err)
	}
	return string(body)
}

func assertNoScratchLeft(t *testing.T, store *Store) {
	t.Helper()
	entries, err := os.ReadDir(store.tempDir())
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".publish-") || strings.HasPrefix(entry.Name(), ".trash-") {
			t.Fatalf("scratch directory left behind: %v", entry.Name())
		}
	}
}
