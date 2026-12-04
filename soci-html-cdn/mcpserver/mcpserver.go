// Package mcpserver exposes the publish API as MCP tools over streamable
// HTTP, so an agent can publish to html.non.io without anyone writing a
// bespoke HTTP client for it.
package mcpserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"soci-html-cdn/apikey"
	"soci-html-cdn/publish"
	"soci-html-cdn/sites"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Path is where the MCP endpoint is mounted.
const Path = "/mcp"

// MaxInlineBytes caps the archive an agent may inline as base64.
//
// Inlining is the only option for an agent holding files locally, but it is
// expensive: the archive is base64 encoded (+33%) inside a single JSON-RPC
// message that both the agent's context budget and this process buffer whole.
// 8 MB of zip is a generous static site and still an ~11 MB request. Anything
// larger should be uploaded somewhere and passed as archive_url, which
// streams and gets the full 50 MB archive limit.
const MaxInlineBytes = 8 << 20

// Server wires the publish service into an MCP server.
type Server struct {
	Service *publish.Service
	Keys    *apikey.Set
	Version string
}

// Handler returns the authenticated streamable-HTTP handler for Path.
func (s *Server) Handler() http.Handler {
	server := s.mcpServer()
	// Stateless avoids per-session state, which matters behind Cloudflare and
	// a restarting systemd unit: any request can land on a fresh process.
	// JSONResponse avoids long-lived SSE streams, which Cloudflare buffers.
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
	return s.Keys.Authenticate(handler)
}

func (s *Server) mcpServer() *mcp.Server {
	version := s.Version
	if version == "" {
		version = "1.0.0"
	}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "nonio-html-cdn",
		Title:   "Nonio HTML CDN",
		Version: version,
	}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name:  "publish_site",
		Title: "Publish a static site",
		Description: "Publish or replace a static site at https://html.non.io/<slug>. " +
			"Supply the site as a zip, tar or tar.gz archive, either inline as base64 in archive_base64 " +
			"(simplest when the files are local; keep it under 8 MB) or as archive_url for this server to " +
			"download (up to 50 MB). The archive must contain index.html at its root. " +
			"Replacing an existing site is atomic: visitors see the old site or the new one, never a mix.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true},
	}, s.publishSite)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_sites",
		Title:       "List published sites",
		Description: "List every static site published on html.non.io through this API, with file count, total size and last modification time.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.listSites)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_site",
		Title:       "Get one site's details",
		Description: "Return the file count, total size and last modification time of one published site.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.getSite)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "delete_site",
		Title:       "Delete a published site",
		Description: "Permanently remove a static site from html.non.io. This cannot be undone.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, s.deleteSite)

	return server
}

// PublishInput is the publish_site argument set.
type PublishInput struct {
	Slug          string `json:"slug" jsonschema:"the url path to publish at, e.g. \"my-demo\" for https://html.non.io/my-demo. Lowercase letters, digits, hyphens and underscores only."`
	ArchiveBase64 string `json:"archive_base64,omitempty" jsonschema:"the site as a base64 encoded zip, tar or tar.gz archive with index.html at its root. Use for archives under 8 MB."`
	ArchiveURL    string `json:"archive_url,omitempty" jsonschema:"an http(s) url this server downloads the archive from instead of inlining it. Must resolve to a public address. Use for archives too large to inline."`
	Force         bool   `json:"force,omitempty" jsonschema:"set to true to publish over a slug that belongs to a live Nonio post. Off by default so an agent cannot overwrite a user's post."`
}

// SiteOutput is the publish_site and get_site result.
type SiteOutput struct {
	Slug       string `json:"slug"`
	URL        string `json:"url"`
	Files      int    `json:"files"`
	Bytes      int64  `json:"bytes"`
	ModifiedAt string `json:"modified_at"`
	Replaced   bool   `json:"replaced,omitempty" jsonschema:"true when this call replaced an existing site rather than creating a new one"`
}

// ListOutput is the list_sites result.
type ListOutput struct {
	Sites []SiteOutput `json:"sites"`
	Count int          `json:"count"`
}

// SlugInput identifies a single site.
type SlugInput struct {
	Slug string `json:"slug" jsonschema:"the slug to look up"`
}

// DeleteInput is the delete_site argument set.
type DeleteInput struct {
	Slug  string `json:"slug" jsonschema:"the slug to delete"`
	Force bool   `json:"force,omitempty" jsonschema:"set to true to delete a slug that belongs to a live Nonio post"`
}

// DeleteOutput is the delete_site result.
type DeleteOutput struct {
	Slug    string `json:"slug"`
	Deleted bool   `json:"deleted"`
}

// Returning an error from these handlers is the SDK's idiom for a tool error:
// it comes back to the agent as text with isError set, so the model can read
// what went wrong and retry, instead of the session seeing a protocol fault.

