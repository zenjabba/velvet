package remotetranscode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/buildinfo"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/mediaruntime"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

const (
	workerWatchInterval = 50 * time.Millisecond

	// jobRequestReadTimeout bounds reading a job request body, which happens
	// before the request is authenticated.
	jobRequestReadTimeout = 30 * time.Second
	// frameWriteTimeout bounds writing one frame to the server (a file frame is
	// at most MaxFileFrameBytes). A server that stops reading then frees the
	// job slot, its scratch files and FFmpeg instead of holding them forever.
	frameWriteTimeout = 2 * time.Minute
)

var workerHLSMapURI = regexp.MustCompile(`URI="([^"]+)"`)

// Worker serves GET /healthz, GET /v1/capabilities and POST /v1/jobs on a GPU
// host, reading media sources through its loopback Relay and streaming output
// files back as frames.
type Worker struct {
	cfg               remotetranscodeconfig.WorkerConfig
	version           string
	runtimeInfo       RuntimeInfo
	prober            *WorkerProber
	relay             *Relay
	auth              *Authenticator
	jobsDir           string
	heartbeatInterval time.Duration

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	mu           sync.Mutex
	shuttingDown bool
	active       map[string]context.CancelFunc
	// generating holds the device each running generation job decodes on
	// (its selector, or "software"), one job per device.
	generating map[string]bool
	jobsWG     sync.WaitGroup
}

// NewWorker initializes a transcode worker: sweeps stale scratch directories,
// identifies local FFmpeg, starts the loopback source relay, and launches
// background hardware graph probes.
func NewWorker(ctx context.Context, cfg remotetranscodeconfig.WorkerConfig) (*Worker, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	jobsDir, swept, err := prepareScratchDir(cfg.ScratchDir)
	if err != nil {
		return nil, err
	}
	slog.Info("prepared transcode worker scratch directory", "worker", cfg.Name, "swept_stale_jobs", swept)

	pinned := buildinfo.PinnedMediaBinaries(runtime.GOARCH)
	identified := mediaruntime.Identify(ctx, cfg.FFmpegPath, cfg.FFprobePath, mediaruntime.Pinned{
		FFmpegSHA256:   pinned.FFmpegSHA256,
		FFprobeSHA256:  pinned.FFprobeSHA256,
		ParityVerified: pinned.ParityVerified,
	})
	if identified.Error != "" {
		return nil, fmt.Errorf("identify worker FFmpeg: %s", identified.Error)
	}
	slog.Info(identified.Summary())

	prober, err := NewWorkerProber(cfg.FFmpegPath, cfg.FFprobePath, cfg.ScratchDir, cfg.HardwareDevices)
	if err != nil {
		return nil, err
	}

	relay, err := StartRelay(cfg.Name, cfg.Key, cfg.ServerURL, cfg.CAFile)
	if err != nil {
		_ = prober.Close()
		return nil, err
	}

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	worker := &Worker{
		cfg:     cfg,
		version: buildinfo.Version,
		runtimeInfo: RuntimeInfo{
			Version:            identified.Version,
			BuildConfiguration: identified.BuildConfiguration,
			Packaged:           identified.Packaged,
		},
		prober:            prober,
		relay:             relay,
		auth:              NewAuthenticator(map[string][]byte{cfg.Name: cfg.Key}),
		jobsDir:           jobsDir,
		heartbeatInterval: DefaultHeartbeatInterval,
		shutdownCtx:       shutdownCtx,
		shutdownCancel:    shutdownCancel,
		active:            make(map[string]context.CancelFunc),
	}

	go prober.Warm(shutdownCtx)
	return worker, nil
}

// WaitReady blocks until the worker's startup graph probes finish or ctx ends.
func (worker *Worker) WaitReady(ctx context.Context) error {
	for !worker.prober.Ready() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}

