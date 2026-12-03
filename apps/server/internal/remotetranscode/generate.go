package remotetranscode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
)

// generationSlotWait bounds how long a generation job waits for its device's
// slot (one job at a time per device) before this host runs it itself.
const generationSlotWait = 30 * time.Second

// errRemoteGenerationBusy sends a job to this host's executors when its
// device stayed busy, or its worker kept its last slot for playback.
var errRemoteGenerationBusy = errors.New("remote device is busy")

// GenerationDevices implements generatedassets.RemoteGenerator: each device of
// an accepted worker whose graph for assetType passed there (one backend per
// physical device), then, with remote software encoding enabled, each
// worker's CPU. A worker counts only while it has two job slots free, so a
// generation job never takes the last one: it stays free for playback.
func (pool *Pool) GenerationDevices(assetType string) []generatedassets.RemoteDevice {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	var devices, software []generatedassets.RemoteDevice
	for _, worker := range pool.order {
		if worker.state != workerAccepted || worker.activeJobs+1 >= worker.caps.MaxJobs {
			continue
		}
		seen := map[string]bool{}
		for _, device := range worker.caps.Generation {
			if !slices.Contains(device.AssetTypes, assetType) || device.Selector == "" ||
				hwgraph.HWAccel(hwgraph.Backend(device.Backend)) == "" {
				continue
			}
			remote := generatedassets.RemoteDevice{Worker: worker.name, Backend: device.Backend,
				Selector: device.Selector, DeviceID: device.DeviceID}
			if seen[remote.Key()] {
				continue
			}
			seen[remote.Key()] = true
			devices = append(devices, remote)
		}
		if pool.cfg.Software {
			software = append(software, generatedassets.RemoteDevice{Worker: worker.name,
				Backend: string(hwgraph.Software)})
		}
	}
	return append(devices, software...)
}

// takeGenerationSlot waits up to generationSlotWait for device's one
// generation slot.
func (pool *Pool) takeGenerationSlot(ctx context.Context, device string) (func(), error) {
	pool.mu.Lock()
	if pool.generationSlots == nil {
		pool.generationSlots = make(map[string]chan struct{})
	}
	slot, ok := pool.generationSlots[device]
	if !ok {
		slot = make(chan struct{}, 1)
		pool.generationSlots[device] = slot
	}
	pool.mu.Unlock()
	timer := time.NewTimer(generationSlotWait)
	defer timer.Stop()
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("%w: %s took no job for %s", errRemoteGenerationBusy, device, generationSlotWait)
	}
}

