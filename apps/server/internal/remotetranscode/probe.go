package remotetranscode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
)

// WorkerProber senses and probes the worker's devices with
// generatedassets.New without a database repository, and runs generation
// jobs with the same service.
type WorkerProber struct {
	service *generatedassets.Service
	breaker *hardwarestall.Breaker
	ready   atomic.Bool
}

// NewWorkerProber builds a worker-only generatedassets service rooted in
// scratchDir/probe.
func NewWorkerProber(ffmpegPath, ffprobePath, scratchDir string, hardwareDevices []hwgraph.DeviceSelector) (*WorkerProber, error) {
	probeDir := filepath.Join(scratchDir, "probe")
	if err := os.MkdirAll(probeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create worker probe directory: %w", err)
	}
	breaker := hardwarestall.New(0)
	// WarmGraphProbes probes every graph, the generated-asset ones too, so
	// GenerationDevices knows which asset types each device may make. The
	// sensing, graph-probing and generation paths never touch the repository.
	service := generatedassets.New(nil, generatedassets.Config{
		FFmpegPath:      ffmpegPath,
		FFprobePath:     ffprobePath,
		PersistentRoot:  probeDir,
		RuntimeRoot:     probeDir,
		HardwareStall:   breaker,
		HardwareDevices: hardwareDevices,
	})
	return &WorkerProber{service: service, breaker: breaker}, nil
}

// Warm runs WarmGraphProbes and waits for completion before marking the prober
// ready.
func (prober *WorkerProber) Warm(ctx context.Context) {
	prober.service.WarmGraphProbes(ctx)
	prober.service.WaitGraphProbes()
	if ctx.Err() == nil {
		prober.ready.Store(true)
	}
}

// Ready reports whether startup graph probes have completed.
func (prober *WorkerProber) Ready() bool {
	return prober.ready.Load()
}

// Devices returns the playback hardware encoders that passed probing, with
// their proven encodeMode and cpuDecodeReady status.
func (prober *WorkerProber) Devices(ctx context.Context) []DeviceCapability {
	if !prober.ready.Load() {
		return []DeviceCapability{}
	}
	encoders, err := prober.service.SensedPlaybackEncoders(ctx)
	if err != nil || len(encoders) == 0 {
		return []DeviceCapability{}
	}
	devices := make([]DeviceCapability, 0, len(encoders))
	for _, encoder := range encoders {
		devices = append(devices, DeviceCapability{
			Backend:        encoder.Backend,
			Selector:       encoder.RuntimeSelector,
			DeviceID:       encoder.DeviceID,
			EncodeMode:     prober.service.PlaybackEncodeMode(encoder.Backend, encoder.RuntimeSelector),
			CPUDecodeReady: prober.service.CPUDecodePlaybackReady(encoder.Backend, encoder.RuntimeSelector),
		})
	}
	return devices
}

// GenerationDevices returns the devices that may take generation jobs, with
// the asset types whose graphs passed on each; none before startup probes
// complete.
func (prober *WorkerProber) GenerationDevices(ctx context.Context) []GenerationDevice {
	if !prober.ready.Load() {
		return []GenerationDevice{}
	}
	devices := []GenerationDevice{}
	for _, device := range prober.service.GenerationDevices(ctx) {
		devices = append(devices, GenerationDevice{Backend: device.Backend, Selector: device.Selector,
			DeviceID: device.DeviceID, AssetTypes: device.AssetTypes})
	}
	return devices
}

// Generate makes job's asset with backend's device at selector, or in
// software; see generatedassets.Service.GenerateRemoteJob.
func (prober *WorkerProber) Generate(ctx context.Context, backend, selector, input, output string,
	job generatedassets.RemoteJob) error {
	return prober.service.GenerateRemoteJob(ctx, backend, selector, input, output, job)
}

// Close stops running probes, cleans up the probe clip, and shuts down the
// worker-local stall breaker.
func (prober *WorkerProber) Close() error {
	err := prober.service.CloseGraphProbes()
	prober.breaker.Shutdown()
	return err
}