// Handler returns the HTTP handler for the worker server.
func (worker *Worker) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", worker.handleHealthz)
	mux.HandleFunc("/v1/capabilities", worker.handleCapabilities)
	mux.HandleFunc("/v1/jobs", worker.handleJobs)
	mux.HandleFunc("/v1/generate", worker.handleGenerate)
	return mux
}

// Close cancels every active job, waits for job directories to be removed,
// closes the loopback relay and closes the prober.
func (worker *Worker) Close() error {
	worker.mu.Lock()
	worker.shuttingDown = true
	cancels := make([]context.CancelFunc, 0, len(worker.active))
	for _, cancel := range worker.active {
		cancels = append(cancels, cancel)
	}
	worker.mu.Unlock()

	worker.shutdownCancel()
	for _, cancel := range cancels {
		cancel()
	}
	worker.jobsWG.Wait()

	relayErr := worker.relay.Close()
	proberErr := worker.prober.Close()
	return errors.Join(relayErr, proberErr)
}

// RunWorker loads worker configuration from the environment, runs the worker
// HTTP(S) server, and shuts down cleanly on SIGTERM/SIGINT.
func RunWorker() error {
	cfg, err := remotetranscodeconfig.LoadWorkerConfigFromEnv()
	if err != nil {
		return err
	}
	logLevel := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})))

	initCtx, cancelInit := context.WithTimeout(context.Background(), time.Minute)
	defer cancelInit()
	worker, err := NewWorker(initCtx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := worker.Close(); closeErr != nil {
			slog.Error("close transcode worker", "worker", cfg.Name, "error", closeErr)
		}
	}()

	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen transcode worker on %s: %w", cfg.Addr, err)
	}
	if cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			_ = listener.Close()
			return fmt.Errorf("load transcode worker TLS key pair: %w", err)
		}
		listener = tls.NewListener(listener, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		})
	}

	httpServer := &http.Server{
		Handler:           worker.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	serveErrors := make(chan error, 1)
	go func() {
		slog.Info("starting Velvet transcode worker", "worker", cfg.Name, "address", listener.Addr().String(),
			"max_jobs", cfg.MaxJobs, "version", buildinfo.Version)
		serveErrors <- httpServer.Serve(listener)
	}()

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	select {
	case <-sigCtx.Done():
		slog.Info("shutting down Velvet transcode worker", "worker", cfg.Name)
		worker.mu.Lock()
		worker.shuttingDown = true
		worker.mu.Unlock()
		worker.shutdownCancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return nil
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func prepareScratchDir(scratchDir string) (string, int, error) {
	cleaned := filepath.Clean(strings.TrimSpace(scratchDir))
	if strings.TrimSpace(scratchDir) == "" || cleaned == "/" || cleaned == "." {
		return "", 0, errors.New("VELVET_TRANSCODE_WORKER_SCRATCH_DIR must not be empty or /")
	}
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return "", 0, fmt.Errorf("create worker scratch directory: %w", err)
	}
	if err := requireOwnedDirectory(cleaned); err != nil {
		return "", 0, fmt.Errorf("VELVET_TRANSCODE_WORKER_SCRATCH_DIR: %w", err)
	}
	jobsDir := filepath.Join(cleaned, "jobs")
	swept := 0
	if _, err := os.Lstat(jobsDir); err == nil {
		if err := requireOwnedDirectory(jobsDir); err != nil {
			return "", 0, fmt.Errorf("worker scratch jobs directory: %w", err)
		}
		entries, err := os.ReadDir(jobsDir)
		if err != nil {
			return "", 0, fmt.Errorf("read worker scratch jobs directory: %w", err)
		}
		for _, entry := range entries {
			if err := os.RemoveAll(filepath.Join(jobsDir, entry.Name())); err != nil {
				return "", 0, fmt.Errorf("sweep stale worker job directory: %w", err)
			}
			swept++
		}
		if err := os.Chmod(jobsDir, 0o700); err != nil {
			return "", 0, fmt.Errorf("set permissions on worker scratch jobs directory: %w", err)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(jobsDir, 0o700); err != nil {
			return "", 0, fmt.Errorf("create worker scratch jobs directory: %w", err)
		}
	} else {
		return "", 0, fmt.Errorf("inspect worker scratch jobs directory: %w", err)
	}
	return jobsDir, swept, nil
}

func requireOwnedDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("must be a plain directory, not a symlink or file")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		if int(stat.Uid) != os.Geteuid() {
			return errors.New("must be owned by the worker user")
		}
	}
	return nil
}

