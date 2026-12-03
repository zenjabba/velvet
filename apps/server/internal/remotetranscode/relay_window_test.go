package remotetranscode

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// windowedJob serves content through a relay as a generation job's source.
type windowedJob struct {
	relay    *Relay
	registry *SourceRegistry
	jobID    string
	sourceID string
	content  []byte
}

func newWindowedJob(t *testing.T, size int) *windowedJob {
	t.Helper()
	content := make([]byte, size)
	random := rand.New(rand.NewPCG(1, 2))
	for index := range content {
		content[index] = byte(random.Uint32())
	}
	sourcePath := filepath.Join(t.TempDir(), "media.mp4")
	if err := os.WriteFile(sourcePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	job := &windowedJob{registry: NewSourceRegistry(), jobID: strings.Repeat("j", 32),
		sourceID: strings.Repeat("s", 43), content: content}
	// As the pool registers a generation job's source: bounded ranges only.
	if err := job.registry.RegisterBounded(job.sourceID, "gpu1", job.jobID, sourcePath, time.Now().Add(time.Hour),
		relayMaxWindow); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(SourceHandler(job.registry,
		NewAuthenticator(map[string][]byte{"gpu1": []byte(testWorkerKeyA)})))
	t.Cleanup(upstream.Close)
	relay, err := StartRelay("gpu1", []byte(testWorkerKeyA), upstream.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.Close() })
	relay.RegisterWindowed(job.jobID, job.sourceID)
	job.relay = relay
	return job
}

// get asks the relay for bytes start-end as FFmpeg does.
func (job *windowedJob) get(t *testing.T, start, end int64) (int, string, []byte) {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, job.relay.JobURL(job.jobID), nil)
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read bytes %d-%d: %v", start, end, err)
	}
	return response.StatusCode, response.Header.Get("Content-Range"), body
}

// reads ends the job's grant and returns what the source server read for it.
func (job *windowedJob) reads() SourceUsage {
	return job.registry.RevokeUsage(job.sourceID)
}

func TestWindowedRelayReadsTheSourceOnceInSequence(t *testing.T) {
	const size = 16<<20 + 12345
	job := newWindowedJob(t, size)
	var got []byte
	requests := 0
	for start := int64(0); start < size; start += 65536 {
		status, contentRange, body := job.get(t, start, start+65535)
		requests++
		end := min(start+65535, size-1)
		if status != http.StatusPartialContent || contentRange != fmt.Sprintf("bytes %d-%d/%d", start, end, size) {
			t.Fatalf("bytes %d-: status %d, Content-Range %q", start, status, contentRange)
		}
		got = append(got, body...)
	}
	if !bytes.Equal(got, job.content) {
		t.Fatal("the relay's bytes differ from the source's")
	}
	usage := job.reads()
	if usage.Bytes != size {
		t.Fatalf("source server read %d bytes for a sequential read of %d", usage.Bytes, size)
	}
	if usage.Requests >= int64(requests)/2 {
		t.Fatalf("source server answered %d requests for FFmpeg's %d: the relay did not read ahead",
			usage.Requests, requests)
	}
}

func TestWindowedRelayServesRangesThatSplitWindows(t *testing.T) {
	const size = 1 << 20
	job := newWindowedJob(t, size)
	// Odd range sizes leave every window's end inside a range.
	var got []byte
	for start, step := int64(0), int64(1000); start < size; start, step = start+step, step*3%70001+1 {
		status, _, body := job.get(t, start, start+step-1)
		if status != http.StatusPartialContent {
			t.Fatalf("bytes %d-%d: status %d", start, start+step-1, status)
		}
		got = append(got, body...)
	}
	if !bytes.Equal(got, job.content) {
		t.Fatal("the relay's bytes differ from the source's")
	}
	if usage := job.reads(); usage.Bytes != size {
		t.Fatalf("source server read %d bytes for a sequential read of %d", usage.Bytes, size)
	}
}

// sequentialReader reads job's ranges as FFmpeg does, 64 KiB at a time, and
// counts what it read.
func sequentialReader(t *testing.T, job *windowedJob, consumed *int64) func(start, length int64) {
	return func(start, length int64) {
		t.Helper()
		for offset := start; offset < start+length; offset += 65536 {
			end := min(offset+65535, start+length-1)
			status, _, body := job.get(t, offset, end)
			if status != http.StatusPartialContent || !bytes.Equal(body, job.content[offset:end+1]) {
				t.Fatalf("bytes %d-%d: status %d, %d bytes", offset, end, status, len(body))
			}
			*consumed += int64(len(body))
		}
	}
}

// TestWindowedRelayReadsShortStreamsExactly checks streams within their
// first relayReadAheadAfter read exactly what FFmpeg asked for, however it
// leaves them.
func TestWindowedRelayReadsShortStreamsExactly(t *testing.T) {
	const size = 8 << 20
	job := newWindowedJob(t, size)
	consumed := int64(0)
	read := sequentialReader(t, job, &consumed)
	read(0, 32768)       // the header
	read(3<<20, 900_000) // a seek, then a cut
	read(6<<20, 100_000) // another
	if usage := job.reads(); usage.Bytes != consumed {
		t.Fatalf("source server read %d bytes for FFmpeg's %d", usage.Bytes, consumed)
	}
}

// TestWindowedRelayReadsLittlePastALongStreamFFmpegLeaves checks a long
// stream FFmpeg leaves read at most a sixteenth more than FFmpeg read past
// its first relayReadAheadAfter.
func TestWindowedRelayReadsLittlePastALongStreamFFmpegLeaves(t *testing.T) {
	const size = 16 << 20
	job := newWindowedJob(t, size)
	consumed := int64(0)
	read := sequentialReader(t, job, &consumed)
	read(0, 6<<20+100_000) // a long read, then a seek
	read(14<<20, 65536)
	usage := job.reads()
	if limit := consumed + (consumed-relayReadAheadAfter)/relayReadAheadShare; usage.Bytes > limit {
		t.Fatalf("source server read %d bytes for FFmpeg's %d (limit %d)", usage.Bytes, consumed, limit)
	}
	t.Logf("FFmpeg read %d bytes; the source server read %d in %d requests", consumed, usage.Bytes, usage.Requests)
}

func TestWindowedRelayPastTheEndAndAfterTheJob(t *testing.T) {
	job := newWindowedJob(t, 100_000)
	if status, contentRange, body := job.get(t, 100_000, 165_535); status != http.StatusRequestedRangeNotSatisfiable ||
		contentRange != "bytes */100000" || len(body) != 0 {
		t.Fatalf("a range past the end: status %d, Content-Range %q, %d bytes", status, contentRange, len(body))
	}
	if status, _, body := job.get(t, 0, 65535); status != http.StatusPartialContent || len(body) != 65536 {
		t.Fatalf("first range: status %d, %d bytes", status, len(body))
	}
	// A range running past the end is answered up to the end.
	if status, contentRange, body := job.get(t, 65536, 131071); status != http.StatusPartialContent ||
		contentRange != "bytes 65536-99999/100000" || !bytes.Equal(body, job.content[65536:]) {
		t.Fatalf("last range: status %d, Content-Range %q, %d bytes", status, contentRange, len(body))
	}
	job.relay.Unregister(job.jobID)
	if status, _, _ := job.get(t, 0, 65535); status != http.StatusNotFound {
		t.Fatalf("after the job: status %d, want 404", status)
	}
}
