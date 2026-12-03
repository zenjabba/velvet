package generatedassets

// Remote generation: still thumbnails, hover previews and scrubber sprites made
// on a remote worker's device (internal/remotetranscode) by this package's own
// generators. The server plans the worker's devices before its own executors
// and sends a structured job, never FFmpeg arguments: the worker builds the
// commands itself, against its loopback relay of the one source file the job
// may read, and returns the one output file. Run validates and publishes that
// file as it would a local one.
//
// A remote failure falls through to the next executor (this host's), before
// anything is published, except a source the decoder reports damaged or
// undecodable: every executor would decode the same bytes, so the job fails
// without reading them again here.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
	"github.com/Velvet-Project/velvet-server/internal/stereopreview"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
)

// RemoteAssetTypes are the asset types a worker can make.
var RemoteAssetTypes = []string{"thumbnail", string(storage.SeekAssetPreview),
	string(storage.SeekAssetStereoPreview), string(storage.SeekAssetSprite)}

// RemoteDevice is a worker's device that may take a generation job.
type RemoteDevice struct {
	Worker string
	// Backend is an hwgraph backend, or "software".
	Backend string
	// Selector is the device's runtime selector on the worker; "" for software.
	Selector string
	// DeviceID is the worker's ID of the device; "" for software.
	DeviceID string
}

// Software reports whether the device is the worker's CPU.
func (device RemoteDevice) Software() bool {
	return device.Backend == string(hwgraph.Software)
}

// Key is the device's key in this host's stall breaker and background
// budget: remote:<worker>:<selector>, the key playback uses for it, so one
// physical device is one key whichever backend opens it.
func (device RemoteDevice) Key() string {
	if device.Software() {
		return remotedevice.Selector(device.Worker, string(hwgraph.Software))
	}
	return hardwarestall.DeviceKey(device.Backend, remotedevice.Selector(device.Worker, device.Selector))
}

// RemoteGenerator sends generation jobs to remote workers.
type RemoteGenerator interface {
	// GenerationDevices lists the devices that may take a job of assetType
	// now, best first.
	GenerationDevices(assetType string) []RemoteDevice
	// Generate makes job's asset on device. input is the local source file,
	// which the worker may read for this job only; the one output file is
	// written to output. A failure the worker reports comes back as
	// RemoteFailure.
	Generate(ctx context.Context, device RemoteDevice, input, output string, job RemoteJob) error
}

// RemoteJob is what a worker needs to make one asset.
type RemoteJob struct {
	AssetType string       `json:"assetType"`
	Params    RemoteParams `json:"params"`
}

// RemoteParams are the generation parameters the remote asset types read.
type RemoteParams struct {
	Width           int64                  `json:"width"`
	Height          int64                  `json:"height"`
	TimestampMS     int64                  `json:"timestampMs,omitempty"`
	DurationMS      int64                  `json:"durationMs,omitempty"`
	IntervalMS      int64                  `json:"intervalMs,omitempty"`
	Columns         int64                  `json:"columns,omitempty"`
	Rows            int64                  `json:"rows,omitempty"`
	SegmentMS       int64                  `json:"segmentMs,omitempty"`
	SegmentStarts   []int64                `json:"segmentStarts,omitempty"`
	WindowedPreview bool                   `json:"windowedPreview,omitempty"`
	Presentation    transcode.Presentation `json:"presentation"`
	Derived2D       bool                   `json:"derived2D,omitempty"`
	Stereo          *stereopreview.Layout  `json:"stereo,omitempty"`
	Eye             string                 `json:"eye,omitempty"`
	PickFromMS      []int64                `json:"pickFromMs,omitempty"`
	PickDurationMS  int64                  `json:"pickDurationMs,omitempty"`
	NoUpscale       bool                   `json:"noUpscale,omitempty"`
	// Container and Codec are what the source's inspection recorded, so a
	// sprite's single-pass gate does not probe the source again.
	Container string `json:"container,omitempty"`
	Codec     string `json:"codec,omitempty"`
}

// errRemoteUnsupported marks a job no worker can make (a PNG still, or an
// asset type workers do not make). It is never sent.
var errRemoteUnsupported = errors.New("this job cannot run on a remote worker")

// errRemoteDeviceUnavailable is a worker's answer to a job for a device it
// no longer offers (paused after a stall, or failing its graph probe).
var errRemoteDeviceUnavailable = errors.New("the device is not available for this job")

// ErrRemoteUnread marks a remote failure before the worker read any of the
// source: a busy or refusing worker, or one that failed before it began. Run
// tries the job's next worker device after it; after any other remote
// failure, the worker read the source, and Run makes the asset on this host
// rather than have another worker read it again.
var ErrRemoteUnread = errors.New("the worker read none of the source")

