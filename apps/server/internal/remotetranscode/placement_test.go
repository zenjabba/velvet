package remotetranscode

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPlaceFileValidAndForbiddenNames(t *testing.T) {
	dir := t.TempDir()
	allowed := regexp.MustCompile(`^(media\.m3u8|init\.mp4|segment-[0-9]{6,}\.m4s)$`)

	// Allowed names succeed.
	for _, name := range []string{"init.mp4", "segment-000000.m4s", "media.m3u8"} {
		payload := []byte("content-" + name)
		if strings.HasSuffix(name, ".m3u8") {
			payload = []byte(testFFmpegPlaylist) // playlists are checked as playlists (playlist_test.go)
		}
		if err := placeFile(context.Background(), dir, name, allowed, int64(len(payload)), bytes.NewReader(payload), nil); err != nil {
			t.Fatalf("placeFile(%q) failed: %v", name, err)
		}
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("placed file %q = %q (%v), want %q", name, got, err, payload)
		}
	}

	// Valid filename outside Outputs regex is refused.
	if err := placeFile(context.Background(), dir, "other.mp4", allowed, 3, bytes.NewReader([]byte("abc")), nil); err == nil {
		t.Fatal("name outside Outputs regex was accepted")
	}

	// Forbidden names are always refused even with nil Outputs.
	forbidden := []string{
		"../x",
		"a/b",
		".",
		"..",
		"",
		strings.Repeat("a", 256),
		"bad\x00name",
		"/etc/passwd",
		"x.tmp",
		"init.mp4.tmp",
		"a..b",
		`a\b`,
	}
	for _, name := range forbidden {
		if err := placeFile(context.Background(), dir, name, nil, 1, bytes.NewReader([]byte("x")), nil); err == nil {
			t.Errorf("forbidden name %q was accepted", name)
		}
	}

	// Size cap is enforced.
	if err := placeFile(context.Background(), dir, "init.mp4", allowed, MaxFileFrameBytes+1, bytes.NewReader(nil), nil); err == nil {
		t.Fatal("file exceeding 512 MiB cap was accepted")
	}
}

func TestPlaceFileIsAtomic(t *testing.T) {
	dir := t.TempDir()
	payload := bytes.Repeat([]byte("A"), 256<<10)
	pipeReader, pipeWriter := io.Pipe()

	var partialSeen bool
	var mu sync.Mutex
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		finalPath := filepath.Join(dir, "segment-000001.m4s")
		for {
			select {
			case <-stopPoll:
				return
			default:
				data, err := os.ReadFile(finalPath)
				if err == nil && len(data) != len(payload) {
					mu.Lock()
					partialSeen = true
					mu.Unlock()
				}
			}
		}
	}()

	go func() {
		for offset := 0; offset < len(payload); offset += 4096 {
			end := min(offset+4096, len(payload))
			_, _ = pipeWriter.Write(payload[offset:end])
			time.Sleep(time.Millisecond)
		}
		_ = pipeWriter.Close()
	}()

	err := placeFile(context.Background(), dir, "segment-000001.m4s", nil, int64(len(payload)), pipeReader, nil)
	close(stopPoll)
	<-pollDone
	if err != nil {
		t.Fatalf("placeFile failed: %v", err)
	}
	mu.Lock()
	sawPartial := partialSeen
	mu.Unlock()
	if sawPartial {
		t.Fatal("polling reader observed a partial final file")
	}
}

func TestPlaceFileCancellationLeavesNoTempOrFinal(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	pipeReader, pipeWriter := io.Pipe()

	go func() {
		_, _ = pipeWriter.Write([]byte("partial-data"))
		time.Sleep(20 * time.Millisecond)
		cancel()
		_ = pipeWriter.Close()
	}()

	err := placeFile(ctx, dir, "segment-000002.m4s", nil, 1024, pipeReader, nil)
	if err == nil {
		t.Fatal("cancelled transfer unexpectedly succeeded")
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("cancelled transfer left files behind: %v", entries)
	}
}
