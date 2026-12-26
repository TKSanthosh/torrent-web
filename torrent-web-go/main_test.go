package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/time/rate"
)

func TestIsSupportedTorrentURI(t *testing.T) {
	if !isSupportedTorrentURI("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567") {
		t.Fatal("expected magnet URI to be valid")
	}
	if !isSupportedTorrentURI("https://example.com/test.torrent") {
		t.Fatal("expected https URI to be valid")
	}
	if !isSupportedTorrentURI("0123456789abcdef0123456789abcdef01234567") {
		t.Fatal("expected 40-char infohash to be valid")
	}
	if isSupportedTorrentURI("not a link") {
		t.Fatal("expected garbage string to be invalid")
	}
}

func TestExtractMagnetName(t *testing.T) {
	uri := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Sample%20Movie%20%282026%29"
	got := extractMagnetName(uri)
	want := "Sample Movie (2026)"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestHTTPEndpoints(t *testing.T) {
	dlLim := rate.NewLimiter(rate.Inf, 0)
	ulLim := rate.NewLimiter(rate.Inf, 0)
	srv := newAppServer(t.TempDir(), nil, dlLim, ulLim)
	handler := srv.routes()

	req := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/info, got %d", rec.Code)
	}

	badReq := httptest.NewRequest(http.MethodPost, "/api/torrents/magnet", bytes.NewBufferString(`{"uri":"bad"}`))
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid magnet, got %d", badRec.Code)
	}

	limReq := httptest.NewRequest(http.MethodPost, "/api/limits", bytes.NewBufferString(`{"upload_bps":1048576}`))
	limRec := httptest.NewRecorder()
	handler.ServeHTTP(limRec, limReq)
	if limRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/limits, got %d", limRec.Code)
	}
	var parsed limitsPayload
	if err := json.NewDecoder(limRec.Body).Decode(&parsed); err != nil {
		t.Fatalf("decode limits response: %v", err)
	}
	if parsed.UploadBps == nil || *parsed.UploadBps != 1048576 {
		t.Fatalf("expected upload_bps 1048576, got %+v", parsed.UploadBps)
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/torrents/999", nil)
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing torrent delete, got %d", delRec.Code)
	}
}