// remoteJobFor is params' job for a worker, or errRemoteUnsupported.
func remoteJobFor(params GenerateThumbnailParams) (RemoteJob, error) {
	if !slices.Contains(RemoteAssetTypes, params.AssetType) || params.Format != "" || params.Crop != nil ||
		params.Square {
		return RemoteJob{}, errRemoteUnsupported
	}
	return RemoteJob{AssetType: params.AssetType, Params: RemoteParams{
		Width: params.Width, Height: params.Height, TimestampMS: params.TimestampMS, DurationMS: params.DurationMS,
		IntervalMS: params.IntervalMS, Columns: params.Columns, Rows: params.Rows, SegmentMS: params.SegmentMS,
		SegmentStarts: slices.Clone(params.SegmentStarts), WindowedPreview: params.WindowedPreview,
		Presentation: params.Presentation, Derived2D: params.Derived2D, Stereo: params.Stereo, Eye: params.Eye,
		PickFromMS: slices.Clone(params.PickFromMS), PickDurationMS: params.PickDurationMS, NoUpscale: params.NoUpscale,
		Container: params.inspected.Container, Codec: params.inspected.Codec,
	}}, nil
}

const (
	maxRemoteDimension = 16384
	maxRemoteTiles     = 64
	maxRemoteListItems = 256
	// maxRemoteSheetPixels bounds a sprite sheet, and with it the frames
	// its pass keeps in the worker's job directory (storage allows 32 Mpx).
	maxRemoteSheetPixels = 64_000_000
	maxRemoteMS          = int64(31 * 24 * time.Hour / time.Millisecond)
)

var remoteTokenPattern = regexp.MustCompile(`^[a-z0-9_.,-]{0,64}$`)

// Validate checks a job a worker received.
func (job RemoteJob) Validate() error {
	_, err := job.generationParams()
	return err
}

// generationParams is the worker's side of remoteJobFor: the job's
// parameters, bounded. The server is authenticated, so the bounds only keep a
// mistaken job from asking the worker for absurd work.
func (job RemoteJob) generationParams() (GenerateThumbnailParams, error) {
	if !slices.Contains(RemoteAssetTypes, job.AssetType) {
		return GenerateThumbnailParams{}, fmt.Errorf("asset type %q is not made remotely", job.AssetType)
	}
	params := job.Params
	for _, dimension := range []int64{params.Width, params.Height} {
		if dimension < 0 || dimension > maxRemoteDimension {
			return GenerateThumbnailParams{}, fmt.Errorf("dimension %d is out of range", dimension)
		}
	}
	for _, tiles := range []int64{params.Columns, params.Rows} {
		if tiles < 0 || tiles > maxRemoteTiles {
			return GenerateThumbnailParams{}, fmt.Errorf("tile count %d is out of range", tiles)
		}
	}
	if sheetWidth, sheetHeight := params.Width*max(params.Columns, 1), params.Height*max(params.Rows, 1); sheetWidth > maxRemoteDimension ||
		sheetHeight > maxRemoteDimension || sheetWidth*sheetHeight > maxRemoteSheetPixels {
		return GenerateThumbnailParams{}, fmt.Errorf("a %dx%d output is too large", sheetWidth, sheetHeight)
	}
	if len(params.SegmentStarts) > maxRemoteListItems || len(params.PickFromMS) > maxRemoteListItems {
		return GenerateThumbnailParams{}, errors.New("too many segments or cover candidates")
	}
	times := []int64{params.TimestampMS, params.DurationMS, params.IntervalMS, params.SegmentMS, params.PickDurationMS}
	times = append(append(times, params.SegmentStarts...), params.PickFromMS...)
	for _, value := range times {
		if value < 0 || value > maxRemoteMS {
			return GenerateThumbnailParams{}, fmt.Errorf("time %d ms is out of range", value)
		}
	}
	for _, token := range []string{params.Eye, params.Container, params.Codec} {
		if !remoteTokenPattern.MatchString(token) {
			return GenerateThumbnailParams{}, fmt.Errorf("token %q is not allowed", token)
		}
	}
	generation := GenerateThumbnailParams{AssetType: job.AssetType, Width: params.Width, Height: params.Height,
		TimestampMS: params.TimestampMS, DurationMS: params.DurationMS, IntervalMS: params.IntervalMS,
		Columns: params.Columns, Rows: params.Rows, SegmentMS: params.SegmentMS,
		SegmentStarts: slices.Clone(params.SegmentStarts), WindowedPreview: params.WindowedPreview,
		Presentation: params.Presentation, Derived2D: params.Derived2D, Stereo: params.Stereo, Eye: params.Eye,
		PickFromMS: slices.Clone(params.PickFromMS), PickDurationMS: params.PickDurationMS, NoUpscale: params.NoUpscale}
	generation.inspected = storage.InspectedVideo{Container: params.Container, Codec: params.Codec}
	return generation, nil
}

