package main

import (
	"fmt"
	"net/http"
	"os"
	"soci-html-cdn/apikey"
	"soci-html-cdn/config"
	"soci-html-cdn/mcpserver"
	"soci-html-cdn/publish"
	"soci-html-cdn/route"
	"soci-html-cdn/sites"
	"soci-html-cdn/util"
	"time"
)

func setupRoutes(settings *config.Config) {
	http.HandleFunc("/upload", route.UploadFile)
	http.HandleFunc("/move", route.MoveFile)
	http.HandleFunc("/delete", route.DeleteFile)
	setupAgentAPI(settings)
	// gzip: this CDN serves HTML/CSS/JS, the most compressible payloads in
	// the system, and previously shipped them uncompressed
	http.Handle("/temp/", http.StripPrefix("/temp/", cacheControl("no-store", util.Gzip(http.FileServer(http.Dir("./files/temp")).ServeHTTP))))
	http.Handle("/nonio-embedded-page.js", cacheControl("public, max-age=300", util.Gzip(http.FileServer(http.Dir("./static")).ServeHTTP)))
	http.Handle("/", cacheControl("public, max-age=3600", util.Gzip(http.FileServer(http.Dir("./files")).ServeHTTP)))

	port := os.Getenv("APP_PORT")
	if port == "" {
		port = settings.Port
		if port == "" {
			port = "4205"
		}
	}

	fmt.Printf("Listening on %v\n", port)
	http.ListenAndServe(":"+port, nil)
}

// setupAgentAPI registers the API-key authenticated publish API and MCP
// server. With no keys configured neither is registered at all, so an
// unconfigured deployment behaves exactly as it did before they existed.
func setupAgentAPI(settings *config.Config) {
	keys, short := apikey.Parse(os.Getenv(apikey.EnvVar))
	if short > 0 {
		fmt.Printf("Ignoring %v %v entries shorter than %v characters\n", short, apikey.EnvVar, apikey.MinKeyLength)
	}
	if !keys.Enabled() {
		fmt.Printf("No %v configured: the publish API and MCP server are disabled\n", apikey.EnvVar)
		return
	}

	store := &sites.Store{Root: "files", PublicBase: settings.PublicBase}
	if removed := store.CleanScratch(time.Hour); removed > 0 {
		fmt.Printf("Cleaned up %v abandoned publish directories\n", removed)
	}
	service := &publish.Service{Store: store, SlugAvailable: util.CheckIfURLIsAvailable}

	mcpHandler := (&mcpserver.Server{Service: service, Keys: keys}).Handler()
	http.Handle(route.APIPrefix, (&route.API{Service: service, Keys: keys}).Handler())
	http.Handle(mcpserver.Path, mcpHandler)
	// Clients disagree about the trailing slash; serve both rather than
	// letting /mcp/ fall through to the static file server.
	http.Handle(mcpserver.Path+"/", mcpHandler)

	fmt.Printf("Publish API on %v and MCP server on %v, %v API key(s) loaded\n", route.APIPrefix, mcpserver.Path, keys.Len())
}

func main() {
	if err := config.ParseJSONFile("./config.json", &config.Settings); err != nil {
		panic(err)
	}
	if err := config.Settings.Validate(); err != nil {
		panic(err)
	}

	fmt.Println("Starting html upload server...")
	setupRoutes(&config.Settings)
}
