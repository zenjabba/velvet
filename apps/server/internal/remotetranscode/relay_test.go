package remotetranscode

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRelayRangePassThroughAndInactiveJob(t *testing.T) {
	registry := NewSourceRegistry()
	auth := NewAuthenticator(map[string][]byte{"gpu1": []byte(testWorkerKeyA)})

	content := bytes.Repeat([]byte("velvet-relay-data-"), 2048)
	sourcePath := filepath.Join(t.TempDir(), "media.mp4")
	if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	jobID := strings.Repeat("j", 32)
	sourceID := strings.Repeat("s", 43)
	if err := registry.Register(sourceID, "gpu1", jobID, sourcePath, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(SourceHandler(registry, auth))
	defer upstream.Close()

	relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	// Unregistered job gets 404.
	resp, err := http.Get(relay.JobURL(jobID))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("inactive job status = %d, want 404", resp.StatusCode)
	}

	relay.Register(jobID, sourceID)

	// Range request returns exact bytes.
	req, _ := http.NewRequest(http.MethodGet, relay.JobURL(jobID), nil)
	req.Header.Set("Range", "bytes=123-1022")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, content[123:1023]) {
		t.Fatalf("range relay status=%d len=%d err=%v", resp.StatusCode, len(got), err)
	}
}

func TestRelayResumesInterruptedUpstream(t *testing.T) {
	auth := NewAuthenticator(map[string][]byte{"gpu1": []byte(testWorkerKeyA)})
	content := bytes.Repeat([]byte("0123456789ABCDEF"), 4096) // 64 KiB
	dropAt := 20000
	var requests atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, nonce, ok := auth.VerifyRequest(r, DirWorkerToServer, nil)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		proof := ComputeProof([]byte(testWorkerKeyA), ProofServerResponse, nonce)
		n := requests.Add(1)
		if n == 1 {
			// Send valid headers and first dropAt bytes, then drop the TCP connection.
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("response writer is not hijackable")
				return
			}
			conn, buf, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\n%s: %s\r\n\r\n",
				len(content), ProofHeader, proof)
			_, _ = buf.Write(content[:dropAt])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		// Resume request must ask for the remaining range.
		wantRange := fmt.Sprintf("bytes=%d-%d", dropAt, len(content)-1)
		if r.Header.Get("Range") != wantRange {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set(ProofHeader, proof)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", dropAt, len(content)-1, len(content)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)-dropAt))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[dropAt:])
	}))
	defer upstream.Close()

	relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	relay.retryDelay = 5 * time.Millisecond

	jobID := strings.Repeat("j", 32)
	relay.Register(jobID, strings.Repeat("s", 43))

	resp, err := http.Get(relay.JobURL(jobID))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read resumed body failed: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("resumed bytes mismatch: got %d bytes, want %d", len(got), len(content))
	}
	if requests.Load() != 2 {
		t.Fatalf("upstream requests = %d, want 2", requests.Load())
	}
}

func TestRelayAbortsDownstreamWhenResumesFail(t *testing.T) {
	auth := NewAuthenticator(map[string][]byte{"gpu1": []byte(testWorkerKeyA)})
	content := bytes.Repeat([]byte("X"), 32768)
	var requests atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, nonce, ok := auth.VerifyRequest(r, DirWorkerToServer, nil)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		proof := ComputeProof([]byte(testWorkerKeyA), ProofServerResponse, nonce)
		if requests.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, buf, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\n%s: %s\r\n\r\n",
				len(content), ProofHeader, proof)
			_, _ = buf.Write(content[:4096])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set(ProofHeader, proof)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	relay.retryDelay = 5 * time.Millisecond

	jobID := strings.Repeat("j", 32)
	relay.Register(jobID, strings.Repeat("s", 43))

	resp, err := http.Get(relay.JobURL(jobID))
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatalf("expected downstream read error on aborted stream, got clean EOF with %d bytes", len(got))
	}
	if requests.Load() != 4 { // 1 initial + 3 retries
		t.Fatalf("upstream requests = %d, want 4 (1 initial + 3 retries)", requests.Load())
	}
}

// A long stream may drop more than once. Drops further apart than the resume
// window each get a fresh budget: only a burst of failures aborts the stream.
func TestRelayResumeBudgetRenewsAfterWindow(t *testing.T) {
	auth := NewAuthenticator(map[string][]byte{"gpu1": []byte(testWorkerKeyA)})
	content := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	drops := []int{10000, 30000}                              // offsets where upstream responses drop
	var requests atomic.Int32
	var clock atomic.Int64
	start := time.Now()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, nonce, ok := auth.VerifyRequest(r, DirWorkerToServer, nil)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		proof := ComputeProof([]byte(testWorkerKeyA), ProofServerResponse, nonce)
		n := int(requests.Add(1))
		// Each upstream response happens a minute after the previous one.
		clock.Add(int64(time.Minute))
		from := 0
		if n > 1 {
			from = drops[n-2]
		}
		if n <= len(drops) {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("response writer is not hijackable")
				return
			}
			conn, buf, err := hijacker.Hijack()
			if err != nil {
				return
			}
			if n == 1 {
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\n%s: %s\r\n\r\n",
					len(content), ProofHeader, proof)
			} else {
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes %d-%d/%d\r\nContent-Length: %d\r\n%s: %s\r\n\r\n",
					from, len(content)-1, len(content), len(content)-from, ProofHeader, proof)
			}
			_, _ = buf.Write(content[from:drops[n-1]])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set(ProofHeader, proof)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(content)-1, len(content)))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)-from))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[from:])
	}))
	defer upstream.Close()

	relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	relay.retryDelay = 5 * time.Millisecond
	relay.maxResumes = 1
	relay.resumeWindow = 30 * time.Second
	relay.now = func() time.Time { return start.Add(time.Duration(clock.Load())) }

	jobID := strings.Repeat("j", 32)
	relay.Register(jobID, strings.Repeat("s", 43))

	resp, err := http.Get(relay.JobURL(jobID))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read resumed body failed: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("resumed bytes mismatch: got %d bytes, want %d", len(got), len(content))
	}
	if requests.Load() != 3 {
		t.Fatalf("upstream requests = %d, want 3 (1 initial + 2 resumes in separate windows)", requests.Load())
	}
}

func TestRelayRefusesRedirectsAndBadProof(t *testing.T) {
	var redirectHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		_, _ = w.Write([]byte("redirected"))
	}))
	defer redirectTarget.Close()

	t.Run("redirect refused", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTarget.URL+"/secret", http.StatusFound)
		}))
		defer upstream.Close()

		relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Close()
		jobID := strings.Repeat("j", 32)
		relay.Register(jobID, strings.Repeat("s", 43))

		resp, err := http.Get(relay.JobURL(jobID))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("redirect status = %d, want 502", resp.StatusCode)
		}
		if redirectHits.Load() != 0 {
			t.Fatalf("redirect target received %d hits, want 0", redirectHits.Load())
		}
	})

	t.Run("bad server proof refused", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(ProofHeader, ComputeProof([]byte(testWorkerKeyB), ProofServerResponse, "wrong"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("spoofed"))
		}))
		defer upstream.Close()

		relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Close()
		jobID := strings.Repeat("j", 32)
		relay.Register(jobID, strings.Repeat("s", 43))

		resp, err := http.Get(relay.JobURL(jobID))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("bad proof status = %d, want 502", resp.StatusCode)
		}
	})
}
