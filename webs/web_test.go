package webs

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestInitStaticServesEmbeddedBundleAndSPAFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	if err := InitStatic(engine); err != nil {
		t.Fatalf("InitStatic failed: %v", err)
	}

	// SPA route should return embedded index.html with no-cache & ETag.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("SPA fallback status = %d, want 200", rec.Code)
	}
	if !strings.Contains(strings.ToLower(rec.Body.String()), "<html") {
		t.Fatalf("expected HTML document from SPA fallback")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("SPA Cache-Control = %q, want no-cache", got)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("expected ETag header on index.html")
	}

	// Conditional request with matching ETag returns 304 Not Modified.
	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req304.Header.Set("If-None-Match", etag)
	engine.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("expected empty body for 304 response, got %d bytes", rec304.Body.Len())
	}

	// Request with Accept-Encoding: gzip receives pre-compressed gzip payload.
	recGz := httptest.NewRecorder()
	reqGz := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip, deflate, br")
	engine.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK {
		t.Fatalf("gzip status = %d, want 200", recGz.Code)
	}
	if recGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip, got %q", recGz.Header().Get("Content-Encoding"))
	}
	gzReader, err := gzip.NewReader(bytes.NewReader(recGz.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decompressed, err := io.ReadAll(gzReader)
	_ = gzReader.Close()
	if err != nil {
		t.Fatalf("decompress gzip response: %v", err)
	}
	if !bytes.Equal(decompressed, rec.Body.Bytes()) {
		t.Fatalf("decompressed gzip body does not match raw body")
	}

	// Hashed JS/CSS bundle receives immutable cache header and strong gzip ratio.
	var hashedPath string
	_ = StaticFile(Static(), func(fileMap map[string][]byte) {
		for k := range fileMap {
			rel := strings.TrimPrefix(k, "navmesh-web/browser/")
			if hashedAssetPattern.MatchString(rel) {
				hashedPath = "/" + rel
				break
			}
		}
	})
	if hashedPath == "" {
		t.Fatalf("expected at least one hashed JS/CSS bundle in embedded zip")
	}
	recRawAsset := httptest.NewRecorder()
	engine.ServeHTTP(recRawAsset, httptest.NewRequest(http.MethodGet, hashedPath, nil))
	recGzAsset := httptest.NewRecorder()
	reqGzAsset := httptest.NewRequest(http.MethodGet, hashedPath, nil)
	reqGzAsset.Header.Set("Accept-Encoding", "gzip")
	engine.ServeHTTP(recGzAsset, reqGzAsset)
	if !strings.Contains(recGzAsset.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("hashed asset Cache-Control = %q, want immutable", recGzAsset.Header().Get("Cache-Control"))
	}
	if recGzAsset.Header().Get("Content-Encoding") == "gzip" && recGzAsset.Body.Len() >= recRawAsset.Body.Len() {
		t.Fatalf("expected gzipped asset (%d) smaller than raw (%d)", recGzAsset.Body.Len(), recRawAsset.Body.Len())
	}

	// Embedded favicon asset should be served with standard cache header.
	recIcon := httptest.NewRecorder()
	reqIcon := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	engine.ServeHTTP(recIcon, reqIcon)
	if recIcon.Code != http.StatusOK {
		t.Fatalf("favicon status = %d, want 200", recIcon.Code)
	}
	if recIcon.Header().Get("Cache-Control") == "" {
		t.Fatalf("expected Cache-Control header on static asset")
	}
}
