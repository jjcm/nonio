package route

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"soci-html-cdn/apikey"
	"soci-html-cdn/encode"
	"soci-html-cdn/publish"
	"strings"
)

// APIPrefix is the path the agent-facing REST API is mounted under. Caddy
// routes it to this service before the /{slug} rewrite, so it can never
// collide with a published site.
const APIPrefix = "/api/"

// API serves the API-key authenticated publish endpoints.
type API struct {
	Service *publish.Service
	Keys    *apikey.Set
}

// Handler builds the authenticated mux for APIPrefix.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sites", a.list)
	mux.HandleFunc("GET /api/sites/{slug}", a.info)
	mux.HandleFunc("PUT /api/sites/{slug}", a.put)
	mux.HandleFunc("POST /api/sites/{slug}", a.put)
	mux.HandleFunc("DELETE /api/sites/{slug}", a.delete)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		sendJSONError(w, http.StatusNotFound, "no such endpoint")
	})
	return a.Keys.Authenticate(mux)
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	list, err := a.Service.List()
	if err != nil {
		sendServiceError(w, err)
		return
	}
	sendJSON(w, http.StatusOK, map[string]any{"sites": list, "count": len(list)})
}

func (a *API) info(w http.ResponseWriter, r *http.Request) {
	info, err := a.Service.Info(r.PathValue("slug"))
	if err != nil {
		sendServiceError(w, err)
		return
	}
	sendJSON(w, http.StatusOK, info)
}

func (a *API) delete(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	force := isTrue(r.URL.Query().Get("force"))
	if _, err := a.Service.Delete(slug, force); err != nil {
		sendServiceError(w, err)
		return
	}
	logPublish("deleted", slug, force)
	sendJSON(w, http.StatusOK, map[string]any{"slug": slug, "deleted": true})
}

func (a *API) put(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	force := isTrue(r.URL.Query().Get("force"))

	// Cap the request before any of it is read so an oversized body is
	// rejected rather than buffered.
	r.Body = http.MaxBytesReader(w, r.Body, encode.MaxZipCompressedBytes()+1)

	fill, err := fillFromRequest(r)
	if err != nil {
		sendServiceError(w, err)
		return
	}

	result, err := a.Service.Publish(slug, force, fill)
	if err != nil {
		sendServiceError(w, err)
		return
	}

	status := http.StatusCreated
	action := "published"
	if result.Replaced {
		status, action = http.StatusOK, "replaced"
	}
	logPublish(action, result.Slug, force)
	sendJSON(w, status, result)
}

// fillFromRequest turns the request body into a staging-directory filler.
// multipart/form-data carries either a single archive or a set of loose
// files; anything else is read as a raw archive body.
func fillFromRequest(r *http.Request) (publish.Fill, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		return fillFromMultipart(r)
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, &publish.Error{Status: http.StatusRequestEntityTooLarge, Message: fmt.Sprintf("the request body exceeds the %v MB limit", encode.MaxZipCompressedBytes()>>20)}
	}
	if len(body) == 0 {
		return nil, &publish.Error{Status: http.StatusBadRequest, Message: "the request body is empty; send a zip, tar or tar.gz archive"}
	}
	return publish.FillFromArchive(body), nil
}

func fillFromMultipart(r *http.Request) (publish.Fill, error) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		return nil, &publish.Error{Status: http.StatusBadRequest, Message: "could not parse the multipart form"}
	}

	headers := r.MultipartForm.File["files"]
	if len(headers) == 0 {
		headers = r.MultipartForm.File["file"]
	}
	if len(headers) == 0 {
		return nil, &publish.Error{Status: http.StatusBadRequest, Message: `no files were found in the "files" field`}
	}

	if len(headers) == 1 && encode.IsZipUpload(headers[0].Filename, headers[0].Header.Get("Content-Type")) {
		file, err := headers[0].Open()
		if err != nil {
			return nil, &publish.Error{Status: http.StatusBadRequest, Message: "could not open the uploaded archive"}
		}
		defer file.Close()
		body, err := io.ReadAll(io.LimitReader(file, encode.MaxZipCompressedBytes()+1))
		if err != nil {
			return nil, &publish.Error{Status: http.StatusBadRequest, Message: "could not read the uploaded archive"}
		}
		return publish.FillFromArchive(body), nil
	}

	// Loose multipart parts land flat at the site root: mime/multipart
	// reduces every part's filename to its base name, so a nested site has to
	// arrive as an archive. Same constraint the JWT /upload flow has.
	return func(dir string) error {
		for _, header := range headers {
			file, err := header.Open()
			if err != nil {
				return fmt.Errorf("could not open %v", sanitizeFilename(header.Filename))
			}
			err = encode.SaveUploadedFile(dir, sanitizeFilename(header.Filename), file, header.Size)
			file.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}, nil
}

func isTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func logPublish(action string, slug string, force bool) {
	forced := ""
	if force {
		forced = " (forced over a live post)"
	}
	fmt.Printf("api key %v html/%v%v\n", action, slug, forced)
}

func sendJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func sendJSONError(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, map[string]string{"error": message})
}

func sendServiceError(w http.ResponseWriter, err error) {
	sendJSONError(w, publish.StatusOf(err), err.Error())
}
