package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	minio "github.com/minio/minio-go/v7"
)

const maxNarInfoBytes = 1 << 20

var (
	cacheKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9._+/-]+$`)
	narKeyPattern   = regexp.MustCompile(`^nar/[a-z0-9]+[.]nar([.][a-z0-9]+)?$`)
)

type orphanKeyContext struct{}

func newCacheProxy(serverContext context.Context, gc *cacheGC, trustedKey *narInfoSigningKey) http.Handler {
	backend := &url.URL{Scheme: "http", Host: siloEndpoint}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(backend)
			// S3 signs the original host, path, and query.
			request.Out.Host = request.In.Host
			request.Out.URL.RawQuery = request.In.URL.RawQuery
			if isRootCacheRead(request.In) {
				request.Out.URL.Path = "/" + bucket + request.In.URL.Path
				request.Out.URL.RawPath = ""
			}
		},
	}
	if gc == nil && trustedKey == nil {
		return proxy
	}
	if gc != nil {
		proxy.ModifyResponse = func(response *http.Response) error {
			if response.StatusCode < 300 || response.StatusCode >= 500 {
				gc.invalidateOrphan(response.Request)
			}
			return nil
		}
		proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			// A lost upstream response cannot prove the write did not commit.
			gc.invalidateOrphan(r)
			log.Printf("cache proxy: %v", err)
			w.WriteHeader(http.StatusBadGateway)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			proxy.ServeHTTP(w, r)
			return
		}
		proxyCacheWrite(serverContext, gc, trustedKey, proxy, w, r)
	})
}

func isRootCacheRead(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	// Leave signed and presigned requests on their original S3 paths.
	if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || r.URL.EscapedPath() != r.URL.Path {
		return false
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	return validCacheKey(key) && (key == cacheInfoKey || isNarInfoKey(key) || strings.HasPrefix(key, "nar/"))
}

func validCacheKey(key string) bool {
	return key != "." && !strings.HasPrefix(key, "/") && path.Clean(key) == key && cacheKeyPattern.MatchString(key)
}

func isNarInfoKey(key string) bool {
	return !strings.Contains(key, "/") && strings.HasSuffix(key, ".narinfo")
}

func narInfoURL(body []byte) (string, error) {
	var nar string
	for line := range strings.SplitSeq(string(body), "\n") {
		value, ok := strings.CutPrefix(line, "URL: ")
		if !ok {
			continue
		}
		if nar != "" || !narKeyPattern.MatchString(value) {
			return "", errors.New("expected one URL pointing to a NAR object")
		}
		nar = value
	}
	if nar == "" {
		return "", errors.New("missing NAR URL")
	}
	return nar, nil
}

func proxyCacheWrite(serverContext context.Context, gc *cacheGC, trustedKey *narInfoSigningKey, proxy http.Handler, w http.ResponseWriter, r *http.Request) {
	key, inBucket := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !inBucket || !validCacheKey(key) || r.URL.EscapedPath() != r.URL.Path || key == cacheInfoKey {
		http.Error(w, "unsupported cache write", http.StatusBadRequest)
		return
	}
	// Presigning controls authentication, not which S3 operation is requested.
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-minio-") {
			http.Error(w, "Silo-specific writes are unsupported", http.StatusBadRequest)
			return
		}
	}
	for name := range query {
		switch strings.ToLower(name) {
		case "x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-expires", "x-amz-security-token", "x-amz-signature", "x-amz-signedheaders", "x-amz-content-sha256":
			delete(query, name)
		}
	}
	narInfo := strings.HasSuffix(key, ".narinfo")
	if (narInfo && !isNarInfoKey(key)) || !supportedWrite(r.Method, query, narInfo) {
		http.Error(w, "unsupported cache write", http.StatusMethodNotAllowed)
		return
	}
	var nar string
	if narInfo {
		body := readNarInfoUpload(r, w)
		if body == nil {
			return
		}
		nar, err = narInfoURL(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if trustedKey != nil && !trustedKey.verifies(key, body) {
			http.Error(w, "narinfo requires a valid signature from NICHE_TRUSTED_PUBLIC_KEY", http.StatusForbidden)
			return
		}
	}
	if gc == nil {
		proxy.ServeHTTP(w, r)
		return
	}
	if !narInfo && narKeyPattern.MatchString(key) {
		nar = key
	}
	gc.proxyWrite(serverContext, proxy, w, r, nar, narInfo)
}

func (gc *cacheGC) proxyWrite(serverContext context.Context, proxy http.Handler, w http.ResponseWriter, r *http.Request, nar string, narInfo bool) {
	if !gc.writes.TryRLock() {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "cache GC in progress; retry the upload", http.StatusServiceUnavailable)
		return
	}
	defer gc.writes.RUnlock()

	if narInfo {
		if _, err := gc.client.StatObject(r.Context(), bucket, nar, minio.StatObjectOptions{}); err != nil {
			if minio.ToErrorResponse(err).StatusCode == http.StatusNotFound {
				http.Error(w, "NAR is missing; retry the cache upload", http.StatusConflict)
			} else {
				http.Error(w, "cannot verify NAR; retry the cache upload", http.StatusServiceUnavailable)
			}
			return
		}
	}
	// A disconnected client must not release the lock while Silo can still commit its write.
	upstreamContext := serverContext
	if nar != "" {
		upstreamContext = context.WithValue(upstreamContext, orphanKeyContext{}, nar)
	}
	proxy.ServeHTTP(w, r.WithContext(upstreamContext))
}

func (gc *cacheGC) invalidateOrphan(request *http.Request) {
	if request != nil {
		if key, ok := request.Context().Value(orphanKeyContext{}).(string); ok {
			gc.orphans.Delete(key)
		}
	}
}

func supportedWrite(method string, query url.Values, narInfo bool) bool {
	if narInfo {
		return method == http.MethodPut && len(query) == 0
	}
	switch method {
	case http.MethodPut:
		return len(query) == 0 || len(query) == 2 && query.Get("uploadId") != "" && query.Get("partNumber") != ""
	case http.MethodPost:
		return len(query) == 1 && (query.Has("uploads") || query.Get("uploadId") != "")
	case http.MethodDelete:
		return len(query) == 1 && query.Get("uploadId") != ""
	default:
		return false
	}
}

func readNarInfoUpload(r *http.Request, w http.ResponseWriter) []byte {
	if r.Header.Get("X-Amz-Copy-Source") != "" || r.Header.Get("Content-Encoding") != "" ||
		strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		http.Error(w, "narinfo requires a plain S3 PutObject", http.StatusBadRequest)
		return nil
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(15 * time.Second))
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxNarInfoBytes+1))
	if err != nil || len(body) > maxNarInfoBytes {
		http.Error(w, "cannot read narinfo or narinfo exceeds 1 MiB", http.StatusBadRequest)
		return nil
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body
}
