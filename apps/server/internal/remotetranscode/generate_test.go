package remotetranscode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/buildinfo"
	"github.com/Velvet-Project/velvet-server/internal/coverpick"
	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/mediaruntime"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

// generationClip is a 30 s 640x360 H.264 and AAC MP4 with its index first and
// a keyframe every 10 s (x264's default), so a seek decodes up to 10 s.
func generationClip(t *testing.T, ffmpeg string) string {
	t.Helper()
	clip := filepath.Join(t.TempDir(), "source.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	output, err := mediaexec.FFmpeg(ctx, ffmpeg, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "30", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "250",
		"-c:a", "aac", "-b:a", "96k", "-movflags", "+faststart", "-y", clip).CombinedOutput()
	if err != nil {
		t.Fatalf("generate clip: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	return clip
}

// reportingTool wraps tool so that, while VELVET_TEST_REPORTS names a
// directory, each run writes an FFmpeg report there named by its process ID.
// (FFREPORT's own name template has no process ID: runs started in the same
// second would share one report.)
func reportingTool(t *testing.T, tool string) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), filepath.Base(tool))
	script := "#!/bin/sh\nif [ -n \"$VELVET_TEST_REPORTS\" ]; then\n" +
		"\tFFREPORT=\"file=$VELVET_TEST_REPORTS/$$.log:level=40\"\n\texport FFREPORT\nfi\n" +
		"exec '" + tool + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

var readStatistics = regexp.MustCompile(`Statistics: ([0-9]+) bytes read, ([0-9]+) seeks`)

// ffmpegSourceReads sums what the FFmpeg and FFprobe runs that FFREPORT
// logged in dir read through inputs naming source: the bytes and the seeks.
func ffmpegSourceReads(t *testing.T, dir, source string) (bytesRead, seeks, runs int64) {
	t.Helper()
	reports, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, report := range reports {
		content, err := os.ReadFile(report)
		if err != nil {
			t.Fatal(err)
		}
		// The report's first lines hold the command line; only runs that
		// opened the source count (not the sprite tiling or preview join,
		// which read the job's own frames, nor the output's validation).
		scanner := bufio.NewScanner(bytes.NewReader(content))
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		commandLine := ""
		for line := 0; scanner.Scan() && line < 8; line++ {
			if strings.Contains(scanner.Text(), source) {
				commandLine = scanner.Text()
			}
		}
		if commandLine == "" {
			continue
		}
		runs++
		for _, match := range readStatistics.FindAllSubmatch(content, -1) {
			read, _ := strconv.ParseInt(string(match[1]), 10, 64)
			seekCount, _ := strconv.ParseInt(string(match[2]), 10, 64)
			bytesRead, seeks = bytesRead+read, seeks+seekCount
		}
	}
	return bytesRead, seeks, runs
}

