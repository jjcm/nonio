// Package publish holds the logic shared by the REST API and the MCP server:
// slug ownership rules, staged extraction and the atomic swap into place.
package publish

import (
	"errors"
	"fmt"
	"net/http"
	"soci-html-cdn/encode"
	"soci-html-cdn/sites"
)

// Error carries the HTTP status a failure should map to. The MCP server
// ignores the status and shows the message.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func newError(status int, format string, args ...any) *Error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// StatusOf returns the HTTP status an error should be reported with.
func StatusOf(err error) int {
	var typed *Error
	if errors.As(err, &typed) {
		return typed.Status
	}
	return http.StatusInternalServerError
}

// Service publishes sites on behalf of an authenticated API key.
type Service struct {
	Store *sites.Store

	// SlugAvailable reports whether the Nonio API considers a url unclaimed.
	// It is a field so tests can run without the API, and so a deployment
	// could swap in a different source of truth.
	SlugAvailable func(slug string) (bool, error)
}

// Result describes a completed publish.
type Result struct {
	sites.Info
	Replaced bool `json:"replaced"`
}

// Fill populates a staging directory with the site's files. It runs before
// anything is swapped into the live tree, so returning an error leaves any
// existing site at the slug exactly as it was.
type Fill func(dir string) error

// Publish writes a new version of a site at slug.
//
// A slug that a live Nonio post owns is refused with 409 unless force is set.
// Those slugs belong to posts published through the normal /upload + /move
// flow, and silently overwriting one would replace a user's post content with
// an agent's. force exists so an operator can deliberately repair or
// regenerate such a post, and every forced publish is logged.
func (s *Service) Publish(slug string, force bool, fill Fill) (Result, error) {
	slug, err := sites.ValidateSlug(slug)
	if err != nil {
		return Result{}, newError(http.StatusBadRequest, "%v", err)
	}
	if err := s.checkOwnership(slug, force, "overwrite"); err != nil {
		return Result{}, err
	}

	staging, err := s.Store.Stage()
	if err != nil {
		return Result{}, newError(http.StatusInternalServerError, "could not create a staging directory")
	}
	defer staging.Discard()

	if err := fill(staging.Dir); err != nil {
		if StatusOf(err) == http.StatusInternalServerError {
			return Result{}, newError(http.StatusBadRequest, "%v", err)
		}
		return Result{}, err
	}
	if !encode.HasIndexHTML(staging.Dir) {
		return Result{}, newError(http.StatusBadRequest, "the site must contain index.html (or index.htm) at its root")
	}

	replaced, err := staging.Commit(slug)
	if err != nil {
		return Result{}, newError(http.StatusInternalServerError, "%v", err)
	}

	info, err := s.Store.Info(slug)
	if err != nil {
		return Result{}, newError(http.StatusInternalServerError, "the site was published but could not be read back")
	}
	return Result{Info: info, Replaced: replaced}, nil
}

// Delete removes a published site. Like Publish it refuses a slug a live
// Nonio post owns unless force is set, so an agent cannot unpublish a user's
// post by guessing its url.
func (s *Service) Delete(slug string, force bool) (bool, error) {
	slug, err := sites.ValidateSlug(slug)
	if err != nil {
		return false, newError(http.StatusBadRequest, "%v", err)
	}
	if err := s.checkOwnership(slug, force, "delete"); err != nil {
		return false, err
	}

	existed, err := s.Store.Delete(slug)
	if err != nil {
		return false, newError(http.StatusInternalServerError, "could not delete the site")
	}
	if !existed {
		return false, newError(http.StatusNotFound, "%v", sites.ErrNotFound)
	}
	return true, nil
}

// Info summarizes one published site.
func (s *Service) Info(slug string) (sites.Info, error) {
	slug, err := sites.ValidateSlug(slug)
	if err != nil {
		return sites.Info{}, newError(http.StatusBadRequest, "%v", err)
	}
	info, err := s.Store.Info(slug)
	if errors.Is(err, sites.ErrNotFound) {
		return sites.Info{}, newError(http.StatusNotFound, "%v", err)
	}
	if err != nil {
		return sites.Info{}, newError(http.StatusInternalServerError, "could not read the site")
	}
	return info, nil
}

// List summarizes every published site.
func (s *Service) List() ([]sites.Info, error) {
	list, err := s.Store.List()
	if err != nil {
		return nil, newError(http.StatusInternalServerError, "could not list published sites")
	}
	return list, nil
}

// checkOwnership fails closed: if the Nonio API cannot be reached we do not
// know whether a post owns the slug, so the call is refused rather than
// risking a user's post.
func (s *Service) checkOwnership(slug string, force bool, action string) error {
	if force || s.SlugAvailable == nil {
		return nil
	}
	available, err := s.SlugAvailable(slug)
	if err != nil {
		return newError(http.StatusBadGateway, "could not reach the Nonio API to check whether %q belongs to a post", slug)
	}
	if !available {
		return newError(http.StatusConflict, "%q belongs to a live Nonio post; pass force to %v it anyway", slug, action)
	}
	return nil
}
