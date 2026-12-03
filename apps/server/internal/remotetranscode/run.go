package remotetranscode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
)

// Job describes one remote FFmpeg run started on a transcode worker.
type Job struct {
	Worker         string
	Arguments      []string       // FFmpeg arguments without any whitelist; the input is mediaexec.RemoteSourceInput
	Source         string         // the local source path the server serves for this job
	Dir            string         // where output files are placed
	Outputs        *regexp.Regexp // names this job may place, in addition to the name check
	Stdout, Stderr io.Writer
}

func randomOpaqueID() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// Start registers the job's source, submits the job to job.Worker, and returns
// a *hardwarestall.Command that finishes when the streamed job completes, fails
// or is cancelled.
func (pool *Pool) Start(ctx context.Context, job Job) (*hardwarestall.Command, error) {
	if job.Dir == "" || job.Source == "" {
		return nil, errors.New("remote transcode job requires source and output directory")
	}
	pool.mu.Lock()
	worker, exists := pool.byName[job.Worker]
	if !exists {
		pool.mu.Unlock()
		return nil, fmt.Errorf("unknown remote transcode worker %q", job.Worker)
	}
	if worker.state == workerDown {
		pool.mu.Unlock()
		return nil, fmt.Errorf("remote transcode worker %s is down", job.Worker)
	}
	workerURL := worker.url
	workerKey := append([]byte(nil), worker.key...)
	worker.activeJobs++
	pool.mu.Unlock()

	releaseActive := func() {
		pool.mu.Lock()
		if worker.activeJobs > 0 {
			worker.activeJobs--
		}
		pool.mu.Unlock()
	}

	jobID, err := randomOpaqueID()
	if err != nil {
		releaseActive()
		return nil, fmt.Errorf("generate remote job ID: %w", err)
	}
	sourceID, err := randomOpaqueID()
	if err != nil {
		releaseActive()
		return nil, fmt.Errorf("generate remote source ID: %w", err)
	}

	now := pool.clock()
	expires := now.Add(MaxJobTimeout)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(expires) {
		expires = deadline
	}
	timeoutSeconds := int(math.Ceil(expires.Sub(now).Seconds()))
	if timeoutSeconds < 1 {
		timeoutSeconds = 1
	}
	if maxSeconds := int(MaxJobTimeout / time.Second); timeoutSeconds > maxSeconds {
		timeoutSeconds = maxSeconds
	}

	if err := pool.sources.Register(sourceID, job.Worker, jobID, job.Source, expires); err != nil {
		releaseActive()
		return nil, err
	}

	payload, err := json.Marshal(JobRequest{
		JobID:          jobID,
		Arguments:      job.Arguments,
		SourceID:       sourceID,
		TimeoutSeconds: timeoutSeconds,
	})
	if err != nil {
		pool.sources.Revoke(sourceID)
		releaseActive()
		return nil, fmt.Errorf("encode remote job request: %w", err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, workerURL+"/v1/jobs", bytes.NewReader(payload))
	if err != nil {
		pool.sources.Revoke(sourceID)
		releaseActive()
		return nil, fmt.Errorf("create remote job request for %s: %w", job.Worker, err)
	}
	request.Header.Set("Content-Type", "application/json")
	nonce, err := SignRequest(request, job.Worker, workerKey, DirServerToWorker, payload, now)
	if err != nil {
		pool.sources.Revoke(sourceID)
		releaseActive()
		return nil, fmt.Errorf("sign remote job request for %s: %w", job.Worker, err)
	}

	response, err := pool.jobClient.Do(request)
	if err != nil {
		pool.sources.Revoke(sourceID)
		releaseActive()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pool.markDown(job.Worker, "job start failed")
		return nil, fmt.Errorf("start remote job on %s: %w", job.Worker, err)
	}

	if response.StatusCode == http.StatusUnauthorized {
		_ = response.Body.Close()
		pool.sources.Revoke(sourceID)
		releaseActive()
		pool.markDown(job.Worker, "authentication failed")
		return nil, fmt.Errorf("remote worker %s rejected authentication", job.Worker)
	}
	if !VerifyProof(response.Header.Get(ProofHeader), workerKey, ProofWorkerResponse, nonce) {
		_ = response.Body.Close()
		pool.sources.Revoke(sourceID)
		releaseActive()
		pool.markDown(job.Worker, "invalid response proof")
		return nil, fmt.Errorf("remote worker %s returned an invalid response proof", job.Worker)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		pool.sources.Revoke(sourceID)
		releaseActive()
		return nil, fmt.Errorf("remote worker %s rejected job with status %d", job.Worker, response.StatusCode)
	}

	command := hardwarestall.NewCommand(0, "remote:"+job.Worker)
	idleTimeout := pool.effectiveIdleTimeout()

	go func() {
		var timedOut atomic.Bool
		idleTimer := time.AfterFunc(idleTimeout, func() {
			timedOut.Store(true)
			_ = response.Body.Close()
		})
		stopCancel := context.AfterFunc(ctx, func() {
			_ = response.Body.Close()
		})
		resetIdle := func() {
			idleTimer.Reset(idleTimeout)
		}

		var finalErr error
		exited := false
		handler := FrameHandler{
			OnStdout: func(data []byte) error {
				resetIdle()
				if job.Stdout != nil {
					_, _ = job.Stdout.Write(data)
				}
				return nil
			},
			OnStderr: func(data []byte) error {
				resetIdle()
				if job.Stderr != nil {
					_, _ = job.Stderr.Write(data)
				}
				return nil
			},
			OnHeartbeat: func() error {
				resetIdle()
				return nil
			},
			OnFile: func(name string, size int64, body io.Reader) error {
				resetIdle()
				return placeFile(ctx, job.Dir, name, job.Outputs, size, body, resetIdle)
			},
			OnExit: func(exit ExitPayload) error {
				resetIdle()
				exited = true
				if exit.Error != "" {
					finalErr = fmt.Errorf("remote worker %s failed: %s", job.Worker, exit.Error)
				} else if exit.ExitCode != 0 {
					finalErr = fmt.Errorf("remote worker %s exited with code %d", job.Worker, exit.ExitCode)
				}
				return nil
			},
		}

		for !exited {
			_, err := ReadFrame(response.Body, handler)
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				finalErr = ctx.Err()
				break
			}
			if timedOut.Load() {
				pool.markDown(job.Worker, "worker went silent")
				finalErr = fmt.Errorf("remote worker %s went silent", job.Worker)
				break
			}
			if errors.Is(err, io.EOF) {
				pool.markDown(job.Worker, "connection lost")
				finalErr = fmt.Errorf("connection to the worker %s lost", job.Worker)
				break
			}
			if errors.Is(err, errPlacementRejected) {
				finalErr = err
				break
			}
			pool.markDown(job.Worker, "stream error")
			finalErr = fmt.Errorf("connection to the worker %s lost: %w", job.Worker, err)
			break
		}

		stopCancel()
		idleTimer.Stop()
		_ = response.Body.Close()
		pool.sources.Revoke(sourceID)
		releaseActive()
		command.Finish(finalErr)
	}()

	return command, nil
}

