package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
)

// userEmail reads the identity oauth2-proxy forwards on ADMIN requests. Empty
// when running locally without the proxy; that's fine — it's only a provenance
// stamp for `updated_by`, never used for access control (the ingress does that).
// Public handlers must NOT call this: a public request could carry a forged
// header since the public ingress doesn't strip it.
func userEmail(r *http.Request) string {
	return r.Header.Get("X-Auth-Request-Email")
}

// decodeJSON decodes a capped request body into dst, rejecting unknown fields.
// Returns false (and writes a 400) on any error.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func methodNotAllowed(w http.ResponseWriter, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}
