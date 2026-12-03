package remotetranscode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSourceHandlerAuthScopeRangeAndMutation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	registry := NewSourceRegistry()
	registry.now = func() time.Time { return now }

	auth := NewAuthenticator(map[string][]byte{
		"gpu1": []byte(testWorkerKeyA),
		"gpu2": []byte(testWorkerKeyB),
	})
	auth.now = func() time.Time { return now }

	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "clip.mp4")
	content := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16 KiB
	if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sourcePath)
	if err != nil {
		t.Fatal(err)
	}

	sourceID := strings.Repeat("s", 43)
	if err := registry.Register(sourceID, "gpu1", strings.Repeat("j", 43), sourcePath, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(SourceHandler(registry, auth))
	defer srv.Close()

	doSigned := func(method, path, worker string, key []byte, headers map[string]string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		nonce := ""
		if worker != "" {
			nonce, err = SignRequest(req, worker, key, DirWorkerToServer, nil, now)
			if err != nil {
				t.Fatal(err)
			}
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp, nonce
	}

	// Non-source path returns 404.
	resp, _ := doSigned(http.MethodGet, "/other", "", nil, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-source path status = %d, want 404", resp.StatusCode)
	}

	// Unsigned request returns 401.
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+sourceID, "", nil, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned status = %d, want 401", resp.StatusCode)
	}

	// Another worker's valid signature returns 404.
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+sourceID, "gpu2", []byte(testWorkerKeyB), nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other worker status = %d, want 404", resp.StatusCode)
	}

	// Unknown source ID returns 404.
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+strings.Repeat("x", 43), "gpu1", []byte(testWorkerKeyA), nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown source status = %d, want 404", resp.StatusCode)
	}

	// HEAD returns 200 with headers, proof and empty body.
	resp, nonce := doSigned(http.MethodHead, "/v1/source/"+sourceID, "gpu1", []byte(testWorkerKeyA), nil)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD status=%d bodyLen=%d", resp.StatusCode, len(body))
	}
	if !VerifyProof(resp.Header.Get(ProofHeader), []byte(testWorkerKeyA), ProofServerResponse, nonce) {
		t.Fatal("HEAD missing or invalid Velvet-Proof")
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
	}

	// Range request returns 206 with exact bytes.
	resp, nonce = doSigned(http.MethodGet, "/v1/source/"+sourceID, "gpu1", []byte(testWorkerKeyA),
		map[string]string{"Range": "bytes=100-199"})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, content[100:200]) {
		t.Fatalf("Range status=%d len=%d", resp.StatusCode, len(body))
	}
	if !VerifyProof(resp.Header.Get(ProofHeader), []byte(testWorkerKeyA), ProofServerResponse, nonce) {
		t.Fatal("Range missing or invalid Velvet-Proof")
	}

	// If-Range matching modTime returns 206; mismatched returns 200 full content.
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+sourceID, "gpu1", []byte(testWorkerKeyA),
		map[string]string{"Range": "bytes=0-15", "If-Range": info.ModTime().UTC().Format(http.TimeFormat)})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, content[:16]) {
		t.Fatalf("matching If-Range status=%d len=%d", resp.StatusCode, len(body))
	}
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+sourceID, "gpu1", []byte(testWorkerKeyA),
		map[string]string{"Range": "bytes=0-15", "If-Range": info.ModTime().Add(-time.Hour).UTC().Format(http.TimeFormat)})
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("mismatched If-Range status=%d len=%d", resp.StatusCode, len(body))
	}

	// Source changed after registration returns 404.
	if err := os.WriteFile(sourcePath, append(content, '!'), 0o600); err != nil {
		t.Fatal(err)
	}
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+sourceID, "gpu1", []byte(testWorkerKeyA), nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("changed source status = %d, want 404", resp.StatusCode)
	}

	// Expired registration returns 404.
	expID := strings.Repeat("e", 43)
	if err := registry.Register(expID, "gpu1", strings.Repeat("j", 43), sourcePath, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+expID, "gpu1", []byte(testWorkerKeyA), nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired source status = %d, want 404", resp.StatusCode)
	}

	// Revoked registration returns 404.
	revID := strings.Repeat("r", 43)
	if err := registry.Register(revID, "gpu1", strings.Repeat("j", 43), sourcePath, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	registry.Revoke(revID)
	resp, _ = doSigned(http.MethodGet, "/v1/source/"+revID, "gpu1", []byte(testWorkerKeyA), nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked source status = %d, want 404", resp.StatusCode)
	}
}
