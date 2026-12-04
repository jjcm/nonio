package route

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"soci-html-cdn/util"
	"strings"
)

// DeleteFile removes a published html directory after the post is gone.
// Requires auth. Only deletes when the API says the url is available (no live post).
func DeleteFile(w http.ResponseWriter, r *http.Request) {
	if r.Method == "OPTIONS" {
		util.SendResponse(w, r, "", http.StatusOK)
		return
	}

	if err := r.ParseMultipartForm(1 << 20); err != nil {
		// Also accept application/x-www-form-urlencoded
		if err := r.ParseForm(); err != nil {
			util.SendError(w, r, "Error parsing delete form.", http.StatusBadRequest)
			return
		}
	}

	bearerToken := r.Header.Get("Authorization")
	user, err := util.GetUserEmail(bearerToken)
	if err != nil {
		util.SendError(w, r, "User is not authorized.", http.StatusBadRequest)
		return
	}

	url, err := sanitizeURLSlug(r.FormValue("url"))
	if err != nil {
		util.SendError(w, r, "Invalid url.", http.StatusBadRequest)
		return
	}

	urlIsAvailable, err := util.CheckIfURLIsAvailable(url)
	if err != nil {
		util.SendError(w, r, fmt.Sprintf("Error checking requested url: %v", url), http.StatusInternalServerError)
		return
	}
	if !urlIsAvailable {
		util.SendError(w, r, fmt.Sprintf("Url \"%v\" is still in use.", url), http.StatusBadRequest)
		return
	}

	finalDir := filepath.Join("files", "html", url)
	if _, err := os.Stat(finalDir); os.IsNotExist(err) {
		util.SendResponse(w, r, url, http.StatusOK)
		return
	}

	if err := os.RemoveAll(finalDir); err != nil {
		util.SendError(w, r, "Error deleting html upload.", http.StatusInternalServerError)
		return
	}

	fmt.Printf("%v deleted html/%v\n", user, url)
	util.SendResponse(w, r, url, http.StatusOK)
}

func sanitizeURLSlug(url string) (string, error) {
	url = strings.TrimSpace(url)
	url = strings.ReplaceAll(url, "\\", "/")
	if url == "" || strings.Contains(url, "/") {
		return "", fmt.Errorf("invalid url")
	}
	url = filepath.Base(url)
	if url == "." || url == ".." || url == "/" || url == "" {
		return "", fmt.Errorf("invalid url")
	}
	return url, nil
}