func (worker *Worker) handleHealthz(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	if request.Method == http.MethodGet {
		_, _ = io.WriteString(writer, "ok\n")
	}
}

func (worker *Worker) handleCapabilities(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	_, nonce, ok := worker.auth.VerifyRequest(request, DirServerToWorker, nil)
	if !ok {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	worker.mu.Lock()
	activeCount := len(worker.active)
	worker.mu.Unlock()

	response := CapabilitiesResponse{
		Protocol:        ProtocolVersion,
		Worker:          worker.cfg.Name,
		Version:         worker.version,
		Runtime:         worker.runtimeInfo,
		Ready:           worker.prober.Ready(),
		MaxJobs:         worker.cfg.MaxJobs,
		ActiveJobs:      activeCount,
		SoftwareThreads: worker.cfg.SoftwareThreads,
		Devices:         worker.prober.Devices(request.Context()),
		Generation:      worker.prober.GenerationDevices(request.Context()),
	}
	if response.Devices == nil {
		response.Devices = []DeviceCapability{}
	}
	writer.Header().Set(ProofHeader, ComputeProof(worker.cfg.Key, ProofWorkerResponse, nonce))
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(writer).Encode(response)
}

func writeJSONError(writer http.ResponseWriter, status int, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]string{"error": message})
}

// readSignedJob reads and authenticates a job request's body and decodes it
// into target. It answers the request itself when it returns false; every
// answer after authentication carries Velvet-Proof.
func (worker *Worker) readSignedJob(writer http.ResponseWriter, request *http.Request,
	controller *http.ResponseController, target any) bool {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return false
	}
	if strings.TrimSpace(request.Header.Get("Authorization")) == "" {
		writer.WriteHeader(http.StatusUnauthorized)
		return false
	}
	_ = controller.SetReadDeadline(time.Now().Add(jobRequestReadTimeout))
	body, err := io.ReadAll(io.LimitReader(request.Body, MaxJobRequestBytes+1))
	_ = controller.SetReadDeadline(time.Time{})
	if err != nil {
		writeJSONError(writer, http.StatusBadRequest, "could not read request body")
		return false
	}
	if len(body) > MaxJobRequestBytes {
		writeJSONError(writer, http.StatusBadRequest, "request body exceeds 1 MiB limit")
		return false
	}
	_, nonce, ok := worker.auth.VerifyRequest(request, DirServerToWorker, body)
	if !ok {
		writer.WriteHeader(http.StatusUnauthorized)
		return false
	}
	writer.Header().Set(ProofHeader, ComputeProof(worker.cfg.Key, ProofWorkerResponse, nonce))

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeJSONError(writer, http.StatusBadRequest, "invalid job JSON")
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSONError(writer, http.StatusBadRequest, "request must contain a single JSON object")
		return false
	}
	return true
}

