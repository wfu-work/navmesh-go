package webs

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
)

var fileContentTypeMap = map[string]string{
	".js":       "application/javascript",
	".mjs":      "application/javascript",
	".css":      "text/css",
	".manifest": "text/cache-manifest",
	".png":      "image/png",
	".jpg":      "image/jpeg",
	".jpeg":     "image/jpeg",
	".svg":      "image/svg+xml",
	".ico":      "image/x-icon",
	".json":     "application/json",
	".html":     "text/html; charset=utf-8",
	".htm":      "text/html; charset=utf-8",
	".txt":      "text/plain; charset=utf-8",
	".wasm":     "application/wasm",
	".xml":      "application/xml",
}

var compressibleExtensions = map[string]bool{
	".js":   true,
	".mjs":  true,
	".css":  true,
	".html": true,
	".htm":  true,
	".svg":  true,
	".json": true,
	".txt":  true,
	".wasm": true,
	".xml":  true,
}

var hashedAssetPattern = regexp.MustCompile(`-[A-Za-z0-9]{8,}\.(?:js|mjs|css)$`)

type staticAsset struct {
	contentType  string
	cacheControl string
	etag         string
	raw          []byte
	gzipped      []byte
}

func InitStatic(engine *gin.Engine) error {
	return StaticFile(Static(), func(fileMap map[string][]byte) {
		indexHTML, ok := fileMap["navmesh-web/browser/index.html"]
		if !ok {
			panic("navmesh-web/browser/index.html 文件不存在")
		}
		indexAsset := buildStaticAsset("index.html", indexHTML)

		for fileKey, fileBytes := range fileMap {
			ginStaticFilePath := strings.TrimPrefix(fileKey, "navmesh-web/browser/")
			if ginStaticFilePath == "" {
				continue
			}
			asset := buildStaticAsset(ginStaticFilePath, fileBytes)
			engine.GET(ginStaticFilePath, serveAssetHandler(asset))
		}

		engine.NoRoute(serveAssetHandler(indexAsset))
	})
}

func StaticFile(zipFile []byte, callback func(fileMap map[string][]byte)) error {
	result := make(map[string][]byte)
	zipReader, err := zip.NewReader(bytes.NewReader(zipFile), int64(len(zipFile)))
	if err != nil {
		return fmt.Errorf("加载静态资源失败: %w", err)
	}

	for _, file := range zipReader.File {
		if file.FileInfo().IsDir() {
			continue
		}
		if strings.HasPrefix(file.Name, "__MACOSX/") || strings.HasSuffix(file.Name, "/.DS_Store") || file.Name == ".DS_Store" {
			continue
		}
		open, err := file.Open()
		if err != nil {
			return fmt.Errorf("打开文件 %s 失败: %w", file.Name, err)
		}

		data, err := io.ReadAll(open)
		_ = open.Close()
		if err != nil {
			return fmt.Errorf("读取文件 %s 失败: %w", file.Name, err)
		}

		result[file.Name] = data
	}

	callback(result)
	return nil
}

func buildStaticAsset(path string, raw []byte) staticAsset {
	sum := sha256.Sum256(raw)
	asset := staticAsset{
		contentType:  MatchFile(path),
		cacheControl: cacheControlForAsset(path),
		etag:         `"` + hex.EncodeToString(sum[:8]) + `"`,
		raw:          raw,
	}
	ext := strings.ToLower(filepath.Ext(path))
	if compressibleExtensions[ext] && len(raw) >= 256 {
		if gz, ok := compressGzip(raw); ok && len(gz) < len(raw) {
			asset.gzipped = gz
		}
	}
	return asset
}

func cacheControlForAsset(path string) string {
	base := strings.ToLower(filepath.Base(path))
	if base == "index.html" || strings.HasSuffix(base, ".html") || strings.HasSuffix(base, ".htm") {
		return "no-cache"
	}
	if hashedAssetPattern.MatchString(base) {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=86400"
}

func compressGzip(data []byte) ([]byte, bool) {
	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, false
	}
	if _, err := writer.Write(data); err != nil {
		_ = writer.Close()
		return nil, false
	}
	if err := writer.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func serveAssetHandler(asset staticAsset) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", asset.cacheControl)
		c.Header("ETag", asset.etag)
		c.Header("Vary", "Accept-Encoding")
		if etagMatches(c.GetHeader("If-None-Match"), asset.etag) {
			c.Status(http.StatusNotModified)
			return
		}
		if len(asset.gzipped) > 0 && acceptsGzip(c.GetHeader("Accept-Encoding")) {
			c.Header("Content-Encoding", "gzip")
			c.Data(http.StatusOK, asset.contentType, asset.gzipped)
			return
		}
		c.Data(http.StatusOK, asset.contentType, asset.raw)
	}
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		encoding := strings.TrimSpace(part)
		name, params, hasParams := strings.Cut(encoding, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		if !strings.Contains(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=0") ||
			strings.Contains(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=0.") {
			return true
		}
	}
	return false
}

func etagMatches(ifNoneMatch, etag string) bool {
	ifNoneMatch = strings.TrimSpace(ifNoneMatch)
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	if ifNoneMatch == "*" {
		return true
	}
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		cleaned := strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if cleaned == etag {
			return true
		}
	}
	return false
}

func MatchFile(fileName string) string {
	ext := strings.ToLower(filepath.Ext(fileName))
	if contentType, ok := fileContentTypeMap[ext]; ok {
		return contentType
	}
	return "application/octet-stream"
}
