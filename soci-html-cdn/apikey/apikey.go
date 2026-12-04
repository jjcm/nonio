// Package apikey holds the service API keys that authenticate the agent-facing
// publish API and MCP server. Keys are shared secrets for machines, entirely
// separate from the Nonio user JWTs that /upload and /move accept.
package apikey

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

// EnvVar is the environment variable the keys are read from: a comma separated
// list, typically supplied through a systemd EnvironmentFile so the secrets
// never land in the unit file or in git.
const EnvVar = "HTML_CDN_API_KEYS"

// MinKeyLength rejects keys short enough to be guessable. 24 characters of
// base64 is ~144 bits.
const MinKeyLength = 24

// Set is an immutable collection of accepted keys, stored as digests so a
// comparison can run in constant time regardless of the candidate's length.
type Set struct {
	digests [][sha256.Size]byte
}

// Parse builds a Set from a comma separated list. Blank entries are skipped and
// entries shorter than MinKeyLength are rejected; the returned count of skipped
// short keys lets the caller warn without ever echoing key material.
func Parse(raw string) (*Set, int) {
	set := &Set{}
	short := 0
	for _, field := range strings.Split(raw, ",") {
		key := strings.TrimSpace(field)
		switch {
		case key == "":
		case len(key) < MinKeyLength:
			short++
		default:
			set.digests = append(set.digests, sha256.Sum256([]byte(key)))
		}
	}
	return set, short
}

// Enabled reports whether any usable key was configured. When it is false the
// caller must leave the API-key protected endpoints unregistered.
func (s *Set) Enabled() bool { return s != nil && len(s.digests) > 0 }

// Len is the number of accepted keys, safe to log.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.digests)
}

// Valid reports whether candidate is one of the configured keys. Every key is
// checked with subtle.ConstantTimeCompare and no early exit, so the work done
// does not depend on which key matched or on how far a wrong key got.
func (s *Set) Valid(candidate string) bool {
	if !s.Enabled() || candidate == "" {
		return false
	}
	sum := sha256.Sum256([]byte(candidate))
	match := 0
	for i := range s.digests {
		match |= subtle.ConstantTimeCompare(sum[:], s.digests[i][:])
	}
	return match == 1
}

// Token pulls the presented key out of a request. An `Authorization: Bearer`
// header is the documented form; X-API-Key is accepted because some MCP and
// HTTP clients cannot set an arbitrary Authorization header.
func Token(r *http.Request) string {
	if header := r.Header.Get("Authorization"); header != "" {
		if scheme, value, found := strings.Cut(header, " "); found && strings.EqualFold(scheme, "bearer") {
			return strings.TrimSpace(value)
		}
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

// Authenticate wraps next so it only runs for requests carrying a valid key.
// The rejection body never echoes the presented credential.
func (s *Set) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.Valid(Token(r)) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="html.non.io"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"a valid API key is required"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}