func (worker *Worker) handleJobs(writer http.ResponseWriter, request *http.Request) {
	controller := http.NewResponseController(writer)
	var jobReq JobRequest
	if !worker.readSignedJob(writer, request, controller, &jobReq) {
		return
	}
	if err := ValidateJobRequest(jobReq); err != nil {
		writeJSONError(writer, http.StatusBadRequest, err.Error())
		return
	}

	timeout := time.Duration(jobReq.TimeoutSeconds) * time.Second
	if timeout > MaxJobTimeout {
		timeout = MaxJobTimeout
	}
	jobCtx, cancelJob := context.WithTimeout(request.Context(), timeout)
	stopShutdown := context.AfterFunc(worker.shutdownCtx, cancelJob)
	defer stopShutdown()
	defer cancelJob()

	worker.mu.Lock()
	if worker.shuttingDown {
		worker.mu.Unlock()
		writer.Header().Set("Retry-After", "1")
		writeJSONError(writer, http.StatusServiceUnavailable, "worker is shutting down")
		return
	}
	if _, exists := worker.active[jobReq.JobID]; exists {
		worker.mu.Unlock()
		writeJSONError(writer, http.StatusBadRequest, "jobId is already active")
		return
	}
	if len(worker.active) >= worker.cfg.MaxJobs {
		worker.mu.Unlock()
		writer.Header().Set("Retry-After", "1")
		writeJSONError(writer, http.StatusServiceUnavailable, "worker is at capacity")
		return
	}
	worker.active[jobReq.JobID] = cancelJob
	worker.jobsWG.Add(1)
	worker.mu.Unlock()

	jobDir := filepath.Join(worker.jobsDir, jobReq.JobID)
	defer func() {
		worker.relay.Unregister(jobReq.JobID)
		_ = os.RemoveAll(jobDir)
		worker.mu.Lock()
		delete(worker.active, jobReq.JobID)
		worker.mu.Unlock()
		worker.jobsWG.Done()
	}()

	if err := os.Mkdir(jobDir, 0o700); err != nil {
		writeJSONError(writer, http.StatusInternalServerError, "could not create job directory")
		return
	}

	worker.relay.Register(jobReq.JobID, jobReq.SourceID)
	sourceURL := worker.relay.JobURL(jobReq.JobID)

	cmd, err := mediaexec.RemoteFFmpeg(jobCtx, worker.cfg.FFmpegPath, sourceURL, jobReq.Arguments...)
	if err != nil {
		writeJSONError(writer, http.StatusBadRequest, err.Error())
		return
	}
	cmd.Dir = jobDir
	cmd.WaitDelay = 5 * time.Second

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		writeJSONError(writer, http.StatusInternalServerError, "could not create stdout pipe")
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdoutPipe.Close()
		writeJSONError(writer, http.StatusInternalServerError, "could not create stderr pipe")
		return
	}
	if err := cmd.Start(); err != nil {
		writeJSONError(writer, http.StatusInternalServerError, "failed to start FFmpeg")
		return
	}

	slog.Info("running remote transcode job", "worker", worker.cfg.Name, "job_id", jobReq.JobID)

	// 200 only once FFmpeg has started; flush headers immediately.
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(http.StatusOK)
	flusher, _ := writer.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	streamWriter := newJobStreamWriter(writer, flusher, controller.SetWriteDeadline, worker.heartbeatInterval, cancelJob)

	var pipesWG sync.WaitGroup
	pipesWG.Add(2)
	go func() {
		defer pipesWG.Done()
		pumpOutputPipe(stdoutPipe, FrameStdout, streamWriter)
	}()
	go func() {
		defer pipesWG.Done()
		pumpOutputPipe(stderrPipe, FrameStderr, streamWriter)
	}()

	ffmpegDone := make(chan error, 1)
	go func() {
		pipesWG.Wait()
		ffmpegDone <- cmd.Wait()
	}()

	watcher := newOutputWatcher(jobDir, streamWriter)
	ticker := time.NewTicker(workerWatchInterval)
	defer ticker.Stop()

	var waitErr error
	var watchErr error
	finished := false
	for !finished {
		select {
		case waitErr = <-ffmpegDone:
			finished = true
		case <-streamWriter.failed():
			cancelJob()
			waitErr = <-ffmpegDone
			finished = true
		case <-ticker.C:
			if err := watcher.scan(); err != nil {
				watchErr = err
				cancelJob()
				waitErr = <-ffmpegDone
				finished = true
			}
		}
	}

	if watchErr == nil && jobCtx.Err() == nil && !streamWriter.hasFailed() {
		if err := watcher.scan(); err != nil {
			watchErr = err
		}
	}
	if watchErr == nil && jobCtx.Err() == nil && !streamWriter.hasFailed() {
		if err := watcher.finalSweep(); err != nil {
			watchErr = err
		}
	}

	if !streamWriter.hasFailed() {
		exitPayload := buildExitPayload(waitErr, watchErr)
		_ = streamWriter.sendExit(exitPayload)
	}
	streamWriter.close()
	// The server sets no per-request write deadline (WriteTimeout is 0), so
	// clear ours before the connection is reused for another request.
	_ = controller.SetWriteDeadline(time.Time{})
}

