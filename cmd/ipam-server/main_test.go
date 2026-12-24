package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServerRefusesToStartWithoutAuthenticator(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, mode := range []string{"", "bogus", "static"} { // static without identity is also unconfigured
		_, _, _, err := buildHandler(context.Background(), options{storeKind: "memory", allocKind: "goipam", authMode: mode}, log)
		if err == nil {
			t.Fatalf("auth mode %q: server must refuse to start", mode)
		}
	}
}

func TestBuildHandlerHeaderAuth(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, ready, closeFn, err := buildHandler(context.Background(), options{storeKind: "memory", allocKind: "simple", authMode: "header", authHeader: "X-Cluster-Identity"}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	// A single replica is the writer by definition, so it must report ready
	// or nothing would ever route to it.
	if !ready() {
		t.Fatal("a non-elected server must report ready")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != 403 {
		t.Fatalf("unauthenticated request must be rejected, got %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("X-Cluster-Identity", "A")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("got %d", rec.Code)
	}
}
