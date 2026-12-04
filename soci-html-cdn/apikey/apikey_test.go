package apikey

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	keyA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	keyB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestParse(t *testing.T) {
	set, short := Parse("  " + keyA + " ,," + keyB + ",tooshort")
	if short != 1 {
		t.Fatalf("expected 1 short key, got %v", short)
	}
	if set.Len() != 2 {
		t.Fatalf("expected 2 keys, got %v", set.Len())
	}
	if !set.Enabled() {
		t.Fatal("expected the set to be enabled")
	}
	for _, key := range []string{keyA, keyB} {
		if !set.Valid(key) {
			t.Fatalf("expected %q... to be accepted", key[:4])
		}
	}
}

func TestParseWithoutUsableKeysIsDisabled(t *testing.T) {
	for _, raw := range []string{"", "   ", ",,", "short,alsoshort"} {
		set, _ := Parse(raw)
		if set.Enabled() {
			t.Fatalf("expected %q to produce a disabled set", raw)
		}
		if set.Valid("") || set.Valid(keyA) {
			t.Fatalf("a disabled set must reject everything, %q did not", raw)
		}
	}
}

func TestValidRejectsNearMisses(t *testing.T) {
	set, _ := Parse(keyA)
	for _, candidate := range []string{"", keyA[:len(keyA)-1], keyA + "a", strings.ToUpper(keyA), keyB} {
		if set.Valid(candidate) {
			t.Fatalf("expected candidate of length %v to be rejected", len(candidate))
		}
	}
}

func TestNilSetIsDisabled(t *testing.T) {
	var set *Set
	if set.Enabled() || set.Len() != 0 || set.Valid(keyA) {
		t.Fatal("a nil set must be disabled and reject everything")
	}
}

func TestToken(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{"bearer", map[string]string{"Authorization": "Bearer " + keyA}, keyA},
		{"lowercase scheme", map[string]string{"Authorization": "bearer " + keyA}, keyA},
		{"padded", map[string]string{"Authorization": "Bearer   " + keyA + "  "}, keyA},
		{"api key header", map[string]string{"X-API-Key": keyA}, keyA},
		{"basic is not a bearer", map[string]string{"Authorization": "Basic " + keyA}, ""},
		{"no scheme", map[string]string{"Authorization": keyA}, ""},
		{"nothing", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
			for name, value := range tc.headers {
				r.Header.Set(name, value)
			}
			if got := Token(r); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAuthenticate(t *testing.T) {
	set, _ := Parse(keyA)
	reached := false
	handler := set.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusNoContent)
	}))

	cases := []struct {
		name       string
		authHeader string
		wantStatus int
		wantReach  bool
	}{
		{"valid key", "Bearer " + keyA, http.StatusNoContent, true},
		{"wrong key", "Bearer " + keyB, http.StatusUnauthorized, false},
		{"missing header", "", http.StatusUnauthorized, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached = false
			r := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
			if tc.authHeader != "" {
				r.Header.Set("Authorization", tc.authHeader)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)

			if w.Code != tc.wantStatus {
				t.Fatalf("got status %v, want %v", w.Code, tc.wantStatus)
			}
			if reached != tc.wantReach {
				t.Fatalf("handler reached = %v, want %v", reached, tc.wantReach)
			}
			if tc.wantStatus == http.StatusUnauthorized {
				if w.Header().Get("WWW-Authenticate") == "" {
					t.Fatal("expected a WWW-Authenticate challenge")
				}
				if strings.Contains(w.Body.String(), keyB) {
					t.Fatal("the rejection body must not echo the presented key")
				}
			}
		})
	}
}