func buildExitPayload(waitErr, watchErr error) ExitPayload {
	if watchErr != nil {
		return ExitPayload{ExitCode: -1, Error: watchErr.Error()}
	}
	if waitErr == nil {
		return ExitPayload{ExitCode: 0}
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return ExitPayload{ExitCode: exitErr.ExitCode()}
	}
	return ExitPayload{ExitCode: -1, Error: waitErr.Error()}
}

type outboundFrame struct {
	kind    byte
	payload []byte
	name    string
	file    *os.File
	size    int64
	done    chan error
}

// jobStreamWriter owns the HTTP ResponseWriter for one job from a single
// goroutine, flushing after every frame and emitting heartbeats on idle.
type jobStreamWriter struct {
	frames    chan outboundFrame
	done      chan struct{}
	failedCh  chan struct{}
	failOnce  sync.Once
	cancelJob context.CancelFunc
}

func newJobStreamWriter(writer http.ResponseWriter, flusher http.Flusher, setWriteDeadline func(time.Time) error,
	heartbeat time.Duration, cancelJob context.CancelFunc) *jobStreamWriter {
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeatInterval
	}
	sw := &jobStreamWriter{
		frames:    make(chan outboundFrame, 32),
		done:      make(chan struct{}),
		failedCh:  make(chan struct{}),
		cancelJob: cancelJob,
	}
	go sw.loop(writer, flusher, setWriteDeadline, heartbeat)
	return sw
}

func (sw *jobStreamWriter) markFailed() {
	sw.failOnce.Do(func() {
		close(sw.failedCh)
		if sw.cancelJob != nil {
			sw.cancelJob()
		}
	})
}

func (sw *jobStreamWriter) failed() <-chan struct{} {
	return sw.failedCh
}

func (sw *jobStreamWriter) hasFailed() bool {
	select {
	case <-sw.failedCh:
		return true
	default:
		return false
	}
}

func (sw *jobStreamWriter) loop(writer http.ResponseWriter, flusher http.Flusher,
	setWriteDeadline func(time.Time) error, heartbeat time.Duration) {
	defer close(sw.done)
	beginWrite := func() {
		if setWriteDeadline != nil {
			_ = setWriteDeadline(time.Now().Add(frameWriteTimeout))
		}
	}
	timer := time.NewTimer(heartbeat)
	defer timer.Stop()
	resetTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(heartbeat)
	}
	writeFailed := false
	for {
		select {
		case frame, ok := <-sw.frames:
			if !ok {
				return
			}
			if writeFailed {
				if frame.file != nil {
					_ = frame.file.Close()
				}
				if frame.done != nil {
					frame.done <- errors.New("job response stream closed")
				}
				continue
			}
			beginWrite()
			var err error
			switch frame.kind {
			case FrameFile:
				if frame.file != nil {
					err = WriteFileFrame(writer, frame.name, frame.size, frame.file)
					_ = frame.file.Close()
				} else {
					err = WriteFileFrame(writer, frame.name, int64(len(frame.payload)), bytes.NewReader(frame.payload))
				}
			default:
				err = WriteFrame(writer, frame.kind, frame.payload)
			}
			if err == nil && flusher != nil {
				flusher.Flush()
			}
			if err != nil {
				writeFailed = true
				sw.markFailed()
			} else {
				resetTimer()
			}
			if frame.done != nil {
				frame.done <- err
			}
		case <-timer.C:
			if writeFailed {
				continue
			}
			beginWrite()
			if err := WriteFrame(writer, FrameHeartbeat, nil); err != nil {
				writeFailed = true
				sw.markFailed()
				continue
			}
			if flusher != nil {
				flusher.Flush()
			}
			timer.Reset(heartbeat)
		}
	}
}

