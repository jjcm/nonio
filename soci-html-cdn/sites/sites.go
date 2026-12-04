// Package sites manages the published static sites under files/html, the
// directory Caddy rewrites every bare /{slug} request into. It is the shared
// implementation behind both the REST API and the MCP server.
package sites

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// MaxSlugLength keeps published urls comfortably short; Nonio post urls are
// generated from titles and never approach this.
const MaxSlugLength = 64

// ErrNotFound is returned for a slug with no published directory.
var ErrNotFound = errors.New("no site is published at that slug")

// slugPattern is deliberately narrower than what Nonio accepts for post urls
// (which also allows uppercase and dots): lowercase alphanumerics separated by
// single hyphens or underscores, starting and ending alphanumeric. That rules
// out ".", "..", hidden files and case-folding collisions on the filesystem in
// one check rather than a pile of special cases.
var slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:[-_][a-z0-9]+)*$`)

// reservedSlugs are names the CDN itself answers on, or directories it owns
// inside files/. Publishing to one of these would shadow a real route.
var reservedSlugs = map[string]bool{
	"api": true, "mcp": true, "temp": true, "html": true, "static": true,
	"upload": true, "move": true, "delete": true,
}

// ValidateSlug normalizes and checks a requested slug.
func ValidateSlug(slug string) (string, error) {
	slug = strings.TrimSpace(slug)
	switch {
	case slug == "":
		return "", fmt.Errorf("slug is required")
	case len(slug) > MaxSlugLength:
		return "", fmt.Errorf("slug must be at most %d characters", MaxSlugLength)
	case !slugPattern.MatchString(slug):
		return "", fmt.Errorf("slug must be lowercase letters, digits, hyphens and underscores, starting and ending alphanumeric")
	case reservedSlugs[slug]:
		return "", fmt.Errorf("slug %q is reserved", slug)
	}
	return slug, nil
}

// Info describes one published site.
type Info struct {
	Slug       string    `json:"slug"`
	URL        string    `json:"url"`
	Files      int       `json:"files"`
	Bytes      int64     `json:"bytes"`
	ModifiedAt time.Time `json:"modifiedAt"`
}

// Store is rooted at the service's files/ directory. Published sites live in
// <Root>/html/<slug>; staging and trash directories live in <Root>/temp so
// that every rename stays within one filesystem and is therefore atomic.
type Store struct {
	Root       string
	PublicBase string
}

func (s *Store) htmlDir() string            { return filepath.Join(s.Root, "html") }
func (s *Store) tempDir() string            { return filepath.Join(s.Root, "temp") }
func (s *Store) siteDir(slug string) string { return filepath.Join(s.htmlDir(), slug) }

func (s *Store) url(slug string) string {
	if s.PublicBase == "" {
		return "/" + slug
	}
	return strings.TrimRight(s.PublicBase, "/") + "/" + slug
}

// Exists reports whether a directory is published at slug.
func (s *Store) Exists(slug string) bool {
	info, err := os.Stat(s.siteDir(slug))
	return err == nil && info.IsDir()
}

// Info walks one published site and summarizes it.
func (s *Store) Info(slug string) (Info, error) {
	dir := s.siteDir(slug)
	stat, err := os.Stat(dir)
	if err != nil || !stat.IsDir() {
		return Info{}, ErrNotFound
	}
	return s.describe(slug, dir, stat.ModTime())
}

// List summarizes every published site, oldest-modified last. Sites are small
// static bundles so each one is walked; with thousands of large sites this
// would want caching.
func (s *Store) List() ([]Info, error) {
	entries, err := os.ReadDir(s.htmlDir())
	if os.IsNotExist(err) {
		return []Info{}, nil
	}
	if err != nil {
		return nil, err
	}

	list := make([]Info, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		stat, err := entry.Info()
		if err != nil {
			continue
		}
		info, err := s.describe(entry.Name(), filepath.Join(s.htmlDir(), entry.Name()), stat.ModTime())
		if err != nil {
			continue
		}
		list = append(list, info)
	}
	return list, nil
}

func (s *Store) describe(slug string, dir string, modTime time.Time) (Info, error) {
	info := Info{Slug: slug, URL: s.url(slug), ModifiedAt: modTime.UTC()}
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		stat, err := entry.Info()
		if err != nil {
			return err
		}
		info.Files++
		info.Bytes += stat.Size()
		if stat.ModTime().After(info.ModifiedAt) {
			info.ModifiedAt = stat.ModTime().UTC()
		}
		return nil
	})
	return info, err
}

// Delete removes a published site, reporting whether anything was there.
func (s *Store) Delete(slug string) (bool, error) {
	dir := s.siteDir(slug)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return false, nil
	}

	// Move out of the served tree first so the slug stops answering the moment
	// the call returns, even if the recursive unlink takes a while.
	trash, err := s.scratchDir("trash")
	if err != nil {
		return false, err
	}
	if err := os.Rename(dir, trash); err != nil {
		return false, err
	}
	return true, os.RemoveAll(trash)
}

// Staging is a scratch directory on the same filesystem as the published
// tree. Content is written here in full and only then swapped into place.
type Staging struct {
	Dir   string
	store *Store
}

// Stage creates a scratch directory for an in-progress publish. The caller
// must call Discard (safe after a successful Commit) to clean up.
func (s *Store) Stage() (*Staging, error) {
	dir, err := s.scratchDir("publish")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	return &Staging{Dir: dir, store: s}, nil
}

// Discard removes the staging directory and whatever is left in it.
func (st *Staging) Discard() {
	if st != nil && st.Dir != "" {
		os.RemoveAll(st.Dir)
	}
}

// Commit swaps the staged content in at slug.
//
// The site is never half-written: extraction finished in the staging
// directory, and publishing is two rename(2) calls — the live directory moves
// aside to a trash name, then the staged directory takes its place. Readers
// see either the whole old site or the whole new one. Linux rename(2) cannot
// overwrite a non-empty directory, so between those two calls there is a
// sub-millisecond window in which the slug 404s rather than serving a mix.
// If the second rename fails, the original site is put back.
func (st *Staging) Commit(slug string) (replaced bool, err error) {
	store := st.store
	final := store.siteDir(slug)
	if err := os.MkdirAll(filepath.Dir(final), 0755); err != nil {
		return false, err
	}

	var trash string
	if _, err := os.Stat(final); err == nil {
		if trash, err = store.scratchDir("trash"); err != nil {
			return false, err
		}
		if err := os.Rename(final, trash); err != nil {
			return false, fmt.Errorf("could not move the existing site aside: %w", err)
		}
		replaced = true
	}

	if err := os.Rename(st.Dir, final); err != nil {
		if replaced {
			os.Rename(trash, final)
		}
		return false, fmt.Errorf("could not publish the staged site: %w", err)
	}

	if trash != "" {
		os.RemoveAll(trash)
	}
	return replaced, nil
}

// scratchDir returns an unused path under <Root>/temp. The leading dot keeps
// these out of the way of the uuid-named temp uploads the JWT flow creates.
func (s *Store) scratchDir(kind string) (string, error) {
	if err := os.MkdirAll(s.tempDir(), 0755); err != nil {
		return "", err
	}
	for attempt := 0; attempt < 5; attempt++ {
		dir := filepath.Join(s.tempDir(), "."+kind+"-"+uuid.New().String())
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			return dir, nil
		}
	}
	return "", fmt.Errorf("could not allocate a scratch directory")
}

// CleanScratch deletes staging and trash directories left behind by a crash.
// Called at startup; anything younger than maxAge belongs to a live request.
func (s *Store) CleanScratch(maxAge time.Duration) int {
	entries, err := os.ReadDir(s.tempDir())
	if err != nil {
		return 0
	}

	removed := 0
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".publish-") && !strings.HasPrefix(name, ".trash-") {
			continue
		}
		stat, err := entry.Info()
		if err != nil || stat.ModTime().After(cutoff) {
			continue
		}
		if os.RemoveAll(filepath.Join(s.tempDir(), name)) == nil {
			removed++
		}
	}
	return removed
}
