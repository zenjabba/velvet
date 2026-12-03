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

// TestWindowedRelayRefusesAllButOneBoundedRange checks the relay never
// reads a whole file, an open-ended range or several ranges for a
// generation job, nor honours If-Range on a window another request opened.
func TestWindowedRelayRefusesAllButOneBoundedRange(t *testing.T) {
	job := newWindowedJob(t, 100_000)
	for _, headers := range []map[string]string{
		{},
		{"Range": "bytes=0-"},
		{"Range": "bytes=-500"},
		{"Range": "bytes=0-99,200-299"},
		{"Range": "bytes=0-65535", "If-Range": `"v1"`},
	} {
		request, _ := http.NewRequest(http.MethodGet, job.relay.JobURL(job.jobID), nil)
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusRequestedRangeNotSatisfiable || len(body) != 0 {
			t.Fatalf("%v: status %d, %d bytes; want 416 and nothing", headers, response.StatusCode, len(body))
		}
	}
	if usage := job.reads(); usage.Requests != 0 || usage.Bytes != 0 {
		t.Fatalf("refused requests read the source: %+v", usage)
	}
}

// TestWindowedRelayAnswersALongRangeInPart checks a range longer than a
// window is answered up to one window, which FFmpeg continues from.
func TestWindowedRelayAnswersALongRangeInPart(t *testing.T) {
	size := relayMaxWindow + relayMaxWindow/2
	job := newWindowedJob(t, size)
	status, contentRange, body := job.get(t, 0, int64(size-1))
	if status != http.StatusPartialContent || contentRange != "bytes 0-4194303/6291456" ||
		!bytes.Equal(body, job.content[:relayMaxWindow]) {
		t.Fatalf("long range: status %d, Content-Range %q, %d bytes", status, contentRange, len(body))
	}
	status, contentRange, body = job.get(t, relayMaxWindow, int64(size-1))
	if status != http.StatusPartialContent || !bytes.Equal(body, job.content[relayMaxWindow:]) {
		t.Fatalf("its rest: status %d, Content-Range %q, %d bytes", status, contentRange, len(body))
	}
	if usage := job.reads(); usage.Bytes != int64(size) {
		t.Fatalf("the source read %d bytes for a %d-byte file", usage.Bytes, size)
	}
}

// TestReadStreamsStayWithinTheirLimit checks streams opened while all were
// busy are trimmed back to relayMaxStreams as they are released.
func TestReadStreamsStayWithinTheirLimit(t *testing.T) {
	streams := newReadStreams()
	defer streams.closeAll()
	var opened []*readStream
	for index := range relayMaxStreams + 2 {
		stream := &readStream{body: io.NopCloser(strings.NewReader("")), next: int64(index) * 1000}
		if !streams.add(stream) {
			t.Fatal("add refused a stream while the job runs")
		}
		opened = append(opened, stream)
	}
	if got := streams.count(); got != relayMaxStreams+2 {
		t.Fatalf("%d streams while all are busy, want %d", got, relayMaxStreams+2)
	}
	now := time.Now()
	for index, stream := range opened {
		streams.release(stream, now.Add(time.Duration(index)*time.Second))
	}
	if got := streams.count(); got != relayMaxStreams {
		t.Fatalf("%d streams after release, want %d", got, relayMaxStreams)
	}
	// The least recently used went: the first two released.
	if streams.take(0) != nil || streams.take(1000) != nil || streams.take(2000) == nil {
		t.Fatal("trimming kept the wrong streams")
	}
}

// TestBoundedSourceGrantServesOnlyBoundedRanges checks the source server
// itself holds a generation grant to one bounded range per GET.
func TestBoundedSourceGrantServesOnlyBoundedRanges(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef"), 1024)
	sourcePath := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	registry := NewSourceRegistry()
	sourceID := strings.Repeat("s", 43)
	if err := registry.RegisterBounded(sourceID, "gpu1", strings.Repeat("j", 43), sourcePath,
		time.Now().Add(time.Hour), 4096); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterBounded(strings.Repeat("t", 43), "gpu1", strings.Repeat("j", 43), sourcePath,
		time.Now().Add(time.Hour), 0); err == nil {
		t.Fatal("a bounded grant without a bound was accepted")
	}
	server := httptest.NewServer(SourceHandler(registry,
		NewAuthenticator(map[string][]byte{"gpu1": []byte(testWorkerKeyA)})))
	defer server.Close()
	fetch := func(method string, headers map[string]string) (int, int) {
		t.Helper()
		request, _ := http.NewRequest(method, server.URL+"/v1/source/"+sourceID, nil)
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		if _, err := SignRequest(request, "gpu1", []byte(testWorkerKeyA), DirWorkerToServer, nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, len(body)
	}
	for _, headers := range []map[string]string{
		{},
		{"Range": "bytes=0-"},
		{"Range": "bytes=0-4096"},
		{"Range": "bytes=0-99,200-299"},
		{"Range": "bytes=0-4095", "If-Range": `"v1"`},
	} {
		if status, size := fetch(http.MethodGet, headers); status != http.StatusRequestedRangeNotSatisfiable || size != 0 {
			t.Fatalf("%v: status %d, %d bytes; want 416", headers, status, size)
		}
	}
	if status, size := fetch(http.MethodGet, map[string]string{"Range": "bytes=0-4095"}); status !=
		http.StatusPartialContent || size != 4096 {
		t.Fatalf("a bounded range: status %d, %d bytes", status, size)
	}
	if status, _ := fetch(http.MethodHead, nil); status != http.StatusOK {
		t.Fatalf("HEAD: status %d", status)
	}
	if usage := registry.RevokeUsage(sourceID); usage.Requests != 1 || usage.Bytes != 4096 {
		t.Fatalf("usage = %+v, want the one bounded read", usage)
	}
}