func (sw *jobStreamWriter) sendSync(frame outboundFrame) error {
	frame.done = make(chan error, 1)
	select {
	case sw.frames <- frame:
	case <-sw.failedCh:
		if frame.file != nil {
			_ = frame.file.Close()
		}
		return errors.New("job response stream failed")
	}
	select {
	case err := <-frame.done:
		return err
	case <-sw.failedCh:
		return errors.New("job response stream failed")
	}
}

func (sw *jobStreamWriter) sendChunk(kind byte, data []byte) bool {
	frame := outboundFrame{kind: kind, payload: data}
	select {
	case sw.frames <- frame:
		return true
	case <-sw.failedCh:
		return false
	}
}

func (sw *jobStreamWriter) sendExit(exit ExitPayload) error {
	payload, err := json.Marshal(exit)
	if err != nil {
		return err
	}
	return sw.sendSync(outboundFrame{kind: FrameExit, payload: payload})
}

func (sw *jobStreamWriter) close() {
	close(sw.frames)
	<-sw.done
}

func pumpOutputPipe(pipe io.Reader, frameType byte, sw *jobStreamWriter) {
	buffer := make([]byte, MaxStreamChunkBytes)
	for {
		n, err := pipe.Read(buffer)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buffer[:n])
			if !sw.sendChunk(frameType, chunk) {
				_, _ = io.Copy(io.Discard, pipe)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

type sentFileMeta struct {
	size    int64
	modTime time.Time
	deleted bool
}

type outputWatcher struct {
	jobDir       string
	stream       *jobStreamWriter
	sent         map[string]sentFileMeta
	lastPlaylist map[string][]byte
}

func newOutputWatcher(jobDir string, stream *jobStreamWriter) *outputWatcher {
	return &outputWatcher{
		jobDir:       jobDir,
		stream:       stream,
		sent:         make(map[string]sentFileMeta),
		lastPlaylist: make(map[string][]byte),
	}
}

type playlistRef struct {
	name      string
	isSegment bool
}

func parsePlaylistRefs(body []byte) []playlistRef {
	var refs []playlistRef
	initNames := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			if match := workerHLSMapURI.FindStringSubmatch(line); len(match) == 2 {
				initNames[match[1]] = true
				refs = append(refs, playlistRef{name: match[1], isSegment: false})
			}
		} else if line != "" && !strings.HasPrefix(line, "#") {
			refs = append(refs, playlistRef{name: line, isSegment: true})
		}
	}
	for index := range refs {
		if initNames[refs[index].name] {
			refs[index].isSegment = false
		}
	}
	return refs
}