// Failure classes a worker reports, for RemoteFailure.
const (
	RemoteFailureDamaged     = "media_damaged"
	RemoteFailureUndecodable = "media_undecodable"
	RemoteFailureStalled     = "hardware_decode_stalled"
	RemoteFailureUnsupported = "hardware_unsupported"
	RemoteFailureUnavailable = "device_unavailable"
	RemoteFailureInvalid     = "invalid_output"
)

// RemoteFailureClass is how a worker reports err.
func RemoteFailureClass(err error) string {
	switch {
	case errors.Is(err, errMediaDamaged):
		return RemoteFailureDamaged
	case errors.Is(err, errMediaUndecodable):
		return RemoteFailureUndecodable
	case errors.Is(err, errHardwareDecodeStalled):
		return RemoteFailureStalled
	case errors.Is(err, errHardwareUnsupported):
		return RemoteFailureUnsupported
	case errors.Is(err, errRemoteDeviceUnavailable):
		return RemoteFailureUnavailable
	case errors.Is(err, ErrInvalidOutput):
		return RemoteFailureInvalid
	}
	return ""
}

// RemoteFailure is a failure a worker reported, as Run judges it. A damaged
// or undecodable source ends the job; anything else, its output failing the
// worker's validation included, lets the next executor run.
func RemoteFailure(class, message string) error {
	cause := errors.New(message)
	switch class {
	case RemoteFailureDamaged:
		return fmt.Errorf("%w: %w", errMediaDamaged, cause)
	case RemoteFailureUndecodable:
		return fmt.Errorf("%w: %w", errMediaUndecodable, cause)
	case RemoteFailureStalled:
		return fmt.Errorf("%w: %w", errHardwareDecodeStalled, cause)
	case RemoteFailureUnsupported:
		return fmt.Errorf("%w: %w", errHardwareUnsupported, cause)
	}
	return cause
}

// remoteGenerator makes an asset on a worker's device.
type remoteGenerator struct {
	transport RemoteGenerator
	device    RemoteDevice
}

func (generator remoteGenerator) Generate(ctx context.Context, input, output string, params GenerateThumbnailParams) error {
	job, err := remoteJobFor(params)
	if err != nil {
		return err
	}
	started := time.Now()
	slog.Info("generating asset on a remote worker", "asset_id", params.assetID, "asset_type", params.AssetType,
		"worker", generator.device.Worker, "executor", generator.device.Backend)
	err = generator.transport.Generate(ctx, generator.device, input, output, job)
	if class := RemoteFailureClass(err); class == RemoteFailureDamaged || class == RemoteFailureUndecodable {
		// The job ends on the worker's word, without a decode here (which
		// would read the source again): this line is what traces a wrong
		// call back to the worker that made it.
		slog.Warn("a remote worker classified the source as damaged; the job ends without a decode on this host",
			"asset_id", params.assetID, "asset_type", params.AssetType, "worker", generator.device.Worker,
			"executor", generator.device.Backend, "class", class, "error", err)
		return err
	}
	if err != nil {
		slog.Warn("remote asset generation failed", "asset_id", params.assetID, "asset_type", params.AssetType,
			"worker", generator.device.Worker, "executor", generator.device.Backend, "error", err)
		return err
	}
	slog.Info("generated asset on a remote worker", "asset_id", params.assetID, "asset_type", params.AssetType,
		"worker", generator.device.Worker, "executor", generator.device.Backend,
		"duration_ms", time.Since(started).Milliseconds())
	return nil
}

// remoteSlot holds the service's RemoteGenerator.
type remoteSlot struct {
	current atomic.Pointer[remoteBinding]
}

type remoteBinding struct {
	generator RemoteGenerator
}

// SetRemote sends later jobs' remote work to remote; nil runs everything on
// this host. The application sets it once the remote pool, which needs this
// service's graph build, exists.
func (service *Service) SetRemote(remote RemoteGenerator) {
	service.remote.current.Store(&remoteBinding{generator: remote})
}

func (service *Service) remoteTransport() RemoteGenerator {
	if binding := service.remote.current.Load(); binding != nil {
		return binding.generator
	}
	return nil
}

// remoteExecutor reports whether executor runs on a worker.
func remoteExecutor(executor PlannedExecutor) (remoteGenerator, bool) {
	generator, ok := executor.Generator.(remoteGenerator)
	return generator, ok
}

