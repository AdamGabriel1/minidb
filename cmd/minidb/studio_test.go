package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"minidb/internal/studio"
)

func TestStudioHTTP(t *testing.T) {
	s, err := studio.NewMemory()
	if err != nil {
		t.Fatal(err)
	}
	h := studioHandler(s)
	for _, c := range []struct {
		method, path, host, origin, want string
		code                             int
	}{
		{"GET", "/", "127.0.0.1:8095", "", "<!doctype html>", 200},
		{"GET", "/api.js", "localhost:8095", "", "fetch(`api/", 200},
		{"POST", "/api/estado", "localhost:8095", "http://localhost:8095", `"espacos"`, 200},
		{"POST", "/api/estado", "localhost:8095", "http://outro.example", "origem", 403},
		{"POST", "/api/estado", "outro.example", "", "localhost", 403},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %s (%s, %s): %d %.80s", c.method, c.path, c.host, c.origin, w.Code, w.Body)
		}
	}
}