func (watcher *outputWatcher) scan() error {
	entries, err := os.ReadDir(watcher.jobDir)
	if err != nil {
		return nil
	}
	var playlistNames []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, ".m3u8") && ValidOutputName(name) {
			playlistNames = append(playlistNames, name)
		}
	}
	sort.Strings(playlistNames)

	type snapshot struct {
		name string
		body []byte
		refs []playlistRef
	}
	snapshots := make([]snapshot, 0, len(playlistNames))
	initAcrossAll := map[string]bool{}
	for _, name := range playlistNames {
		fullPath := filepath.Join(watcher.jobDir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		refs := parsePlaylistRefs(body)
		for _, ref := range refs {
			if !ref.isSegment {
				initAcrossAll[ref.name] = true
			}
		}
		snapshots = append(snapshots, snapshot{name: name, body: body, refs: refs})
	}

	// Send every referenced file first, then playlists, so no playlist is ever
	// sent before a segment or init file it lists.
	ready := make([]bool, len(snapshots))
	for index, snap := range snapshots {
		allSent := true
		for _, ref := range snap.refs {
			if !ValidOutputName(ref.name) {
				continue
			}
			if _, alreadySent := watcher.sent[ref.name]; alreadySent {
				continue
			}
			fullPath := filepath.Join(watcher.jobDir, ref.name)
			sentMeta, ok, err := watcher.sendDiskFile(ref.name, fullPath)
			if err != nil {
				return err
			}
			if !ok {
				allSent = false
				continue
			}
			isSegment := ref.isSegment && !initAcrossAll[ref.name] && !strings.HasSuffix(ref.name, ".m3u8")
			if isSegment {
				_ = os.Remove(fullPath)
				sentMeta.deleted = true
			}
			watcher.sent[ref.name] = sentMeta
		}
		ready[index] = allSent
	}

	for index, snap := range snapshots {
		if !ready[index] {
			continue
		}
		if bytes.Equal(watcher.lastPlaylist[snap.name], snap.body) {
			continue
		}
		if err := watcher.stream.sendSync(outboundFrame{
			kind:    FrameFile,
			name:    snap.name,
			payload: snap.body,
		}); err != nil {
			return err
		}
		watcher.lastPlaylist[snap.name] = append([]byte(nil), snap.body...)
	}
	return nil
}

func (watcher *outputWatcher) finalSweep() error {
	entries, err := os.ReadDir(watcher.jobDir)
	if err != nil {
		return nil
	}
	var others []string
	var playlists []string
	for _, entry := range entries {
		name := entry.Name()
		if !ValidOutputName(name) {
			continue
		}
		fullPath := filepath.Join(watcher.jobDir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if strings.HasSuffix(name, ".m3u8") {
			playlists = append(playlists, name)
		} else {
			others = append(others, name)
		}
	}
	sort.Strings(others)
	sort.Strings(playlists)

	for _, name := range others {
		fullPath := filepath.Join(watcher.jobDir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if prior, ok := watcher.sent[name]; ok && prior.size == info.Size() && prior.modTime.Equal(info.ModTime()) {
			continue
		}
		sentMeta, ok, err := watcher.sendDiskFile(name, fullPath)
		if err != nil {
			return err
		}
		if ok {
			watcher.sent[name] = sentMeta
		}
	}
	for _, name := range playlists {
		fullPath := filepath.Join(watcher.jobDir, name)
		info, err := os.Lstat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		if bytes.Equal(watcher.lastPlaylist[name], body) {
			continue
		}
		if err := watcher.stream.sendSync(outboundFrame{
			kind:    FrameFile,
			name:    name,
			payload: body,
		}); err != nil {
			return err
		}
		watcher.lastPlaylist[name] = append([]byte(nil), body...)
	}
	return nil
}

func (watcher *outputWatcher) sendDiskFile(name, fullPath string) (sentFileMeta, bool, error) {
	info, err := os.Lstat(fullPath)
	if err != nil || !info.Mode().IsRegular() {
		return sentFileMeta{}, false, nil
	}
	file, err := os.Open(fullPath)
	if err != nil {
		return sentFileMeta{}, false, nil
	}
	finfo, err := file.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(info, finfo) {
		_ = file.Close()
		return sentFileMeta{}, false, nil
	}
	if err := watcher.stream.sendSync(outboundFrame{
		kind: FrameFile,
		name: name,
		file: file,
		size: finfo.Size(),
	}); err != nil {
		return sentFileMeta{}, false, err
	}
	return sentFileMeta{size: finfo.Size(), modTime: finfo.ModTime()}, true, nil
}