var errPlacementRejected = errors.New("remote output file rejected")

// placeFile streams contentLen bytes into <dir>/<name>.tmp and atomically
// renames it into place. On any error or context cancellation the .tmp file is
// removed and the final file is never created or partially written.
func placeFile(ctx context.Context, dir, name string, outputs *regexp.Regexp, contentLen int64,
	body io.Reader, onProgress func()) error {
	if !ValidOutputName(name) {
		return fmt.Errorf("%w: invalid file name", errPlacementRejected)
	}
	if outputs != nil && !outputs.MatchString(name) {
		return fmt.Errorf("%w: %q is not allowed for this job", errPlacementRejected, name)
	}
	if contentLen < 0 || contentLen > MaxFileFrameBytes {
		return fmt.Errorf("%w: file exceeds size limit", errPlacementRejected)
	}
	if strings.HasSuffix(name, ".m3u8") {
		if contentLen > MaxPlaylistBytes {
			return fmt.Errorf("%w: playlist %q exceeds %d bytes", errPlacementRejected, name, MaxPlaylistBytes)
		}
		playlist := make([]byte, contentLen)
		if _, err := io.ReadFull(body, playlist); err != nil {
			return fmt.Errorf("read remote playlist %q: %w", name, err)
		}
		if err := validateRemotePlaylist(playlist, outputs); err != nil {
			return fmt.Errorf("%w: playlist %q: %v", errPlacementRejected, name, err)
		}
		body = bytes.NewReader(playlist)
	}
	cleanDir := filepath.Clean(dir)
	tmpPath := filepath.Join(cleanDir, name+".tmp")
	finalPath := filepath.Join(cleanDir, name)
	if filepath.Dir(tmpPath) != cleanDir || filepath.Dir(finalPath) != cleanDir {
		return fmt.Errorf("%w: path escapes output directory", errPlacementRejected)
	}

	_ = os.Remove(tmpPath)
	file, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("create staged remote output %q: %w", name, err)
	}

	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(tmpPath)
	}

	buffer := make([]byte, 32<<10)
	var written int64
	for written < contentLen {
		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}
		remaining := contentLen - written
		chunk := buffer
		if int64(len(chunk)) > remaining {
			chunk = chunk[:remaining]
		}
		n, readErr := body.Read(chunk)
		if n > 0 {
			if err := ctx.Err(); err != nil {
				cleanup()
				return err
			}
			if _, writeErr := file.Write(chunk[:n]); writeErr != nil {
				cleanup()
				return fmt.Errorf("write staged remote output %q: %w", name, writeErr)
			}
			written += int64(n)
			if onProgress != nil {
				onProgress()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && written == contentLen {
				break
			}
			cleanup()
			return fmt.Errorf("read remote output %q: %w", name, readErr)
		}
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close staged remote output %q: %w", name, err)
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("place remote output %q: %w", name, err)
	}
	return nil
}