// remoteExecutors are the worker devices planned before this host's own
// executors: none without workers, for a job no worker can make, for backlog
// work the preview policy keeps in software here, or (for a worker's GPU) for
// a source the device rules keep off every GPU or a device this host's
// breaker has paused.
func (service *Service) remoteExecutors(ctx context.Context, params GenerateThumbnailParams) []PlannedExecutor {
	transport := service.remoteTransport()
	if transport == nil || softwareDecodeOnly(ctx) {
		return nil
	}
	if job, err := remoteJobFor(params); err != nil || job.Validate() != nil {
		return nil
	}
	pin := service.config.BackgroundDevice
	gpus := pin.Backend == "" && ctx.Value(heavyPermitKey{}) != true && !service.hardwareDecode.fileExcluded(ctx)
	var executors []PlannedExecutor
	for _, device := range transport.GenerationDevices(params.AssetType) {
		if !device.Software() && (!gpus || service.hardwareDecode.open(device.Key())) {
			continue
		}
		deviceID := device.DeviceID
		if deviceID == "" {
			deviceID = "default"
		}
		executors = append(executors, PlannedExecutor{Name: "remote-" + device.Backend,
			CapabilityKey: "remote:" + device.Worker + ":" + device.Backend + ":" + deviceID + ":" +
				params.AssetType + ":ffmpeg",
			Generator: remoteGenerator{transport: transport, device: device}})
	}
	return executors
}

// GenerationDevice is a device of this host and the remote asset types whose
// graphs passed on it.
type GenerationDevice struct {
	Backend, Selector, DeviceID string
	AssetTypes                  []string
}

// GenerationDevices lists, for a worker's capabilities, each device of this
// host that is allowed, not paused by a stall, and passed the graph of at
// least one remote asset type, best first. A graph not yet probed has not
// passed.
func (service *Service) GenerationDevices(ctx context.Context) []GenerationDevice {
	devices := slices.Clone(service.sensedDevices(ctx))
	slices.SortStableFunc(devices, func(left, right Capability) int {
		return hwgraph.Rank(hwgraph.BackgroundOrder, hwgraph.Backend(left.Backend)) -
			hwgraph.Rank(hwgraph.BackgroundOrder, hwgraph.Backend(right.Backend))
	})
	var result []GenerationDevice
	for _, capability := range devices {
		backend := hwgraph.Backend(capability.Backend)
		if hwgraph.HWAccel(backend) == "" || (deviceNeedsSelector(backend) && capability.RuntimeSelector == "") ||
			!hwgraph.Allowed(service.config.HardwareDevices, backend, capability.RuntimeSelector) ||
			service.hardwareDecode.open(hardwarestall.DeviceKey(capability.Backend, capability.RuntimeSelector)) {
			continue
		}
		var assetTypes []string
		for _, assetType := range RemoteAssetTypes {
			operation, _ := assetGraphOperation(assetType)
			if result, known := service.graphProbeResult(capability, operation); known && result.Passed {
				assetTypes = append(assetTypes, assetType)
			}
		}
		if len(assetTypes) > 0 {
			result = append(result, GenerationDevice{Backend: capability.Backend, Selector: capability.RuntimeSelector,
				DeviceID: capability.DeviceID, AssetTypes: assetTypes})
		}
	}
	return result
}

// GenerateRemoteJob makes job's asset on this host (a worker) with backend's
// device at selector, or in software, reading input and writing output, and
// validates the output as Run would. input is mediaexec.RemoteSourceInput
// under a context from mediaexec.WithRemoteSource.
func (service *Service) GenerateRemoteJob(ctx context.Context, backend, selector, input, output string,
	job RemoteJob) error {
	params, err := job.generationParams()
	if err != nil {
		return err
	}
	generator, err := service.remoteJobGenerator(ctx, job.AssetType, backend, selector)
	if err != nil {
		return err
	}
	if err = generator.Generate(ctx, input, output, params); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if recipe, ok := seekRuntimeRecipes[job.AssetType]; ok {
		err = recipe.Validate(service, ctx, output, params)
	} else {
		err = validateThumbnail(output, params)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidOutput, err)
	}
	return nil
}

// remoteJobGenerator is the generator a worker runs a job of assetType with:
// software, or the device GenerationDevices offers for it.
func (service *Service) remoteJobGenerator(ctx context.Context, assetType, backend, selector string) (Generator, error) {
	if backend == string(hwgraph.Software) {
		return service.clip, nil
	}
	for _, device := range service.GenerationDevices(ctx) {
		if device.Backend != backend || device.Selector != selector || !slices.Contains(device.AssetTypes, assetType) {
			continue
		}
		generator := ffmpegGenerator{path: service.config.FFmpegPath, probePath: service.config.FFprobePath,
			hwaccel: hwgraph.HWAccel(hwgraph.Backend(backend)), device: selector,
			decode: &service.hardwareDecode, gate: &service.hardwareDecode, build: service.graphBuild()}
		return generator, nil
	}
	return nil, fmt.Errorf("%w: %s %s for %s", errRemoteDeviceUnavailable, backend, selector, assetType)
}