// Generate implements generatedassets.RemoteGenerator: it grants the worker
// input for this job only, sends the job, and places the one file it returns
// at output.
func (pool *Pool) Generate(ctx context.Context, device generatedassets.RemoteDevice, input, output string,
	job generatedassets.RemoteJob) (err error) {
	// sourceRead is whether the worker asked the grant for any of the
	// source. A failure before it did is ErrRemoteUnread, so Run may try
	// another worker; a worker that reports the source damaged without
	// having read it is not believed.
	sourceRead := false
	defer func() {
		if err == nil || sourceRead || errors.Is(err, generatedassets.ErrRemoteUnread) {
			return
		}
		switch generatedassets.RemoteFailureClass(err) {
		case generatedassets.RemoteFailureDamaged, generatedassets.RemoteFailureUndecodable:
			err = fmt.Errorf("%w: worker %s reported the source damaged without reading it: %s",
				generatedassets.ErrRemoteUnread, device.Worker, err.Error())
		default:
			err = fmt.Errorf("%w: %w", generatedassets.ErrRemoteUnread, err)
		}
	}()
	outputName, maxBytes := GeneratedOutput(job.AssetType)
	if outputName == "" {
		return fmt.Errorf("asset type %q is not made remotely", job.AssetType)
	}
	releaseSlot, slotErr := pool.takeGenerationSlot(ctx, device.Key())
	if slotErr != nil {
		return slotErr
	}
	defer releaseSlot()

	pool.mu.Lock()
	worker, exists := pool.byName[device.Worker]
	if !exists || worker.state != workerAccepted {
		pool.mu.Unlock()
		return fmt.Errorf("remote transcode worker %s is not available", device.Worker)
	}
	if worker.activeJobs+1 >= worker.caps.MaxJobs {
		// Checked again now the job starts: the plan may be older than the
		// jobs the worker took since.
		pool.mu.Unlock()
		return fmt.Errorf("%w: worker %s keeps its last job slot for playback", errRemoteGenerationBusy, device.Worker)
	}
	workerURL := worker.url
	workerKey := append([]byte(nil), worker.key...)
	worker.activeJobs++
	pool.mu.Unlock()
	defer func() {
		pool.mu.Lock()
		if worker.activeJobs > 0 {
			worker.activeJobs--
		}
		pool.mu.Unlock()
	}()

	jobID, err := randomOpaqueID()
	if err != nil {
		return fmt.Errorf("generate remote job ID: %w", err)
	}
	sourceID, err := randomOpaqueID()
	if err != nil {
		return fmt.Errorf("generate remote source ID: %w", err)
	}
	now := pool.clock()
	expires, timeoutSeconds := jobExpiry(ctx, now)
	// The relay asks for no range larger than its largest window.
	if err := pool.sources.RegisterBounded(sourceID, device.Worker, jobID, input, expires, relayMaxWindow); err != nil {
		return err
	}
	defer func() {
		usage := pool.sources.RevokeUsage(sourceID)
		sourceRead = usage.Requests > 0
		slog.Info("remote generation source reads", "worker", device.Worker, "asset_type", job.AssetType,
			"executor", device.Backend, "source_requests", usage.Requests, "source_bytes", usage.Bytes,
			"source_size", usage.FileSize, "duration_ms", pool.clock().Sub(now).Milliseconds())
		if pool.onGenerationReads != nil {
			pool.onGenerationReads(usage)
		}
	}()

	payload, err := json.Marshal(GenerateRequest{JobID: jobID, SourceID: sourceID, TimeoutSeconds: timeoutSeconds,
		Backend: device.Backend, Selector: device.Selector, Job: job})
	if err != nil {
		return fmt.Errorf("encode remote generation request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, workerURL+"/v1/generate", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create remote generation request for %s: %w", device.Worker, err)
	}
	request.Header.Set("Content-Type", "application/json")
	nonce, err := SignRequest(request, device.Worker, workerKey, DirServerToWorker, payload, now)
	if err != nil {
		return fmt.Errorf("sign remote generation request for %s: %w", device.Worker, err)
	}
	response, err := pool.jobClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pool.markDown(device.Worker, "job start failed")
		return fmt.Errorf("start remote generation on %s: %w", device.Worker, err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		pool.markDown(device.Worker, "authentication failed")
		return fmt.Errorf("remote worker %s rejected authentication", device.Worker)
	}
	if !VerifyProof(response.Header.Get(ProofHeader), workerKey, ProofWorkerResponse, nonce) {
		pool.markDown(device.Worker, "invalid response proof")
		return fmt.Errorf("remote worker %s returned an invalid response proof", device.Worker)
	}
	if response.StatusCode == http.StatusServiceUnavailable {
		return fmt.Errorf("%w: worker %s has no slot for a generation job", errRemoteGenerationBusy, device.Worker)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("remote worker %s rejected the generation job with status %d", device.Worker,
			response.StatusCode)
	}
	return pool.receiveGenerated(ctx, response, device.Worker, outputName, maxBytes, output)
}

// jobExpiry is a job's grant expiry and timeout: the context's deadline,
// within MaxJobTimeout.
func jobExpiry(ctx context.Context, now time.Time) (time.Time, int) {
	expires := now.Add(MaxJobTimeout)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(expires) {
		expires = deadline
	}
	seconds := int(math.Ceil(expires.Sub(now).Seconds()))
	return expires, max(1, min(seconds, int(MaxJobTimeout/time.Second)))
}