// TestRemoteGenerationEndToEnd makes a still, a scrubber sprite and a hover
// preview on a software worker through the real relay and source server,
// checks each output, and compares what the source server read for each job
// with what the same job reads locally.
func TestRemoteGenerationEndToEnd(t *testing.T) {
	ffmpeg := testMediaTool(t, "VELVET_FFMPEG_PATH", "ffmpeg")
	ffprobe := testMediaTool(t, "VELVET_FFPROBE_PATH", "ffprobe")
	clip := generationClip(t, ffmpeg)
	ffmpeg, ffprobe = reportingTool(t, ffmpeg), reportingTool(t, ffprobe)
	clipInfo, err := os.Stat(clip)
	if err != nil {
		t.Fatal(err)
	}
	pinned := buildinfo.PinnedMediaBinaries(runtime.GOARCH)
	identity := mediaruntime.Identify(context.Background(), ffmpeg, ffprobe, mediaruntime.Pinned{
		FFmpegSHA256: pinned.FFmpegSHA256, FFprobeSHA256: pinned.FFprobeSHA256, ParityVerified: pinned.ParityVerified})
	if identity.Error != "" {
		t.Fatalf("identify FFmpeg: %s", identity.Error)
	}

	key := []byte(testWorkerKeyA)
	registry := NewSourceRegistry()
	sourceServer, err := StartSourceServer("127.0.0.1:0", "", "", registry,
		NewAuthenticator(map[string][]byte{"gpu1": key}))
	if err != nil {
		t.Fatal(err)
	}
	defer sourceServer.Close()
	worker, err := NewWorker(context.Background(), remotetranscodeconfig.WorkerConfig{
		Name: "gpu1", Key: key, Addr: "127.0.0.1:0", ServerURL: "http://" + sourceServer.Addr(),
		ScratchDir: t.TempDir(), MaxJobs: 4, FFmpegPath: ffmpeg, FFprobePath: ffprobe, SoftwareThreads: 2,
		LogLevel: "info",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	readyCtx, cancelReady := context.WithTimeout(context.Background(), time.Minute)
	defer cancelReady()
	if err := worker.WaitReady(readyCtx); err != nil {
		t.Fatalf("worker WaitReady: %v", err)
	}
	workerServer := httptest.NewServer(worker.Handler())
	defer workerServer.Close()
	pool, err := NewPool(remotetranscodeconfig.ServerConfig{
		Workers:  []remotetranscodeconfig.WorkerEndpoint{{Name: "gpu1", URL: workerServer.URL, Key: key}},
		Software: true,
	}, registry, func() mediaruntime.Identity { return identity }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.PollOnce(context.Background())
	var reads SourceUsage
	pool.onGenerationReads = func(usage SourceUsage) { reads = usage }

	devices := pool.GenerationDevices("thumbnail")
	if len(devices) == 0 || !devices[len(devices)-1].Software() || devices[len(devices)-1].Worker != "gpu1" {
		t.Fatalf("GenerationDevices = %+v, want the worker's CPU last", devices)
	}
	software := devices[len(devices)-1]
	local := generatedassets.New(nil, generatedassets.Config{FFmpegPath: ffmpeg, FFprobePath: ffprobe,
		PersistentRoot: t.TempDir(), RuntimeRoot: t.TempDir()})

	jobs := []struct {
		name   string
		job    generatedassets.RemoteJob
		output string
		check  func(t *testing.T, path string)
	}{
		{"thumbnail", generatedassets.RemoteJob{AssetType: "thumbnail", Params: generatedassets.RemoteParams{
			Width: 320, Height: 180, TimestampMS: 12_000}}, "thumbnail.jpg", checkJPEG(320, 180)},
		// A scene cover picks the best of several stills: one FFmpeg run,
		// one seek and decode, for each candidate.
		{"cover", generatedassets.RemoteJob{AssetType: "thumbnail", Params: generatedassets.RemoteParams{
			Width: 320, Height: 180, PickFromMS: coverpick.CandidateTimestamps(30_000), PickDurationMS: 30_000}},
			"cover.jpg", checkJPEG(320, 180)},
		// Tiles on the keyframes: the single pass reads the file once, in
		// order.
		{"sprite in one pass", generatedassets.RemoteJob{AssetType: "sprite", Params: generatedassets.RemoteParams{
			Width: 160, Height: 90, IntervalMS: 10_000, Columns: 3, Rows: 1, DurationMS: 30_000,
			Container: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264"}}, "sprite.jpg", checkJPEG(480, 90)},
		// More tiles than keyframes: the single pass ends short, here as on
		// the server host, and each tile is grabbed with its own seek.
		{"sprite", generatedassets.RemoteJob{AssetType: "sprite", Params: generatedassets.RemoteParams{
			Width: 160, Height: 90, IntervalMS: 2_000, Columns: 5, Rows: 3, DurationMS: 30_000,
			Container: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264"}}, "sprite.jpg", checkJPEG(800, 270)},
		{"preview", generatedassets.RemoteJob{AssetType: "preview", Params: generatedassets.RemoteParams{
			Width: 320, Height: 180, DurationMS: 3_000, SegmentMS: 1_000, SegmentStarts: []int64{3_000, 12_000, 21_000}}},
			"preview.mp4", checkMP4},
	}
	for _, testCase := range jobs {
		t.Run(testCase.name, func(t *testing.T) {
			remoteReports, localReports := t.TempDir(), t.TempDir()
			t.Setenv("VELVET_TEST_REPORTS", remoteReports)
			output := filepath.Join(t.TempDir(), testCase.output)
			reads = SourceUsage{}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := pool.Generate(ctx, software, clip, output, testCase.job); err != nil {
				t.Fatalf("remote Generate: %v", err)
			}
			testCase.check(t, output)
			if entries, _ := os.ReadDir(filepath.Dir(output)); len(entries) != 1 {
				t.Fatalf("output directory holds %d entries, want only the output", len(entries))
			}
			remoteConsumed, remoteSeeks, remoteRuns := ffmpegSourceReads(t, remoteReports, "http://127.0.0.1:")

			t.Setenv("VELVET_TEST_REPORTS", localReports)
			localOutput := filepath.Join(t.TempDir(), testCase.output)
			if err := local.GenerateRemoteJob(mediaexec.WithThreadLimit(ctx, 2), "software", "", clip, localOutput, testCase.job); err != nil {
				t.Fatalf("local generation: %v", err)
			}
			localRead, localSeeks, localRuns := ffmpegSourceReads(t, localReports, clip)
			t.Logf("%s: source %d bytes; local: FFmpeg read %d bytes (%d runs, %d seeks); remote: source server "+
				"read %d bytes in %d requests, FFmpeg consumed %d bytes (%d runs, %d seeks)", testCase.name,
				clipInfo.Size(), localRead, localRuns, localSeeks, reads.Bytes, reads.Requests, remoteConsumed,
				remoteRuns, remoteSeeks)
			if reads.Bytes == 0 || localRead == 0 || remoteConsumed == 0 || remoteRuns != localRuns {
				t.Fatalf("reads not comparable: source %d, local %d in %d runs, remote FFmpeg %d in %d runs",
					reads.Bytes, localRead, localRuns, remoteConsumed, remoteRuns)
			}
			// The source server reads what the same job reads locally (a
			// cover or a sprite that grabs each tile reads the file more than
			// once, here as there), at most a sixteenth more (the relay's
			// read-ahead), and the rest of each run's last range.
			if limit := localRead + localRead/relayReadAheadShare + remoteRuns*64<<10; reads.Bytes > limit {
				t.Fatalf("source server read %d bytes; the same job reads %d locally (limit %d)", reads.Bytes,
					localRead, limit)
			}
		})
	}

	t.Run("the worker's last job slot stays free for playback", func(t *testing.T) {
		pool.mu.Lock()
		pool.byName["gpu1"].activeJobs = 3
		pool.mu.Unlock()
		defer func() {
			pool.mu.Lock()
			pool.byName["gpu1"].activeJobs = 0
			pool.mu.Unlock()
		}()
		if devices := pool.GenerationDevices("thumbnail"); len(devices) != 0 {
			t.Fatalf("GenerationDevices with one slot free = %+v, want none", devices)
		}
	})

	t.Run("a source the decoder rejects fails the job once read", func(t *testing.T) {
		broken := filepath.Join(t.TempDir(), "broken.mp4")
		if err := os.WriteFile(broken, bytes.Repeat([]byte("not media "), 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := pool.Generate(ctx, software, broken, filepath.Join(t.TempDir(), "thumbnail.jpg"), jobs[0].job)
		if err == nil {
			t.Fatal("a broken source made a thumbnail")
		}
		t.Logf("broken source: %v", err)
		// FFmpeg's own failure carries no class (this host's generator
		// reports it the same way), but the worker read the source, so Run
		// does not hand the job to another worker.
		if errors.Is(err, generatedassets.ErrRemoteUnread) {
			t.Fatalf("broken source: %v is marked unread", err)
		}
	})

	t.Run("the worker runs one generation job per device", func(t *testing.T) {
		worker.mu.Lock()
		worker.generating = map[string]bool{"software": true}
		worker.mu.Unlock()
		defer func() {
			worker.mu.Lock()
			worker.generating = nil
			worker.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := pool.Generate(ctx, software, clip, filepath.Join(t.TempDir(), "thumbnail.jpg"), jobs[0].job)
		if !errors.Is(err, errRemoteGenerationBusy) || !errors.Is(err, generatedassets.ErrRemoteUnread) {
			t.Fatalf("Generate on a busy device = %v, want busy and unread", err)
		}
	})
}

// TestGenerationScratchBudgetStopsTheJob checks a job whose folder outgrows
// its budget is stopped with errGenerationScratchBudget.
func TestGenerationScratchBudgetStopsTheJob(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "parts"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"generated.mp4", "parts/part-0.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 600), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if used := directoryBytes(dir); used != 1200 {
		t.Fatalf("directoryBytes = %d, want 1200", used)
	}
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	done := make(chan struct{})
	go func() {
		watchGenerationScratch(ctx, dir, 1000, stop)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher did not stop a job over its budget")
	}
	if cause := context.Cause(ctx); !errors.Is(cause, errGenerationScratchBudget) {
		t.Fatalf("cause = %v, want the scratch budget", cause)
	}
}

func checkJPEG(width, height int) func(t *testing.T, path string) {
	return func(t *testing.T, path string) {
		t.Helper()
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		config, err := jpeg.DecodeConfig(file)
		if err != nil {
			t.Fatalf("output is not a JPEG: %v", err)
		}
		if config.Width > width || config.Height > height || config.Width == 0 {
			t.Fatalf("JPEG is %dx%d, want within %dx%d", config.Width, config.Height, width, height)
		}
	}
}

func checkMP4(t *testing.T, path string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) < 1024 || !bytes.Contains(content[:64], []byte("ftyp")) {
		t.Fatalf("output is not an MP4 (%d bytes)", len(content))
	}
}

// fakeGenerationPool is a pool whose one worker, gpu1, is accepted and
// answers each signed generation request with frames.
func fakeGenerationPool(t *testing.T, key []byte, frames func(writer http.ResponseWriter)) *Pool {
	t.Helper()
	runtimeInfo := RuntimeInfo{Version: "n8.1.3", BuildConfiguration: "--enable-gpl", Packaged: true}
	identity := mediaruntime.Identity{State: mediaruntime.StateIdentified, Version: runtimeInfo.Version,
		BuildConfiguration: runtimeInfo.BuildConfiguration, Packaged: true}
	capabilities := &fakeCapsWorker{key: key, caps: CapabilitiesResponse{Protocol: ProtocolVersion, Worker: "gpu1",
		Version: "dev", Runtime: runtimeInfo, Ready: true, MaxJobs: 4, SoftwareThreads: 2, Devices: []DeviceCapability{}}}
	auth := NewAuthenticator(map[string][]byte{"gpu1": key})
	mux := http.NewServeMux()
	mux.Handle("/v1/capabilities", capabilities.handler("gpu1"))
	mux.HandleFunc("/v1/generate", func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(io.LimitReader(request.Body, MaxJobRequestBytes))
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		_, nonce, ok := auth.VerifyRequest(request, DirServerToWorker, body)
		if !ok {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		writer.Header().Set(ProofHeader, ComputeProof(key, ProofWorkerResponse, nonce))
		writer.WriteHeader(http.StatusOK)
		frames(writer)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	pool, err := NewPool(remotetranscodeconfig.ServerConfig{
		Workers:  []remotetranscodeconfig.WorkerEndpoint{{Name: "gpu1", URL: server.URL, Key: key}},
		Software: true,
	}, NewSourceRegistry(), func() mediaruntime.Identity { return identity }, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	pool.PollOnce(context.Background())
	if devices := pool.GenerationDevices("thumbnail"); len(devices) != 1 {
		t.Fatalf("GenerationDevices = %+v, want gpu1's CPU", devices)
	}
	return pool
}

// writeFileFrameHeader writes a file frame's header announcing size bytes,
// and no body.
func writeFileFrameHeader(writer io.Writer, name string, size int64) {
	header := make([]byte, 7, 7+len(name))
	header[0] = FrameFile
	binary.BigEndian.PutUint32(header[1:5], uint32(2+len(name))+uint32(size))
	binary.BigEndian.PutUint16(header[5:7], uint16(len(name)))
	_, _ = writer.Write(append(header, name...))
}

// TestRemoteGenerationPlacesOnlyTheJobsOutput checks what the server accepts
// from a worker: only the job's one output name, within its bound, and a
// failure's class.
func TestRemoteGenerationPlacesOnlyTheJobsOutput(t *testing.T) {
	key := []byte(testWorkerKeyA)
	source := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(source, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	job := generatedassets.RemoteJob{AssetType: "thumbnail", Params: generatedassets.RemoteParams{Width: 320, Height: 180}}
	device := generatedassets.RemoteDevice{Worker: "gpu1", Backend: "software"}
	jpegBytes := []byte("\xff\xd8\xff\xe0 not really a jpeg")
	// pool is the case's pool; markRead counts a source request on its
	// grant, as a worker's first read does.
	var pool *Pool
	markRead := func() {
		pool.sources.mu.Lock()
		defer pool.sources.mu.Unlock()
		for _, entry := range pool.sources.entries {
			entry.usage.requests.Add(1)
		}
	}
	cases := []struct {
		name   string
		frames func(writer http.ResponseWriter)
		check  func(t *testing.T, err error, output string)
	}{
		{"the job's output is placed", func(writer http.ResponseWriter) {
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{})
		}, func(t *testing.T, err error, output string) {
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if content, _ := os.ReadFile(output); !bytes.Equal(content, jpegBytes) {
				t.Fatalf("output = %q", content)
			}
			if entries, _ := os.ReadDir(filepath.Dir(output)); len(entries) != 1 {
				t.Fatalf("%d entries beside the output, want the output alone", len(entries))
			}
		}},
		{"a heartbeat after the exit is the stream closing", func(writer http.ResponseWriter) {
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{})
			_ = WriteFrame(writer, FrameHeartbeat, nil)
		}, func(t *testing.T, err error, output string) {
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
		}},
		{"a failed exit places nothing", func(writer http.ResponseWriter) {
			markRead()
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{ExitCode: 1, Error: "validation failed",
				Class: generatedassets.RemoteFailureInvalid})
		}, func(t *testing.T, err error, output string) {
			if err == nil || errors.Is(err, generatedassets.ErrRemoteUnread) {
				t.Fatalf("Generate = %v, want a failure after reading", err)
			}
			assertNoFiles(t, filepath.Dir(output))
		}},
		{"frames after the exit are refused", func(writer http.ResponseWriter) {
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{})
			_ = WriteFrame(writer, FrameStdout, []byte("more"))
		}, func(t *testing.T, err error, output string) {
			if !errors.Is(err, errPlacementRejected) {
				t.Fatalf("Generate = %v, want a rejected stream", err)
			}
			assertNoFiles(t, filepath.Dir(output))
		}},
		{"a stream cut inside a frame after the exit is refused", func(writer http.ResponseWriter) {
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{})
			_, _ = writer.Write([]byte{FrameHeartbeat, 0})
		}, func(t *testing.T, err error, output string) {
			if !errors.Is(err, errPlacementRejected) {
				t.Fatalf("Generate = %v, want a rejected stream", err)
			}
			assertNoFiles(t, filepath.Dir(output))
		}},
		{"another name is refused", func(writer http.ResponseWriter) {
			_ = WriteFileFrame(writer, "other.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{})
		}, func(t *testing.T, err error, output string) {
			if !errors.Is(err, errPlacementRejected) {
				t.Fatalf("Generate = %v, want a rejected placement", err)
			}
			assertNoFiles(t, filepath.Dir(output))
		}},
		{"a second file is refused", func(writer http.ResponseWriter) {
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteFileFrame(writer, "generated.jpg", int64(len(jpegBytes)), bytes.NewReader(jpegBytes))
			_ = WriteExitFrame(writer, ExitPayload{})
		}, func(t *testing.T, err error, output string) {
			if !errors.Is(err, errPlacementRejected) {
				t.Fatalf("Generate = %v, want a rejected placement", err)
			}
		}},
		{"an output over its bound is refused unread", func(writer http.ResponseWriter) {
			writeFileFrameHeader(writer, "generated.jpg", MaxGeneratedImageBytes+1)
		}, func(t *testing.T, err error, output string) {
			if err == nil {
				t.Fatal("an oversized output was accepted")
			}
			assertNoFiles(t, filepath.Dir(output))
		}},
		{"no output is a failure", func(writer http.ResponseWriter) {
			_ = WriteExitFrame(writer, ExitPayload{})
		}, func(t *testing.T, err error, output string) {
			if err == nil || !strings.Contains(err.Error(), "no output") {
				t.Fatalf("Generate = %v, want no output", err)
			}
		}},
		{"a damaged source keeps its class", func(writer http.ResponseWriter) {
			markRead()
			_ = WriteExitFrame(writer, ExitPayload{ExitCode: 1, Error: "decode failed",
				Class: generatedassets.RemoteFailureDamaged})
		}, func(t *testing.T, err error, output string) {
			if generatedassets.RemoteFailureClass(err) != generatedassets.RemoteFailureDamaged ||
				errors.Is(err, generatedassets.ErrRemoteUnread) {
				t.Fatalf("Generate = %v, want a damaged source", err)
			}
		}},
		{"a damaged source the worker never read is not believed", func(writer http.ResponseWriter) {
			_ = WriteExitFrame(writer, ExitPayload{ExitCode: 1, Error: "decode failed",
				Class: generatedassets.RemoteFailureDamaged})
		}, func(t *testing.T, err error, output string) {
			if !errors.Is(err, generatedassets.ErrRemoteUnread) ||
				generatedassets.RemoteFailureClass(err) == generatedassets.RemoteFailureDamaged {
				t.Fatalf("Generate = %v, want an unread failure without the damaged class", err)
			}
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			pool = fakeGenerationPool(t, key, testCase.frames)
			output := filepath.Join(t.TempDir(), "thumbnail-1.jpg")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := pool.Generate(ctx, device, source, output, job)
			testCase.check(t, err, output)
			pool.sources.mu.Lock()
			grants := len(pool.sources.entries)
			pool.sources.mu.Unlock()
			if grants != 0 {
				t.Fatalf("%d grants outlived their job", grants)
			}
		})
	}
}

// TestRemoteGenerationRechecksTheWorkersSlots checks a job that finds the
// worker down to its last slot when it starts is refused before any read,
// so Run may try another device.
func TestRemoteGenerationRechecksTheWorkersSlots(t *testing.T) {
	sent := false
	pool := fakeGenerationPool(t, []byte(testWorkerKeyA), func(http.ResponseWriter) { sent = true })
	pool.mu.Lock()
	pool.byName["gpu1"].activeJobs = 3
	pool.mu.Unlock()
	source := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(source, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := pool.Generate(context.Background(), generatedassets.RemoteDevice{Worker: "gpu1", Backend: "software"},
		source, filepath.Join(t.TempDir(), "thumbnail-1.jpg"),
		generatedassets.RemoteJob{AssetType: "thumbnail", Params: generatedassets.RemoteParams{Width: 320, Height: 180}})
	if !errors.Is(err, errRemoteGenerationBusy) || !errors.Is(err, generatedassets.ErrRemoteUnread) || sent {
		t.Fatalf("Generate = %v (sent %v), want a busy worker, unread and unsent", err, sent)
	}
}

func assertNoFiles(t *testing.T, dir string) {
	t.Helper()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("%s holds %d entries after a refused output", dir, len(entries))
	}
}
