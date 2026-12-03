package remotetranscode

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
)

const (
	// maxExitMessageBytes bounds a failed generation job's error text.
	maxExitMessageBytes = 4 << 10
	// maxGenerationScratchBytes bounds a generation job's folder: the
	// sprite tiles or preview parts and the output, four times the largest
	// output a job may return.
	maxGenerationScratchBytes = 4 * MaxGeneratedVideoBytes
	// generationScratchInterval is how often a job's folder is measured.
	generationScratchInterval = time.Second
)

// errGenerationScratchBudget stops a job whose folder outgrew its budget.
var errGenerationScratchBudget = errors.New("the job's scratch outgrew its budget")

// watchGenerationScratch measures dir every generationScratchInterval until
// ctx ends, and stops the job (stop with errGenerationScratchBudget) once its
// regular files hold more than limit bytes.
func watchGenerationScratch(ctx context.Context, dir string, limit int64, stop context.CancelCauseFunc) {
	ticker := time.NewTicker(generationScratchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if used := directoryBytes(dir); used > limit {
			stop(fmt.Errorf("%w: %d bytes, over %d", errGenerationScratchBudget, used, limit))
			return
		}
	}
}

// directoryBytes is the size of the regular files under dir.
func directoryBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// handleGenerate runs a generation job: one still, hover preview or sprite
// sheet, made by the worker's own generators (never FFmpeg arguments from the
// server) from the one source the job's grant serves through the relay, and
// returned as one file frame before the exit frame. Its scratch is the job
// directory, removed when the job ends.
func (worker *Worker) handleGenerate(writer http.ResponseWriter, request *http.Request) {
	controller := http.NewResponseController(writer)
	var generateReq GenerateRequest
	if !worker.readSignedJob(writer, request, controller, &generateReq) {
		return
	}
	if err := ValidateGenerateRequest(generateReq); err != nil {
		writeJSONError(writer, http.StatusBadRequest, err.Error())
		return
	}
	outputName, maxBytes := GeneratedOutput(generateReq.Job.AssetType)

	timeout := min(time.Duration(generateReq.TimeoutSeconds)*time.Second, MaxJobTimeout)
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
	if _, exists := worker.active[generateReq.JobID]; exists {
		worker.mu.Unlock()
		writeJSONError(writer, http.StatusBadRequest, "jobId is already active")
		return
	}
	if len(worker.active)+1 >= worker.cfg.MaxJobs {
		// A generation job never takes the last free slot: it stays free
		// for playback.
		worker.mu.Unlock()
		writer.Header().Set("Retry-After", "1")
		writeJSONError(writer, http.StatusServiceUnavailable, "worker keeps its last job slot for playback")
		return
	}
	// One generation job per device, held until its generator has returned:
	// the server's own slot ends with its request, while a job it gave up
	// on can still be winding down here.
	device := generateReq.Selector
	if device == "" {
		device = generateReq.Backend
	}
	if worker.generating[device] {
		worker.mu.Unlock()
		writer.Header().Set("Retry-After", "1")
		writeJSONError(writer, http.StatusServiceUnavailable, "the device is running another generation job")
		return
	}
	if worker.generating == nil {
		worker.generating = make(map[string]bool)
	}
	worker.generating[device] = true
	worker.active[generateReq.JobID] = cancelJob
	worker.jobsWG.Add(1)
	worker.mu.Unlock()

	jobDir := filepath.Join(worker.jobsDir, generateReq.JobID)
	defer func() {
		worker.relay.Unregister(generateReq.JobID)
		_ = os.RemoveAll(jobDir)
		worker.mu.Lock()
		delete(worker.active, generateReq.JobID)
		delete(worker.generating, device)
		worker.mu.Unlock()
		worker.jobsWG.Done()
	}()
	if err := os.Mkdir(jobDir, 0o700); err != nil {
		writeJSONError(writer, http.StatusInternalServerError, "could not create job directory")
		return
	}
	worker.relay.RegisterWindowed(generateReq.JobID, generateReq.SourceID)
	// The job's scratch is bounded: a job whose folder grows past
	// maxGenerationScratchBytes is stopped.
	budgetCtx, stopBudget := context.WithCancelCause(jobCtx)
	defer stopBudget(nil)
	go watchGenerationScratch(budgetCtx, jobDir, maxGenerationScratchBytes, stopBudget)
	generationCtx, err := mediaexec.WithRemoteSource(budgetCtx, worker.relay.JobURL(generateReq.JobID))
	if err != nil {
		writeJSONError(writer, http.StatusInternalServerError, "could not bind the source relay")
		return
	}
	generationCtx = mediaexec.WithThreadLimit(generationCtx, max(1, worker.cfg.SoftwareThreads))

	slog.Info("running remote generation job", "worker", worker.cfg.Name, "job_id", generateReq.JobID,
		"asset_type", generateReq.Job.AssetType, "executor", generateReq.Backend)
	writer.Header().Set("Content-Type", "application/octet-stream")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(http.StatusOK)
	flusher, _ := writer.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	streamWriter := newJobStreamWriter(writer, flusher, controller.SetWriteDeadline, worker.heartbeatInterval, cancelJob)

	started := time.Now()
	output := filepath.Join(jobDir, outputName)
	done := make(chan error, 1)
	go func() {
		done <- worker.prober.Generate(generationCtx, generateReq.Backend, generateReq.Selector,
			mediaexec.RemoteSourceInput, output, generateReq.Job)
	}()
	var generateErr error
	select {
	case generateErr = <-done:
	case <-streamWriter.failed():
		cancelJob()
		generateErr = <-done
	}
	if cause := context.Cause(budgetCtx); errors.Is(cause, errGenerationScratchBudget) {
		generateErr = fmt.Errorf("%w: %w", generatedassets.ErrInvalidOutput, cause)
	}
	usage := worker.relay.Usage(generateReq.JobID)
	if generateErr == nil && !streamWriter.hasFailed() {
		generateErr = sendGeneratedFile(streamWriter, outputName, output, maxBytes)
	}
	if !streamWriter.hasFailed() {
		exit := ExitPayload{}
		if generateErr != nil {
			message := generateErr.Error()
			if len(message) > maxExitMessageBytes {
				message = message[:maxExitMessageBytes]
			}
			exit = ExitPayload{ExitCode: 1, Error: message, Class: generatedassets.RemoteFailureClass(generateErr)}
		}
		_ = streamWriter.sendExit(exit)
	}
	streamWriter.close()
	// The server sets no per-request write deadline (WriteTimeout is 0), so
	// clear ours before the connection is reused for another request.
	_ = controller.SetWriteDeadline(time.Time{})
	attributes := []any{"worker", worker.cfg.Name, "job_id", generateReq.JobID,
		"asset_type", generateReq.Job.AssetType, "executor", generateReq.Backend,
		"duration_ms", time.Since(started).Milliseconds(), "source_requests", usage.Requests,
		"source_bytes_received", usage.UpstreamBytes, "source_bytes_used", usage.DeliveredBytes}
	if generateErr != nil {
		slog.Warn("remote generation job failed", append(attributes, "error", generateErr)...)
		return
	}
	slog.Info("remote generation job finished", attributes...)
}

// errGeneratedOutputInvalid marks a generated file that is not a regular file
// within its size bound.
var errGeneratedOutputInvalid = errors.New("generated output is invalid")

// sendGeneratedFile sends the job's one output file as a file frame.
func sendGeneratedFile(stream *jobStreamWriter, name, path string, maxBytes int64) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %w: %s is missing", generatedassets.ErrInvalidOutput, errGeneratedOutputInvalid, name)
	}
	if info.Size() > maxBytes {
		return fmt.Errorf("%w: %w: %s is %d bytes, over %d", generatedassets.ErrInvalidOutput,
			errGeneratedOutputInvalid, name, info.Size(), maxBytes)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = file.Close()
		return fmt.Errorf("%w: %w: %s changed while it was opened", generatedassets.ErrInvalidOutput,
			errGeneratedOutputInvalid, name)
	}
	if err := stream.sendSync(outboundFrame{kind: FrameFile, name: name, file: file, size: opened.Size()}); err != nil {
		// A frame the stream never took is still open; closing twice is harmless.
		_ = file.Close()
		return err
	}
	return nil
}