func (s *Server) publishSite(ctx context.Context, _ *mcp.CallToolRequest, in PublishInput) (*mcp.CallToolResult, SiteOutput, error) {
	archive, err := s.archiveFor(ctx, in)
	if err != nil {
		return nil, SiteOutput{}, err
	}

	result, err := s.Service.Publish(in.Slug, in.Force, publish.FillFromArchive(archive))
	if err != nil {
		return nil, SiteOutput{}, err
	}

	action := "published"
	if result.Replaced {
		action = "replaced"
	}
	fmt.Printf("mcp %v html/%v\n", action, result.Slug)

	out := siteOutput(result.Info)
	out.Replaced = result.Replaced
	return text("Site %v at %v (%v files, %v bytes).", action, result.URL, result.Files, result.Bytes), out, nil
}

func (s *Server) listSites(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, ListOutput, error) {
	list, err := s.Service.List()
	if err != nil {
		return nil, ListOutput{}, err
	}

	out := ListOutput{Sites: make([]SiteOutput, 0, len(list)), Count: len(list)}
	lines := make([]string, 0, len(list))
	for _, info := range list {
		out.Sites = append(out.Sites, siteOutput(info))
		lines = append(lines, fmt.Sprintf("%v — %v (%v files, %v bytes)", info.Slug, info.URL, info.Files, info.Bytes))
	}
	if len(lines) == 0 {
		return text("No sites are published yet."), out, nil
	}
	return text("%v published sites:\n%v", len(lines), strings.Join(lines, "\n")), out, nil
}

func (s *Server) getSite(_ context.Context, _ *mcp.CallToolRequest, in SlugInput) (*mcp.CallToolResult, SiteOutput, error) {
	info, err := s.Service.Info(in.Slug)
	if err != nil {
		return nil, SiteOutput{}, err
	}
	return text("%v — %v (%v files, %v bytes, modified %v).", info.Slug, info.URL, info.Files, info.Bytes, info.ModifiedAt.Format("2006-01-02 15:04 MST")), siteOutput(info), nil
}

func (s *Server) deleteSite(_ context.Context, _ *mcp.CallToolRequest, in DeleteInput) (*mcp.CallToolResult, DeleteOutput, error) {
	if _, err := s.Service.Delete(in.Slug, in.Force); err != nil {
		return nil, DeleteOutput{}, err
	}
	fmt.Printf("mcp deleted html/%v\n", in.Slug)
	return text("Deleted %v.", in.Slug), DeleteOutput{Slug: in.Slug, Deleted: true}, nil
}

func (s *Server) archiveFor(ctx context.Context, in PublishInput) ([]byte, error) {
	hasInline, hasURL := in.ArchiveBase64 != "", in.ArchiveURL != ""
	switch {
	case hasInline && hasURL:
		return nil, fmt.Errorf("pass either archive_base64 or archive_url, not both")
	case hasURL:
		return publish.FetchArchive(ctx, in.ArchiveURL)
	case !hasInline:
		return nil, fmt.Errorf("pass the site as archive_base64 or archive_url")
	}

	encoded := stripBase64Noise(in.ArchiveBase64)
	// Reject on the encoded length first so an oversized blob is never decoded
	// into another copy in memory.
	if int64(len(encoded))/4*3 > MaxInlineBytes {
		return nil, oversizeInline()
	}

	archive, err := decodeBase64(encoded)
	if err != nil {
		return nil, fmt.Errorf("archive_base64 is not valid base64")
	}
	if len(archive) > MaxInlineBytes {
		return nil, oversizeInline()
	}
	return archive, nil
}

func oversizeInline() error {
	return fmt.Errorf("the inline archive is larger than %v MB; upload it somewhere and pass archive_url instead", MaxInlineBytes>>20)
}

// stripBase64Noise removes the line breaks and data: prefix agents add when
// they stitch base64 together by hand.
func stripBase64Noise(encoded string) string {
	if _, after, found := strings.Cut(encoded, ";base64,"); found {
		encoded = after
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, encoded)
}

// decodeBase64 accepts the standard and url-safe alphabets, padded or not,
// because agents produce all four.
func decodeBase64(encoded string) ([]byte, error) {
	var err error
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		var decoded []byte
		if decoded, err = encoding.DecodeString(encoded); err == nil {
			return decoded, nil
		}
	}
	return nil, err
}

func siteOutput(info sites.Info) SiteOutput {
	return SiteOutput{
		Slug:       info.Slug,
		URL:        info.URL,
		Files:      info.Files,
		Bytes:      info.Bytes,
		ModifiedAt: info.ModifiedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
}

func text(format string, args ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, args...)}}}
}

func boolPtr(value bool) *bool { return &value }
