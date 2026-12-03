package remotetranscode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerProberWithoutGPUDevicesBecomesReady(t *testing.T) {
	scratch := t.TempDir()
	ffmpeg := os.Getenv("VELVET_FFMPEG_PATH")
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	ffprobe := os.Getenv("VELVET_FFPROBE_PATH")
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}

	prober, err := NewWorkerProber(ffmpeg, ffprobe, scratch, nil)
	if err != nil {
		t.Fatalf("NewWorkerProber: %v", err)
	}
	defer func() {
		if err := prober.Close(); err != nil {
			t.Errorf("prober.Close: %v", err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	prober.Warm(ctx)

	if !prober.Ready() {
		t.Fatal("worker prober did not become ready")
	}
	// On a container without /dev/dri or /dev/nvidia*, no devices are reported.
	if _, err := os.Stat("/dev/dri"); os.IsNotExist(err) {
		if _, nvErr := os.Stat("/dev/nvidia0"); os.IsNotExist(nvErr) {
			if devices := prober.Devices(ctx); len(devices) != 0 {
				t.Fatalf("expected no devices without /dev/dri, got %+v", devices)
			}
		}
	}
}

func TestPrepareScratchDirSweepsStaleJobsAndRefusesRoot(t *testing.T) {
	if _, _, err := prepareScratchDir(""); err == nil {
		t.Fatal("empty scratch dir was accepted")
	}
	if _, _, err := prepareScratchDir("/"); err == nil {
		t.Fatal("root scratch dir was accepted")
	}

	scratch := t.TempDir()
	staleJob := filepath.Join(scratch, "jobs", "stale-job-1")
	if err := os.MkdirAll(staleJob, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleJob, "segment-000000.m4s"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	jobsDir, swept, err := prepareScratchDir(scratch)
	if err != nil {
		t.Fatalf("prepareScratchDir: %v", err)
	}
	if swept != 1 {
		t.Fatalf("swept = %d, want 1", swept)
	}
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("stale entries remain in jobsDir: %v", entries)
	}
}