// receiveGenerated reads a generation job's frames: heartbeats, the one file
// named outputName within maxBytes, which it places at output, and the exit.
func (pool *Pool) receiveGenerated(ctx context.Context, response *http.Response, workerName, outputName string,
	maxBytes int64, output string) error {
	idleTimeout := pool.effectiveIdleTimeout()
	var timedOut atomic.Bool
	idleTimer := time.AfterFunc(idleTimeout, func() {
		timedOut.Store(true)
		_ = response.Body.Close()
	})
	defer idleTimer.Stop()
	stopCancel := context.AfterFunc(ctx, func() { _ = response.Body.Close() })
	defer stopCancel()
	resetIdle := func() { idleTimer.Reset(idleTimeout) }

	placed, exited := false, false
	var exitErr error
	outputPattern := regexp.MustCompile("^" + regexp.QuoteMeta(filepath.Base(output)) + "$")
	// The file is held in a private folder beside the output until the
	// worker's exit says the job succeeded; only then is it renamed to the
	// output, which the caller validates as it validates local output.
	staging, err := os.MkdirTemp(filepath.Dir(output), ".remote-")
	if err != nil {
		return fmt.Errorf("stage remote output: %w", err)
	}
	defer os.RemoveAll(staging)
	staged := filepath.Join(staging, filepath.Base(output))
	handler := FrameHandler{
		OnStdout:    func([]byte) error { resetIdle(); return nil },
		OnStderr:    func([]byte) error { resetIdle(); return nil },
		OnHeartbeat: func() error { resetIdle(); return nil },
		OnFile: func(name string, size int64, body io.Reader) error {
			resetIdle()
			if name != outputName || placed {
				return fmt.Errorf("%w: %q is not this job's output", errPlacementRejected, name)
			}
			if size > maxBytes {
				return fmt.Errorf("%w: %q is %d bytes, over %d", errPlacementRejected, name, size, maxBytes)
			}
			if err := placeFile(ctx, staging, filepath.Base(output), outputPattern, size, body,
				resetIdle); err != nil {
				return err
			}
			placed = true
			return nil
		},
		OnExit: func(exit ExitPayload) error {
			resetIdle()
			exited = true
			if exit.Error != "" || exit.ExitCode != 0 {
				message := exit.Error
				if message == "" {
					message = fmt.Sprintf("exit code %d", exit.ExitCode)
				}
				exitErr = generatedassets.RemoteFailure(exit.Class,
					fmt.Sprintf("remote worker %s failed: %s", workerName, message))
			}
			return nil
		},
	}
	for !exited {
		_, err := ReadFrame(response.Body, handler)
		if err == nil {
			continue
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case timedOut.Load():
			pool.markDown(workerName, "worker went silent")
			return fmt.Errorf("remote worker %s went silent", workerName)
		case errors.Is(err, errPlacementRejected):
			return err
		case errors.Is(err, io.EOF):
			pool.markDown(workerName, "connection lost")
			return fmt.Errorf("connection to the worker %s lost", workerName)
		}
		pool.markDown(workerName, "stream error")
		return fmt.Errorf("connection to the worker %s lost: %w", workerName, err)
	}
	if exitErr != nil {
		return exitErr
	}
	if !placed {
		return fmt.Errorf("remote worker %s returned no output", workerName)
	}
	// The exit ends the stream: only a heartbeat the worker's writer sent
	// as it closed may follow it.
	trailing := FrameHandler{
		OnStdout:    func([]byte) error { return errFramesAfterExit },
		OnStderr:    func([]byte) error { return errFramesAfterExit },
		OnHeartbeat: func() error { return nil },
		OnFile:      func(string, int64, io.Reader) error { return errFramesAfterExit },
		OnExit:      func(ExitPayload) error { return errFramesAfterExit },
	}
	for {
		_, err := ReadFrame(response.Body, trailing)
		if err == nil {
			continue
		}
		if errors.Is(err, errFramesAfterExit) {
			return fmt.Errorf("%w: remote worker %s sent frames after its exit", errPlacementRejected, workerName)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if timedOut.Load() {
			pool.markDown(workerName, "worker went silent")
			return fmt.Errorf("remote worker %s went silent", workerName)
		}
		if !errors.Is(err, io.EOF) {
			// A stream cut inside a frame after the exit is not one that
			// ended: the job is not trusted.
			return fmt.Errorf("%w: remote worker %s broke off its stream after its exit: %w", errPlacementRejected,
				workerName, err)
		}
		break
	}
	if err := os.Rename(staged, output); err != nil {
		return fmt.Errorf("place remote output: %w", err)
	}
	return nil
}

// errFramesAfterExit refuses a job stream that goes on after its exit frame.
var errFramesAfterExit = errors.New("frames after the exit")
