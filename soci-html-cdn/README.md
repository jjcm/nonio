# soci-html-cdn

Serves html.non.io on port 4205: the static HTML posts people publish on Nonio,
plus an API-key authenticated publish API and MCP server so AI agents can
publish static sites without a Nonio user account.

Build and run with no extra tooling:

```
go build -o html-cdn .
./html-cdn
```

Requires **Go 1.23 or newer** (the MCP SDK's floor). Dependencies are vendored
in `vendor/`, so the build needs no network access and no module cache.

## Two ways in

| Flow | Auth | Who uses it |
|------|------|-------------|
| `POST /upload` then `POST /move` | Nonio user JWT, checked against the API | The Nonio web frontend, on behalf of a logged-in user publishing an HTML post |
| `PUT /api/sites/<slug>` and the MCP server at `/mcp` | Service API key | Agents and scripts publishing standalone static sites |

Both write to `files/html/<slug>/` and are served the same way. The JWT flow is
untouched by the API-key flow; neither can be used to bypass the other.

## Configuration

`config.json` (copied from `config.json.example` on first run):

| Key | Default | What it does |
|-----|---------|--------------|
| `port` | `4205` | Listen port; `APP_PORT` overrides it |
| `api_host` | `https://api.non.io` | Nonio API, used for JWT validation and slug ownership |
| `public_base` | `https://html.non.io` | Origin used to build the urls the API reports back |

Environment variables:

| Variable | What it does |
|----------|--------------|
| `HTML_CDN_API_KEYS` | Comma-separated service API keys. **Without it the publish API and MCP server are not registered at all** and the service behaves exactly as it did before they existed. Keys shorter than 24 characters are ignored with a warning. |
| `HTML_CDN_PUBLIC_BASE` | Overrides `public_base` |
| `APP_PORT` | Overrides `port` |

Keys are compared in constant time against SHA-256 digests and are never
logged, echoed in an error, or written to disk by the service. Generate one
with `openssl rand -base64 32`.

## Publish API

Every endpoint takes `Authorization: Bearer <api-key>` (`X-API-Key: <api-key>`
also works for clients that cannot set an arbitrary `Authorization` header) and
answers JSON.

| Route | What it does |
|-------|--------------|
| `GET /api/sites` | List every published site |
| `GET /api/sites/<slug>` | File count, total bytes and last modification time |
| `PUT /api/sites/<slug>` | Publish or replace the site at `<slug>` (`POST` is accepted too) |
| `DELETE /api/sites/<slug>` | Remove the site |

`PUT` accepts the site as a raw request body holding a **zip, tar or tar.gz**
archive (the format is sniffed from the leading bytes, not from the
`Content-Type`), or as `multipart/form-data` with a `files` field containing
either one archive or a set of loose files. The archive must contain
`index.html` or `index.htm` at its root. Loose multipart files land flat at the
site root — `mime/multipart` reduces every part's filename to its base name —
so a site with subdirectories has to arrive as an archive.

Status codes: `201` created, `200` replaced or read, `400` bad slug or bad
archive, `401` missing or wrong key, `404` no such site, `409` the slug belongs
to a live Nonio post, `413` too large, `502` the Nonio API could not be reached.

### Slugs

Lowercase letters, digits, hyphens and underscores, starting and ending
alphanumeric, at most 64 characters: `my-demo`, `report_2026`, `v2`. This is
deliberately narrower than what Nonio accepts for post urls (which also allows
uppercase and dots) — it rules out `.`, `..`, hidden files and case-folding
collisions in one check. `api`, `mcp`, `temp`, `html`, `static`, `upload`,
`move` and `delete` are reserved.

### Slugs owned by a Nonio post

Before publishing or deleting, the service asks the Nonio API whether the slug
is free. **A slug a live post owns is refused with `409`** — those belong to
users who published through the normal flow, and silently overwriting one would
replace someone's post with an agent's output.

Pass `?force=true` to go ahead anyway. It exists so an operator can deliberately
repair or regenerate a post's content, and every forced call is logged. If the
Nonio API cannot be reached the check **fails closed** with `502`: rather than
guess, the service refuses. `force` also skips that check, so a publish is still
possible during an API outage.

### Limits

| Limit | Value |
|-------|-------|
| Compressed archive | 50 MB |
| Uncompressed total | 200 MB |
| Single file | 25 MB |
| Files per archive | 10,000 |
| Compression ratio | 100:1 |
| Path depth | 20 |
| Blocked file types | `.exe` |
| Inline base64 over MCP | 8 MB decoded |

### curl examples

```bash
KEY=... # the value from HTML_CDN_API_KEYS

# Publish (or replace) a site from a zip
cd my-site && zip -qr /tmp/my-site.zip . && cd -
curl -X PUT "https://html.non.io/api/sites/my-demo" \
  -H "Authorization: Bearer $KEY" \
  --data-binary @/tmp/my-site.zip

# ...or from a tarball
tar czf /tmp/my-site.tgz -C my-site .
curl -X PUT "https://html.non.io/api/sites/my-demo" \
  -H "Authorization: Bearer $KEY" \
  --data-binary @/tmp/my-site.tgz

# ...or as loose files (flat sites only)
curl -X PUT "https://html.non.io/api/sites/my-demo" \
  -H "Authorization: Bearer $KEY" \
  -F "files=@index.html" -F "files=@style.css"

# List, inspect, delete
curl -H "Authorization: Bearer $KEY" https://html.non.io/api/sites
curl -H "Authorization: Bearer $KEY" https://html.non.io/api/sites/my-demo
curl -X DELETE -H "Authorization: Bearer $KEY" https://html.non.io/api/sites/my-demo

# Take over a slug that belongs to a live post
curl -X PUT "https://html.non.io/api/sites/my-demo?force=true" \
  -H "Authorization: Bearer $KEY" --data-binary @/tmp/my-site.zip
```

The published site is then live at `https://html.non.io/my-demo`.

### Replacing a site is atomic

A publish extracts into a staging directory under `files/temp/` and only then
swaps it into place, so a visitor never sees a half-written site. The swap is
two `rename(2)` calls on the same filesystem: the live directory moves aside,
then the staged directory takes its place. Linux cannot overwrite a non-empty
directory in one rename, so there is a sub-millisecond window in which the slug
404s rather than serving a mix of old and new files. If the second rename fails
the original site is put back. A publish that fails for any reason — bad
archive, missing `index.html`, a slug a post owns — never touches the live site.

## MCP server

Streamable HTTP at `https://html.non.io/mcp`, same bearer key, four tools:

| Tool | What it does |
|------|--------------|
| `publish_site` | Publish or replace a site from `archive_base64` or `archive_url`, with optional `force` |
| `list_sites` | List every published site |
| `get_site` | One site's file count, size and modification time |
| `delete_site` | Remove a site, with optional `force` |

`publish_site` takes the archive either way:

- **`archive_base64`** is the practical choice when the agent has the files
  locally, which is the usual case. The cost is that the whole archive travels
  base64 encoded (+33%) inside one JSON-RPC message that both the agent's
  context budget and this process hold in memory, so it is capped at **8 MB
  decoded** (~11 MB on the wire). Standard and url-safe alphabets, padded or
  not, line-wrapped, and a leading `data:…;base64,` are all accepted.
- **`archive_url`** has the server download the archive instead, which streams
  and gets the full **50 MB** limit. The url must be http(s) and must resolve
  to a public address: connections to loopback, private, link-local and
  carrier-grade-NAT addresses are refused at dial time, so a redirect chain or
  a rebinding DNS record cannot turn this into an SSRF proxy.

The server runs stateless with JSON responses rather than SSE streams, which
survives Cloudflare buffering and a systemd restart landing a request on a
fresh process.

### Adding it to a client

Cursor (`~/.cursor/mcp.json`), Claude Desktop and anything else that speaks
streamable HTTP:

```json
{
  "mcpServers": {
    "nonio-html": {
      "url": "https://html.non.io/mcp",
      "headers": { "Authorization": "Bearer YOUR_API_KEY" }
    }
  }
}
```

For a client that only speaks stdio, bridge it with `mcp-remote`:

```json
{
  "mcpServers": {
    "nonio-html": {
      "command": "npx",
      "args": ["-y", "mcp-remote", "https://html.non.io/mcp",
               "--header", "Authorization: Bearer YOUR_API_KEY"]
    }
  }
}
```

Check it by hand:

```bash
curl -X POST https://html.non.io/mcp \
  -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

## Deploying

Nothing new is needed on the host beyond a Go 1.23+ toolchain.

1. Put the keys in an EnvironmentFile that is **not** in git, readable only by
   the service user:

   ```bash
   sudo install -d -m 0750 -o fable -g fable /etc/nonio
   printf 'HTML_CDN_API_KEYS=%s\n' "$(openssl rand -base64 32)" \
     | sudo tee /etc/nonio/html-cdn.env > /dev/null
   sudo chmod 0640 /etc/nonio/html-cdn.env
   sudo chown root:fable /etc/nonio/html-cdn.env
   ```

   Rotate by adding a second comma-separated key, moving clients over, then
   dropping the old one.

2. Copy the tree over, build, and restart:

   ```bash
   cd /home/fable/nonio/soci-html-cdn
   go build -o html-cdn .
   sudo systemctl restart nonio-html-cdn.service
   ```

3. Add the Caddy routes (below) and `sudo systemctl reload caddy`.

See `systemd/soci-html-cdn.service` for the unit and
`deploy/Caddyfile.snippet` for the vhost.

### Caddy

`/api*` and `/mcp*` must be handled **before** the `/{slug}` rewrite, or Caddy
turns `/api/sites/my-demo` into `/html/api/sites/my-demo` and the file server
404s it.

```caddy
html.non.io {
	encode zstd gzip

	# Agent publish API and MCP server. These must come before the slug
	# rewrite below, which would otherwise swallow them.
	handle /api* {
		reverse_proxy 127.0.0.1:4205
	}
	handle /mcp* {
		reverse_proxy 127.0.0.1:4205
	}

	# The JWT upload flow and the service's own assets.
	handle /upload* {
		reverse_proxy 127.0.0.1:4205
	}
	handle /move* {
		reverse_proxy 127.0.0.1:4205
	}
	handle /delete* {
		reverse_proxy 127.0.0.1:4205
	}
	handle /temp* {
		reverse_proxy 127.0.0.1:4205
	}
	handle /nonio-embedded-page.js {
		reverse_proxy 127.0.0.1:4205
	}

	# Everything else is a published site: /my-demo -> /html/my-demo
	handle {
		rewrite * /html{uri}
		reverse_proxy 127.0.0.1:4205
	}
}
```

Request bodies up to 50 MB reach the service, so make sure nothing in front
(Caddy's `request_body max_size`, Cloudflare's upload limit) caps them lower
than you want.

### Verifying a deploy

```bash
KEY=$(sudo grep -oP '(?<=^HTML_CDN_API_KEYS=).*' /etc/nonio/html-cdn.env | cut -d, -f1)

# The service came up with the keys loaded
sudo journalctl -u nonio-html-cdn.service -n 20 --no-pager | grep 'Publish API'

# Auth is enforced, and Caddy is routing /api before the rewrite
curl -s -o /dev/null -w '%{http_code}\n' https://html.non.io/api/sites            # 401
curl -s -H "Authorization: Bearer $KEY" https://html.non.io/api/sites             # {"count":...}

# Round-trip a throwaway site
printf '<!DOCTYPE html><html><body>deploy check</body></html>' > /tmp/index.html
(cd /tmp && zip -q /tmp/check.zip index.html)
curl -s -X PUT -H "Authorization: Bearer $KEY" --data-binary @/tmp/check.zip \
  https://html.non.io/api/sites/deploy-check
curl -s https://html.non.io/deploy-check                                          # deploy check
curl -s -X DELETE -H "Authorization: Bearer $KEY" https://html.non.io/api/sites/deploy-check

# MCP responds
curl -s -X POST https://html.non.io/mcp -H "Authorization: Bearer $KEY" \
  -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'

# And the pre-existing flow still works
curl -s -o /dev/null -w '%{http_code}\n' https://html.non.io/nonio-embedded-page.js   # 200
```

## Tests

```
go test ./...
go vet ./...
```
