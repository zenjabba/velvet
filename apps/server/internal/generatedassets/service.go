package generatedassets

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Velvet-Project/velvet-server/internal/sourceroot"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/assetstore"
	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/stereopreview"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
	"github.com/disintegration/imaging"
)

type Repository interface {
	ClaimGeneratedAsset(context.Context, string, string) (storage.GeneratedAssetWork, error)
	StartGeneratedAssetAttempt(context.Context, string, string, string, string) error
	FailGeneratedAssetAttempt(context.Context, string, string, string, string) error
	CompleteGeneratedAsset(context.Context, string, string, string, string, int64) (storage.GeneratedAsset, error)
	CompleteGeneratedAssetWithFingerprints(context.Context, string, string, string, string, int64, string,
		[]storage.MediaFingerprintInput) (storage.GeneratedAsset, error)
	CompleteGeneratedAssetWithImageTone(context.Context, string, string, string, string, int64,
		string) (storage.GeneratedAsset, error)
	FailGeneratedAsset(context.Context, string, string, string, string) error
	CancelGeneratedAsset(context.Context, string, string) error
}

type Config struct {
	BackgroundBudget                                     *BackgroundBudget
	AssetStore                                           *assetstore.Store
	FFmpegPath, FFprobePath, PersistentRoot, RuntimeRoot string
	Timeout                                              time.Duration
	FingerprintTimeout                                   time.Duration
	SeekTimeout                                          time.Duration
	TranscodeTimeout                                     time.Duration
	// HardwareDecodeStallTimeout bounds one hardware pHash frame grab with a
	// fast seek, sprite tile, preview or thumbnail decode; zero is
	// config.DefaultHardwareDecodeStallTimeout.
	HardwareDecodeStallTimeout time.Duration
	// FingerprintSlowSeekBudget bounds the software accurate-seek fallback of
	// one pHash (see slowSeekFallback); zero is
	// config.DefaultFingerprintSlowSeekBudget.
	FingerprintSlowSeekBudget time.Duration
	// FingerprintNormalPriority runs software pHash frame grabs at normal CPU
	// priority; the zero value runs them at nice 19 (see priority.go).
	FingerprintNormalPriority bool
	// HardwareStall is the process's stall breaker, shared with playback. Nil
	// gives the service a breaker of its own.
	HardwareStall *hardwarestall.Breaker
	// HardwareDevices, when set, is the explicit list of GPU devices the
	// server may use (VELVET_HARDWARE_DEVICES); empty allows every sensed one.
	HardwareDevices []hwgraph.DeviceSelector
	// BackgroundDevice pins background decodes (generated assets and
	// fingerprints) to one device, or to software, while playback still
	// prefers the strongest healthy encoder (VELVET_BACKGROUND_HARDWARE_DEVICE).
	// The zero value pins nothing.
	BackgroundDevice hwgraph.DeviceSelector
	// HardwareVerification is for verification harnesses only (stashparity,
	// the smoke harness): background decodes use an allowed, healthy GPU
	// without the measured speed rule, so the GPU path itself is exercised.
	// No environment variable sets it. Every hardware pHash is still
	// confirmed in software on its own source.
	HardwareVerification bool
	// Remote, when set, sends still thumbnails, hover previews and scrubber
	// sprites to remote workers' devices before this host's executors (see
	// remote.go). Nil runs everything here.
	Remote RemoteGenerator
}
type Service struct {
	repository Repository
	config     Config
	planner    Planner
	clip       Generator
	// remote is the remote workers' transport, Config.Remote until SetRemote.
	remote remoteSlot

	// hardwareDecode sends decodes to software for a cooldown after a
	// hardware decode stalled (see hardware_decode.go).
	hardwareDecode hardwareDecodeBreaker

	// graphs proves each operation's graph per device and FFmpeg build (see
	// graph_probe.go); nil trusts every graph, as a service built for tests
	// does.
	graphs *graphProber
}

type GenerateThumbnailParams struct {
	AssetType                              string
	Width, Height, TimestampMS, DurationMS int64
	IntervalMS, Columns, Rows              int64
	SegmentMS                              int64
	SegmentStarts                          []int64
	WindowedPreview                        bool
	firstSegment, lastSegment              int
	SpriteAssetID                          string
	Bitrate                                int64
	ProbeDurationMS                        int64
	StreamPlan                             transcode.Plan
	Presentation                           transcode.Presentation
	Derived2D                              bool
	// Stereo is a stereo preview's crop plan.
	Stereo *stereopreview.Layout
	// Eye is the stereo half a seek video keeps (storage.SeekVideoEye).
	Eye string
	// PickFromMS and PickDurationMS are a last-resort scene cover's
	// candidates: the best of them is kept (generatePickedFrame).
	PickFromMS     []int64
	PickDurationMS int64
	// Format is a still thumbnail's encoding: "" is JPEG, storage.
	// ThumbnailFormatPNG a PNG that keeps the source's alpha. NoUpscale keeps
	// a source smaller than the box at its own size.
	Format    string
	NoUpscale bool
	// Crop cuts a PNG still from a box of its source first, and Square pads
	// it to a square with transparent margins (a studio mark).
	Crop   *storage.ImageCrop
	Square bool
	// stashSource is the pHash source Run probed before any attempt, so a
	// slow probe never counts as one; nil makes the generator probe.
	stashSource *stashPHashSource
	// inspected is what the source blob's completed media inspection
	// recorded (a sprite's claim reads it), so a sprite's single-pass gate
	// knows the codec without probing the file again. assetID
	// and blobID name the job's asset and source in the gate's log line.
	inspected       storage.InspectedVideo
	assetID, blobID string
	// fingerprintBudget bounds a pHash of a source without the
	// thread-variance check; the job's own deadline leaves VR sources room
	// for the check.
	fingerprintBudget time.Duration
	// slowSeekBudget bounds the pHash's software accurate-seek fallback;
	// zero is config.DefaultFingerprintSlowSeekBudget.
	slowSeekBudget time.Duration
	// fingerprintNormalPriority runs the pHash's software frame grabs at
	// normal priority instead of the lowest.
	fingerprintNormalPriority bool
	// capabilityProbe marks the planner's timed thumbnail probe. Its own
	// short deadline bounds it, so a hardware probe has no stall timer and
	// trips the breaker when that deadline kills it.
	capabilityProbe bool
	// devices is the service's device rule for a thumbnail or rendition
	// plan (Service.plannerDeviceRule): whether the planner may probe and
	// use a device, and why not. Nil allows every visible device.
	devices deviceRule
}

type Generator interface {
	Generate(context.Context, string, string, GenerateThumbnailParams) error
}

type PlannedExecutor struct {
	Name          string
	CapabilityKey string
	Generator     Generator
}

type ExecutionPlan struct {
	Executors    []PlannedExecutor
	Capabilities []Capability
}

type RunError struct {
	Code      string
	Retryable bool
	Cause     error
	// SoftwareRetry asks that the job's retry decode its pHash in software
	// only (WithSoftwareFingerprintRetry): a GPU attempt ended the attempt
	// rather than let the software executor run after it (see Run). In the
	// fingerprint lane the retry also takes a software fingerprint slot; the
	// backfill and interactive lanes keep their own limits and only switch
	// to a software-only plan.
	SoftwareRetry bool
	// Deferred asks that the job go back to the queue without spending its
	// attempt.
	Deferred bool
}

func (err *RunError) Error() string {
	if err.Cause == nil {
		return err.Code
	}
	return fmt.Sprintf("%s: %v", err.Code, err.Cause)
}

func (err *RunError) Unwrap() error { return err.Cause }

func IsRetryable(err error) bool {
	var runError *RunError
	return errors.As(err, &runError) && runError.Retryable
}

type Planner interface {
	Plan(context.Context, string, GenerateThumbnailParams) (ExecutionPlan, error)
	Capabilities(context.Context) ([]Capability, error)
	RecordResult(string, bool)
}

var ErrInvalidOutput = errors.New("generated media output is invalid")

const (
	// perceptualFingerprintVersion is the generator version of the one pHash
	// recipe this generator computes, stash-v0.32.0-exact-v1. A fingerprint
	// asset of any other generator version, including the superseded
	// stash-video-phash-v1, fails before decoding instead of labeling these
	// values with another recipe's version.
	perceptualFingerprintVersion = "stash-video-phash-v2"
	seekHeatmapVersion           = "seek-heatmap-v1"
	defaultTranscodeTimeout      = 6 * time.Hour
	defaultFingerprintTimeout    = 10 * time.Minute
	defaultSeekTimeout           = 4 * time.Minute
	sourceDigestTimeout          = 4 * time.Minute
)

type ffmpegGenerator struct {
	path    string
	hwaccel string
	device  string
	// probePath lets a hardware decode read its source's layout.
	probePath string
	// onStall, set on a background plan's hardware generator, is told when
	// one of its decodes stalls: it demotes that device's
	// speed measurements for the plan's operation.
	onStall func()
	// decode, when set, bounds this generator's hardware pHash frame grabs
	// and sends them to software while it is open.
	decode *hardwareDecodeBreaker
	// gate, when set on a hardware generator whose runs are not watched (a
	// packaged rendition), is the breaker whose GPU quarantine list it obeys
	// at launch (launchRefused).
	gate *hardwareDecodeBreaker
	// normalPriority runs this generator's software pHash frame grabs at
	// normal priority; by default they run at the lowest CPU priority, so
	// they yield to playback and everything else.
	normalPriority bool
	// fallback, when set, bounds the software accurate-seek fallback of the
	// pHash this generator is computing.
	fallback *slowSeekFallback
	// build is what this host's FFmpeg offers, so a graph whose GPU filter is
	// missing scales on the CPU instead; nil is an unknown build (see
	// hwgraph.AnyBuild), proven or disproven by the graph's probe.
	build *hwgraph.Build
	// source is what is known of the input: its codec (ARM's named decoder),
	// pixel format (a 10-bit surface's download) and size.
	source hwgraph.Source
	// encodeMode is the hardware encoder mode this generator's encodes use
	// (hwgraph.EncodeModes): the one its device's playback transcode probe
	// proved, or the one a probe is trying; "" is the encoder's defaults.
	encodeMode string
}

// withEncodeMode is the generator encoding in mode (hwgraph.EncodeModes).
func (generator ffmpegGenerator) withEncodeMode(mode string) ffmpegGenerator {
	generator.encodeMode = mode
	return generator
}

// graph is operation's graph on this generator's backend and device, from
// the one backend graph table (hwgraph).
func (generator ffmpegGenerator) graph(operation hwgraph.Operation) hwgraph.Graph {
	build := hwgraph.AnyBuild
	if generator.build != nil {
		build = *generator.build
	}
	return hwgraph.Plan(hwgraph.ForHWAccel(generator.hwaccel), generator.device, operation, build, generator.source)
}

// withSourceLayout is the generator with layout as its source. A hardware
// generator that keeps frames on the GPU, or decodes with a named decoder,
// needs it; an unreadable layout is kept unknown.
func (generator ffmpegGenerator) withSourceLayout(layout videoLayout) ffmpegGenerator {
	generator.source = hwgraph.Source{Codec: layout.codec, PixelFormat: layout.pixelFormat,
		Width: int64(layout.width), Height: int64(layout.height)}
	return generator
}

// checkHardwareSource probes a hardware generator's source and fails with
// errHardwareUnsupported when the backend's decoder is not trusted with it,
// so the software executor runs instead; otherwise it returns the generator
// with the source's layout. A software generator, or one without FFprobe,
// is returned as it is.
func (generator ffmpegGenerator) checkHardwareSource(ctx context.Context, input string) (ffmpegGenerator, error) {
	if generator.hwaccel == "" || generator.probePath == "" {
		return generator, nil
	}
	layout := probeVideoLayout(ctx, generator.probePath, input)
	if !hwgraph.DecodesSource(hwgraph.ForHWAccel(generator.hwaccel), layout.codec, layout.profile, layout.width, layout.height) {
		return generator, fmt.Errorf("%w: %s %s", errHardwareUnsupported, layout.codec, layout.profile)
	}
	return generator.withSourceLayout(layout), nil
}

type seekRuntimeRecipe struct {
	TemporaryPattern string
	Generate         func(ffmpegGenerator, context.Context, string, string, GenerateThumbnailParams) error
	Validate         func(*Service, context.Context, string, GenerateThumbnailParams) error
}

var seekRuntimeRecipes = map[string]seekRuntimeRecipe{
	string(storage.SeekAssetPreview): {TemporaryPattern: "preview-*.mp4",
		Validate: func(service *Service, ctx context.Context, path string, params GenerateThumbnailParams) error {
			if len(params.SegmentStarts) > 0 {
				return validateSegmentedPreview(ctx, path, params, service.config.FFprobePath)
			}
			return validateClip(ctx, path, params, service.config.FFprobePath)
		}},
	string(storage.SeekAssetStereoPreview): {TemporaryPattern: "preview-stereo-*.mp4",
		Generate: func(generator ffmpegGenerator, ctx context.Context, input, output string, params GenerateThumbnailParams) error {
			return generator.generateStereoPreview(ctx, input, output, params)
		}, Validate: func(service *Service, ctx context.Context, path string, params GenerateThumbnailParams) error {
			return validateStereoPreview(ctx, path, params, service.config.FFprobePath)
		}},
	string(storage.SeekAssetSprite): {TemporaryPattern: "sprite-*.jpg",
		Generate: func(generator ffmpegGenerator, ctx context.Context, input, output string, params GenerateThumbnailParams) error {
			return generator.generateSprite(ctx, input, output, params)
		}, Validate: func(_ *Service, _ context.Context, path string, params GenerateThumbnailParams) error {
			return validateSprite(path, params)
		}},
	string(storage.SeekAssetVTT): {TemporaryPattern: "seek-*.vtt",
		Generate: func(_ ffmpegGenerator, _ context.Context, _, output string, params GenerateThumbnailParams) error {
			return generateVTT(output, params)
		}, Validate: func(_ *Service, _ context.Context, path string, params GenerateThumbnailParams) error {
			return validateVTT(path, params)
		}},
	string(storage.SeekAssetFingerprint): {TemporaryPattern: "stash-video-phash-*.json",
		Generate: func(generator ffmpegGenerator, ctx context.Context, input, output string, params GenerateThumbnailParams) error {
			return generator.generateFingerprint(ctx, input, output, params)
		}, Validate: func(_ *Service, _ context.Context, path string, _ GenerateThumbnailParams) error {
			return validateFingerprint(path)
		}},
	string(storage.SeekAssetHeatmap): {TemporaryPattern: "heatmap-*.json",
		Generate: func(generator ffmpegGenerator, ctx context.Context, input, output string, params GenerateThumbnailParams) error {
			return generator.generateHeatmap(ctx, input, output, params)
		}, Validate: func(_ *Service, _ context.Context, path string, _ GenerateThumbnailParams) error {
			return validateHeatmap(path)
		}},
}

func New(repository Repository, config Config) *Service {
	planner := newFFmpegPlanner(config.FFmpegPath, config.FFprobePath)
	configuredAMFAdapters = nil
	for _, selector := range config.HardwareDevices {
		if selector.Backend == hwgraph.AMF && selector.Selector != "" && selector.Selector != "0" {
			configuredAMFAdapters = append(configuredAMFAdapters, selector.Selector)
		}
	}
	service := NewWithPlanner(repository, config, planner)
	planner.decode = &service.hardwareDecode
	// A packaged rendition encodes in the mode its device's playback
	// transcode probe proved, as live playback does.
	planner.encodeMode = service.PlaybackEncodeMode
	service.clip = ffmpegGenerator{path: config.FFmpegPath, probePath: config.FFprobePath}
	scratch := config.RuntimeRoot
	if scratch != "" {
		scratch = filepath.Join(scratch, "graph-probes")
	}
	service.graphs = newGraphProber(config.FFmpegPath, config.FFprobePath, scratch)
	service.graphs.budget = config.BackgroundBudget
	if config.BackgroundBudget != nil {
		service.graphs.base = mediaexec.WithThreadLimit(service.graphs.base, mediaexec.BackgroundThreadCap)
	}
	// A file's stall that leaves its device running has the device's probe
	// run again, so a GPU that is failing after all still pauses.
	service.hardwareDecode.process().SetFileStallCheck(service.checkDeviceAfterFileStall)
	// A failing GPU with files kept off it is probed again after its
	// cooldown, so the quarantine list can say it has recovered.
	service.hardwareDecode.process().SetRecoveryCheck(service.checkDeviceRecovered)
	return service
}

func NewWithGenerator(repository Repository, config Config, generator Generator) *Service {
	service := NewWithPlanner(repository, config, staticPlanner{executors: []PlannedExecutor{{Name: "software", Generator: generator}}})
	service.clip = generator
	return service
}

func NewWithPlanner(repository Repository, config Config, planner Planner) *Service {
	if config.AssetStore == nil {
		config.AssetStore, _ = assetstore.New(context.Background(), config.PersistentRoot, assetstore.Config{})
	}
	service := &Service{repository: repository, config: config, planner: planner,
		clip: ffmpegGenerator{path: config.FFmpegPath, probePath: config.FFprobePath}}
	service.SetRemote(config.Remote)
	service.hardwareDecode.stallTimeout = config.HardwareDecodeStallTimeout
	service.hardwareDecode.shared = config.HardwareStall
	service.removeStaleSnapshots()
	return service
}

func (service *Service) Capabilities(ctx context.Context) ([]Capability, error) {
	return service.planner.Capabilities(ctx)
}

// SensedPlaybackEncoder is the strongest sensed playback encoder (see
// SensedPlaybackEncoders).
func (service *Service) SensedPlaybackEncoder(ctx context.Context) (Capability, bool, error) {
	encoders, err := service.SensedPlaybackEncoders(ctx)
	if err != nil || len(encoders) == 0 {
		return Capability{}, false, err
	}
	return encoders[0], true, nil
}

// SensedPlaybackEncoders is every sensed hardware playback encoder, one per
// visible device, strongest first (hwgraph.PlaybackOrder), that the
// configuration allows and whose playback transcode graph has not failed its
// probe on this FFmpeg build. A graph not yet probed counts (it is probed in
// the background), so playback never waits on a probe, except an encoder
// with several modes: it is offered once its probe has chosen the mode.
func (service *Service) SensedPlaybackEncoders(ctx context.Context) ([]Capability, error) {
	var sensed []Capability
	if sensor, ok := service.planner.(interface {
		SensedPlaybackEncoders(context.Context) ([]Capability, error)
	}); ok {
		encoders, err := sensor.SensedPlaybackEncoders(ctx)
		if err != nil {
			return nil, err
		}
		sensed = encoders
	} else if sensor, ok := service.planner.(interface {
		SensedPlaybackEncoder(context.Context) (Capability, bool, error)
	}); ok {
		encoder, found, err := sensor.SensedPlaybackEncoder(ctx)
		if err != nil || !found {
			return nil, err
		}
		sensed = []Capability{encoder}
	}
	encoders := make([]Capability, 0, len(sensed))
	for _, capability := range sensed {
		backend := hwgraph.Backend(capability.Backend)
		if !hwgraph.Allowed(service.config.HardwareDevices, backend, capability.RuntimeSelector) ||
			!hwgraph.EncodeVerified(backend, capability.RuntimeSelector) ||
			!service.graphProbePassed(ctx, capability, hwgraph.PlaybackTranscode, false) {
			continue
		}
		encoders = append(encoders, capability)
	}
	return encoders, nil
}

func (service *Service) RecordCapabilityResult(key string, succeeded bool) {
	service.planner.RecordResult(key, succeeded)
}

func (service *Service) Run(ctx context.Context, assetID, jobID string) (storage.GeneratedAsset, error) {
	requestContext := ctx
	if isBackgroundMedia(ctx) && service.config.BackgroundBudget != nil {
		ctx = context.WithValue(ctx, backgroundBudgetKey{}, service.config.BackgroundBudget)
	}
	work, err := service.repository.ClaimGeneratedAsset(ctx, assetID, jobID)
	if errors.Is(err, storage.ErrGeneratedAssetClaimDeferred) {
		// Its locks timed out behind a stalled enable: back to the queue with
		// no attempt spent.
		return storage.GeneratedAsset{}, &RunError{Code: "claim_deferred", Retryable: true, Deferred: true, Cause: err}
	}
	if errors.Is(err, storage.ErrGeneratedAssetNoReadableCopy) {
		// No usable copy anywhere: the claim recorded the wait. Retrying at
		// once would only spend the job's attempts; the sweep queues it again
		// once a copy is back.
		return storage.GeneratedAsset{}, &RunError{Code: "no_readable_copy", Retryable: false, Cause: err}
	}
	if errors.Is(err, storage.ErrGeneratedAssetSourceDisabled) {
		// It waits for its disabled source: not retried, no attempt spent, and
		// queued again when the source is enabled.
		return storage.GeneratedAsset{}, &RunError{Code: "source_disabled", Retryable: false, Cause: err}
	}
	if err != nil {
		return storage.GeneratedAsset{}, err
	}
	// Every decode of this job works on its blob: a GPU stall it explains
	// quarantines the file, and a quarantined file plans no GPU.
	ctx = hardwarestall.WithFile(ctx, hardwarestall.File{BlobID: work.Asset.BlobID})
	timeout := service.config.Timeout
	switch work.Asset.Type {
	case string(storage.SeekAssetFingerprint):
		timeout = service.config.FingerprintTimeout
		if timeout <= 0 {
			timeout = defaultFingerprintTimeout
		}
	case "transcoded_rendition":
		timeout = service.config.TranscodeTimeout
		if timeout <= 0 {
			timeout = defaultTranscodeTimeout
		}
	case "clip", string(storage.SeekAssetPreview), string(storage.SeekAssetStereoPreview), string(storage.SeekAssetSprite),
		string(storage.SeekAssetHeatmap):
		timeout = service.config.SeekTimeout
		if timeout <= 0 {
			timeout = defaultSeekTimeout
		}
	case string(storage.SeekAssetVideo):
		timeout = seekVideoTimeout(service.config.SeekTimeout, work.Asset.Parameters)
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	var params struct {
		Width, Height, TimestampMS, StartMS, DurationMS int64
		IntervalMS, Columns, Rows                       int64
		SpriteAssetID                                   string
		SegmentMS                                       int64   `json:"segmentMs"`
		SegmentStarts                                   []int64 `json:"segmentStarts"`
		PreviewWindow                                   string  `json:"previewWindow"`
		Bitrate, BitDepth                               int64
		StreamPlan                                      transcode.Plan
		Presentation                                    transcode.Presentation
		Derived2D                                       bool
		Stereo                                          *stereopreview.Layout `json:"stereo"`
		Eye                                             string                `json:"eye"`
		PickFromMS                                      []int64               `json:"pickFromMs"`
		PickDurationMS                                  int64                 `json:"pickDurationMs"`
		Format                                          string                `json:"format"`
		NoUpscale                                       bool                  `json:"noUpscale"`
		Crop                                            *storage.ImageCrop    `json:"crop"`
		Square                                          bool                  `json:"square"`
	}
	if err = json.Unmarshal(work.Asset.Parameters, &params); err != nil {
		return service.fail(ctx, work, jobID, "invalid_parameters", err, false)
	}
	if work.Asset.Type == string(storage.SeekAssetFingerprint) && !computesPHashRecipe(work.Asset.GeneratorVersion) {
		return service.fail(ctx, work, jobID, "invalid_parameters",
			fmt.Errorf("no generator computes pHash recipe %q", work.Asset.GeneratorVersion), false)
	}
	if work.Asset.Type == "clip" || work.Asset.Type == string(storage.SeekAssetPreview) {
		params.TimestampMS = params.StartMS
	}
	if work.Asset.Type == string(storage.SeekAssetSprite) {
		timeout = spriteGenerationTimeout(timeout, params.Columns, params.Rows)
	}
	if work.Asset.Type == "thumbnail" && len(params.PickFromMS) > 0 {
		// A picked cover grabs each candidate, and the fallback frame.
		timeout *= time.Duration(len(params.PickFromMS) + 1)
	}
	// A VR pHash decodes its samples twice (the thread-variance check), so
	// the job gets twice the fingerprint budget; every other pHash is held to
	// the budget itself (see generateFingerprint).
	fingerprintBudget := time.Duration(0)
	if work.Asset.Type == string(storage.SeekAssetFingerprint) {
		fingerprintBudget = timeout
		timeout *= 2
	}
	runContext, cancelRun := context.WithTimeout(ctx, timeout)
	defer cancelRun()
	ctx = runContext
	runtimeRoot := service.runtimeRoot()
	if err = os.MkdirAll(runtimeRoot, 0o750); err != nil {
		return service.fail(ctx, work, jobID, "runtime_storage_unavailable", err, true)
	}
	var lastErr error
	lastFailureCode, lastRetryable := "software_generation_failed", true
	// remoteRead is set once a worker failed this job after reading its
	// source: no other worker reads it again (ErrRemoteUnread).
	remoteRead := false
	// hardwareErr and hardwareCode are the last failed GPU attempt's, for the
	// software retry of a fingerprint (see the boundary below).
	var hardwareErr error
	hardwareCode := ""
	for _, location := range work.Locations {
		if err := ctx.Err(); err != nil {
			if work.Asset.Type == string(storage.SeekAssetFingerprint) && hardwareErr != nil &&
				requestContext.Err() == nil {
				return service.failForSoftwareRetry(ctx, work, jobID, hardwareCode, hardwareErr)
			}
			return service.cancel(work, jobID, err)
		}
		input, cleanupInput, pathErr := service.materializeMediaInput(ctx, location, runtimeRoot)
		if pathErr != nil {
			lastErr = pathErr
			lastFailureCode, lastRetryable = classifyGenerationFailure(pathErr)
			continue
		}
		if digestErr := verifyMediaInput(ctx, location, input, work.SourceSHA256); digestErr != nil {
			lastErr = digestErr
			lastFailureCode, lastRetryable = classifyGenerationFailure(digestErr)
			cleanupInput()
			continue
		}
		generationParams := GenerateThumbnailParams{AssetType: work.Asset.Type, Width: params.Width, Height: params.Height,
			TimestampMS: params.TimestampMS, DurationMS: params.DurationMS, IntervalMS: params.IntervalMS,
			Columns: params.Columns, Rows: params.Rows, SpriteAssetID: params.SpriteAssetID,
			SegmentMS: params.SegmentMS, SegmentStarts: params.SegmentStarts, WindowedPreview: params.PreviewWindow != ""}
		generationParams.Bitrate, generationParams.StreamPlan = params.Bitrate, params.StreamPlan
		generationParams.Presentation, generationParams.Derived2D = params.Presentation, params.Derived2D
		generationParams.Stereo = params.Stereo
		generationParams.Eye = params.Eye
		generationParams.inspected = work.Inspected
		generationParams.assetID, generationParams.blobID = work.Asset.ID, work.Asset.BlobID
		if work.Asset.Type == "thumbnail" {
			generationParams.PickFromMS, generationParams.PickDurationMS = params.PickFromMS, params.PickDurationMS
			generationParams.Format, generationParams.NoUpscale = params.Format, params.NoUpscale
			if params.Format == storage.ThumbnailFormatPNG {
				generationParams.Crop, generationParams.Square = params.Crop, params.Square
			}
		}
		generationParams.fingerprintBudget = fingerprintBudget
		generationParams.slowSeekBudget = service.config.FingerprintSlowSeekBudget
		generationParams.fingerprintNormalPriority = service.config.FingerprintNormalPriority ||
			(service.config.BackgroundBudget != nil && !isBackgroundMedia(ctx))
		// verifiedInput is true once input is a verified snapshot of the
		// cataloged blob rather than the mount.
		verifiedInput := false
		if work.Asset.Type == string(storage.SeekAssetFingerprint) && service.fingerprintProbePath() != "" {
			source, staged, probeErr := service.probeFingerprintSource(ctx, location, input, work.SourceSHA256)
			if probeErr != nil {
				lastErr = probeErr
				lastFailureCode, lastRetryable = classifyGenerationFailure(probeErr)
				if requestContext.Err() != nil {
					cleanupInput()
					return service.cancel(work, jobID, requestContext.Err())
				}
				cleanupInput()
				if errors.Is(probeErr, errMediaUndecodable) {
					return service.fail(ctx, work, jobID, lastFailureCode, probeErr, lastRetryable)
				}
				continue
			}
			generationParams.stashSource = &source
			if staged != nil {
				// FFprobe rejected the mount and accepted the verified
				// snapshot: hash the snapshot, the cataloged bytes, not the
				// mount that just failed. Same bytes, so the same Stash value.
				mountCleanup := cleanupInput
				input, verifiedInput = staged.input, true
				cleanupInput = func() {
					staged.cleanup()
					mountCleanup()
				}
			}
		}
		var plan ExecutionPlan
		var planErr error
		// candidate is the GPU a background decode's plan starts on; the
		// measured choice may still move the work to software (graph_speed.go).
		var candidate *backgroundCandidate
		// remote are the workers' devices this job tries first (remote.go).
		remote := service.remoteExecutors(ctx, generationParams)
		if work.Asset.Type == string(storage.SeekAssetVideo) || work.Asset.Type == string(storage.SeekAssetSprite) ||
			work.Asset.Type == string(storage.SeekAssetPreview) || work.Asset.Type == string(storage.SeekAssetStereoPreview) {
			plan, candidate = service.hardwareDecodePlanOn(ctx, work.Asset.Type)
			if len(remote) > 0 {
				// The measured choice times its decodes on this job's own
				// source here; with a worker first it would read the source
				// before the worker does, so this host's plan runs as planned.
				plan.Executors, candidate = append(remote, plan.Executors...), nil
			}
		} else if len(remote) > 0 {
			// A still thumbnail with a worker: the planner's timed probes
			// would decode this job's source here before the worker reads
			// it, so this host's fallback is software, unprobed.
			plan = ExecutionPlan{Executors: append(remote, PlannedExecutor{Name: "software",
				CapabilityKey: "software:default:" + work.Asset.Type + ":ffmpeg", Generator: service.clip})}
		} else if work.Asset.Type == string(storage.SeekAssetFingerprint) && softwareFingerprintRetry(requestContext) {
			// The retry of an attempt that ended after a GPU attempt: software
			// only, so it never spends its deadline on the GPU again.
			plan = ExecutionPlan{Executors: []PlannedExecutor{{Name: "software",
				CapabilityKey: "software:default:" + work.Asset.Type + ":ffmpeg", Generator: service.clip}}}
		} else if work.Asset.Type == string(storage.SeekAssetFingerprint) {
			plan, candidate = service.fingerprintPlanOn(ctx)
		} else if work.Asset.Type == "thumbnail" && generationParams.Format == storage.ThumbnailFormatPNG {
			// A PNG still (a provider studio logo) is a stored
			// image re-encoded with its alpha: no video is decoded, so no
			// GPU backend has work to take and every host runs it in
			// software.
			plan = ExecutionPlan{Executors: []PlannedExecutor{{Name: "software",
				CapabilityKey: "software:default:thumbnail-png:ffmpeg", Generator: service.clip}}}
		} else if work.Asset.Type != "transcoded_rendition" && work.Asset.Type != "thumbnail" && work.Asset.Type != "" {
			// A thumbnail goes through the planner, which skips the hardware
			// probe of any device paused after a stall (hardwareGenerator);
			// a hardware executor on a paused device fails before it starts
			// (runWatchedDecode), so software redoes it.
			plan = ExecutionPlan{Executors: []PlannedExecutor{{Name: "software",
				CapabilityKey: "software:default:" + work.Asset.Type + ":ffmpeg", Generator: service.clip}}}
		} else {
			// A thumbnail or rendition obeys the device rules every
			// background decode obeys, before the planner probes anything.
			planParams := generationParams
			planParams.devices = service.plannerDeviceRule(ctx, work.Asset.Type)
			plan, planErr = service.planner.Plan(ctx, input, planParams)
		}
		if planErr != nil || len(plan.Executors) == 0 {
			lastErr = planErr
			cleanupInput()
			continue
		}
		// cpuChosen is why a GPU-admitted pHash plan was moved to software by
		// its measured choice: the attempt ends for a retry in a software slot.
		var cpuChosen error
		if isBackgroundDecode(work.Asset.Type) && candidate != nil {
			var choice BackgroundChoice
			plan, choice = service.applyBackgroundChoice(ctx, work.Asset.Type, plan, candidate, input, generationParams)
			if !choice.GPU {
				cpuChosen = fmt.Errorf("%w: %s", errBackgroundOnCPU, choice.describe())
			}
		}
		if work.Asset.Type != "transcoded_rendition" {
			// Hardware decodes report stalls to the breaker. A rendition runs
			// for hours and encodes on the GPU too, so it is not watched.
			plan.Executors = service.watchHardwareDecodes(plan.Executors)
		}
		for _, executor := range plan.Executors {
			if requestContext.Err() != nil {
				cleanupInput()
				return service.cancel(work, jobID, requestContext.Err())
			}
			if work.Asset.Type == string(storage.SeekAssetFingerprint) && !decodesOnHardware(executor) &&
				(admittedToHardware(requestContext) || hardwareErr != nil) {
				// The one boundary between GPU and software pHash attempts, in
				// every fingerprint lane and ahead of the job's deadline: a job
				// whose GPU attempt failed, for any reason including the
				// deadline, never runs the software executor in the same
				// attempt, nor does one admitted to the GPU without a software
				// fingerprint slot (its plan chose software because hardware
				// decoding paused, even while the plan was built). The attempt
				// ends and the retry is software only, in a software slot in the
				// fingerprint lane. The software confirmation pass of a GPU
				// pHash is part of that GPU attempt, not this.
				cleanupInput()
				if hardwareErr == nil && cpuChosen != nil {
					return service.failForSoftwareRetry(ctx, work, jobID, "hardware_slower", cpuChosen)
				}
				return service.failForSoftwareRetry(ctx, work, jobID, hardwareCode, hardwareErr)
			}
			if ctx.Err() != nil {
				cleanupInput()
				return service.fail(ctx, work, jobID, "generation_timeout", ctx.Err(), true)
			}
			if _, fromWorker := remoteExecutor(executor); fromWorker && remoteRead {
				// A worker already read this source and failed: this host
				// makes the asset, so the source is read once more at most.
				continue
			}
			capabilityKey := executor.CapabilityKey
			if capabilityKey == "" {
				capabilityKey = capabilityKeyForExecutor(executor.Name)
			}
			releaseHeavy := func() {}
			if _, fromWorker := remoteExecutor(executor); !decodesOnHardware(executor) && !fromWorker {
				releaseHeavy, err = service.admitSoftwareFallback(ctx, jobID)
				if err != nil {
					cleanupInput()
					return storage.GeneratedAsset{}, backgroundDeferred(err)
				}
			}
			fingerprint := work.Asset.Type == string(storage.SeekAssetFingerprint)
			executorCtx, releaseExecutor, admitErr := backgroundExecutor(ctx, executor, fingerprint)
			if admitErr != nil {
				releaseHeavy()
				cleanupInput()
				if requestContext.Err() != nil {
					return service.cancel(work, jobID, requestContext.Err())
				}
				return storage.GeneratedAsset{}, backgroundDeferred(admitErr)
			}
			defer releaseExecutor()
			defer releaseHeavy()
			if err := service.repository.StartGeneratedAssetAttempt(ctx, work.Asset.ID, jobID, executor.Name, capabilityKey); err != nil {
				releaseExecutor()
				releaseHeavy()
				cleanupInput()
				return service.fail(ctx, work, jobID, "attempt_start_failed", err, false)
			}
			asset, runErr := service.generate(executorCtx, executor.Generator, work, jobID, location, input, generationParams)
			if runErr == nil {
				service.planner.RecordResult(executor.CapabilityKey, true)
				cleanupInput()
				return asset, nil
			}
			unread := errors.Is(runErr, ErrRemoteUnread)
			if _, fromWorker := remoteExecutor(executor); fromWorker && !unread {
				remoteRead = true
			}
			damaged := errors.Is(runErr, errMediaDamaged)
			// A damaged or unsupported source says nothing about the
			// executor's health, and a stall is the breaker's to judge. A
			// watched decode that ran into the job's deadline or a
			// cancellation is judged by the breaker too: its trip, if the
			// decode stalled, is not repeated as a device failure. A deferred
			// pHash is the source's slow fallback, not the executor's fault.
			watchedTimeout := work.Asset.Type != "transcoded_rendition" &&
				(errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled))
			if !damaged && !errors.Is(runErr, errHardwareUnsupported) && !errors.Is(runErr, errHardwareDecodeStalled) &&
				!watchedTimeout && !errors.Is(runErr, errFingerprintDeferred) && !errors.Is(runErr, errFallbackStarved) &&
				!unread {
				service.planner.RecordResult(executor.CapabilityKey, false)
			}
			lastErr = runErr
			lastFailureCode, lastRetryable = classifyGenerationFailure(runErr)
			if lastFailureCode == storage.FingerprintFallbackStarved &&
				work.FallbackStarvations+1 >= fallbackStarvationLimit {
				// The fast-seek pass left the fallback too little time in
				// this attempt and the ones before it: retrying on the short
				// ladder would never progress, so the pHash is deferred.
				lastErr = fmt.Errorf("%w: the accurate-seek fallback was starved %d attempts in a row; %w",
					errFingerprintDeferred, work.FallbackStarvations+1, runErr)
				lastFailureCode, lastRetryable = classifyGenerationFailure(lastErr)
			}
			if errors.Is(runErr, ErrInvalidOutput) {
				lastFailureCode, lastRetryable = "invalid_generated_output", false
			}
			if work.Asset.Type == string(storage.SeekAssetFingerprint) && contentInvalidCandidate(lastFailureCode) &&
				requestContext.Err() == nil && ctx.Err() == nil {
				// A decode failure or damage report (a frame grab or the
				// thread-variance check) proves the content invalid only when
				// it happens on a verified snapshot; seen on the mount alone it
				// may be a short or failed read.
				if verifiedInput {
					lastErr = confirmedContentFailure(runErr)
				} else {
					asset, retryErr := service.confirmContentFailure(executorCtx, executor.Generator, work, jobID, location, input,
						generationParams)
					if retryErr == nil {
						service.planner.RecordResult(executor.CapabilityKey, true)
						cleanupInput()
						return asset, nil
					}
					lastErr = retryErr
				}
				lastFailureCode, lastRetryable = classifyGenerationFailure(lastErr)
			}
			releaseExecutor()
			releaseHeavy()
			if requestContext.Err() != nil && (errors.Is(lastErr, context.Canceled) || errors.Is(lastErr, context.DeadlineExceeded)) {
				// Judged from the last error, the proof's when one ran, so a
				// cancel during the proof is a cancellation.
				cleanupInput()
				return service.cancel(work, jobID, lastErr)
			}
			if decodesOnHardware(executor) {
				hardwareErr, hardwareCode = lastErr, lastFailureCode
			}
			failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			attemptErr := service.repository.FailGeneratedAssetAttempt(failureCtx, work.Asset.ID, jobID,
				lastFailureCode, storage.GeneratedAssetFailureMessage(lastFailureCode))
			cancel()
			if attemptErr != nil {
				cleanupInput()
				return service.fail(ctx, work, jobID, "attempt_failure_unavailable", attemptErr, false)
			}
			if lastFailureCode == storage.FingerprintDeferredSlowSeek {
				// The software accurate-seek fallback ran past its budget. Any
				// executor or copy of these bytes would fall back the same way,
				// so the job ends now, without an immediate retry or a software
				// retry after a GPU attempt; the repair pass retries it after
				// a long backoff and the older pHash stays in use meanwhile.
				slog.Warn("deferred a pHash whose accurate-seek fallback ran past its budget", "asset_id", work.Asset.ID,
					"source_root", location.SourceRoot, "path", location.RelativePath, "detail", lastErr.Error())
				cleanupInput()
				return service.fail(ctx, work, jobID, lastFailureCode, lastErr, lastRetryable)
			}
			if lastFailureCode == storage.FingerprintFallbackStarved {
				// Too little of the job was left for the fallback. Another
				// executor or location would start later still, so the
				// attempt ends, retryable; storage counts the starved attempts
				// in a row (see fallbackStarvationLimit).
				cleanupInput()
				return service.fail(ctx, work, jobID, lastFailureCode, lastErr, lastRetryable)
			}
			if work.Asset.Type == string(storage.SeekAssetFingerprint) && errors.Is(lastErr, errHardwareDecodeStalled) {
				// The GPU stalled, or hardware decoding paused, during a
				// hardware pHash pass, in any lane. The attempt ends here
				// rather than going on to the software executor, and the job's
				// retry is admitted again, as software while hardware decoding
				// is paused.
				cleanupInput()
				return service.failForSoftwareRetry(ctx, work, jobID, lastFailureCode, lastErr)
			}
			if work.Asset.Type == string(storage.SeekAssetFingerprint) {
				damaged = lastFailureCode == "media_damaged"
			}
			if damaged || lastFailureCode == "media_undecodable" {
				// Every executor and every copy of these bytes would decode the
				// same damage, so the asset is skipped rather than retried.
				slog.Warn("skipped damaged media file", "asset_id", work.Asset.ID, "asset_type", work.Asset.Type,
					"source_root", location.SourceRoot, "path", location.RelativePath, "detail", lastErr.Error())
				cleanupInput()
				return service.fail(ctx, work, jobID, lastFailureCode, lastErr, lastRetryable)
			}
			// A hardware rendition or preview that fails validation is
			// retried in software, which decodes the same bytes differently.
			// So is anything a worker made: this host does not trust it.
			softwareRetries := work.Asset.Type == "transcoded_rendition" || work.Asset.Type == string(storage.SeekAssetPreview) ||
				work.Asset.Type == string(storage.SeekAssetStereoPreview) ||
				work.Asset.Type == string(storage.SeekAssetVideo)
			_, fromWorker := remoteExecutor(executor)
			if errors.Is(runErr, ErrInvalidOutput) && !fromWorker && (!softwareRetries || executor.Name == "software") {
				cleanupInput()
				return service.fail(ctx, work, jobID, lastFailureCode, runErr, lastRetryable)
			}
		}
		cleanupInput()
	}
	if work.Asset.Type == string(storage.SeekAssetFingerprint) && hardwareErr != nil && requestContext.Err() == nil {
		// A GPU attempt failed and no software executor ran after it.
		return service.failForSoftwareRetry(ctx, work, jobID, hardwareCode, hardwareErr)
	}
	return service.fail(ctx, work, jobID, lastFailureCode, lastErr, lastRetryable)
}

// probeFingerprintSource probes a pHash source with Stash's FFprobe call
// before any executor attempt, within the job's remaining time, so a slow or
// unavailable source never counts as a generation attempt. An FFprobe
// rejection counts against the content only when it reproduces on a verified
// snapshot (prepareReproduction); otherwise it is an operational failure.
// When the snapshot probes fine it is returned, still staged, so the pHash is
// computed from it; the caller cleans it up.
func (service *Service) probeFingerprintSource(ctx context.Context, location storage.InspectionLocation, input,
	sourceSHA256 string) (stashPHashSource, *sourceReproduction, error) {
	probePath := service.fingerprintProbePath()
	source, err := probeStashPHashSource(ctx, probePath, input)
	if err == nil || !errors.Is(err, errStashProbeRejected) {
		return source, nil, err
	}
	reproduction, err := service.prepareReproduction(ctx, location, input, sourceSHA256)
	if err != nil {
		return stashPHashSource{}, nil, err
	}
	source, err = probeStashPHashSource(ctx, probePath, reproduction.input)
	if err == nil {
		return source, &reproduction, nil
	}
	reproduction.cleanup()
	if !errors.Is(err, errStashProbeRejected) {
		return stashPHashSource{}, nil, err
	}
	return stashPHashSource{}, nil, fmt.Errorf("%w: %w", errMediaUndecodable, err)
}

// errSourceUnproven marks a source whose bytes could not be proven to be the
// cataloged blob: a read failed somewhere in it, or its SHA-256 differs. It
// says nothing about the content, so it is a repairable operational failure.
var errSourceUnproven = errors.New("pHash source could not be proven intact")

// openSourceForProof opens a source to prove it intact. Tests replace it to
// inject read faults.
var openSourceForProof = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// sourceReproduction is the verified snapshot a failure is reproduced on,
// and its cleanup.
type sourceReproduction struct {
	input   string
	cleanup func()
}

// prepareReproduction proves a source intact before a probe or decode
// failure may count against its content: every byte must read without
// error and hash to the cataloged blob's SHA-256, and the failure is then
// reproduced on the verified snapshot taken during that read
// (stageVerifiedSnapshot), which no mount problem can reach. There is no
// reproduction on the mount: what FFprobe or FFmpeg reads there was never
// proven to be the hashed bytes, so a source that cannot be staged, of any
// size, stays errSourceUnproven.
func (service *Service) prepareReproduction(ctx context.Context, location storage.InspectionLocation, input,
	expected string) (sourceReproduction, error) {
	if strings.TrimSpace(expected) == "" {
		return sourceReproduction{}, fmt.Errorf("%w: no cataloged digest", errSourceUnproven)
	}
	info, err := os.Stat(input)
	if err != nil {
		return sourceReproduction{}, fmt.Errorf("%w: %w", errSourceUnproven, err)
	}
	// The extension is the one FFmpeg sees: input is the resolved path
	// (safeMediaPath follows symlinks), which may differ from the catalog's.
	snapshot, cleanup, err := service.stageVerifiedSnapshot(ctx, input, expected, filepath.Ext(input),
		info.Size(), location.ModifiedAt)
	if err != nil {
		return sourceReproduction{}, err
	}
	return sourceReproduction{input: snapshot, cleanup: cleanup}, nil
}

// fingerprintProbePath is the FFprobe pHash sources are probed with, or ""
// when none is configured; the generator then probes for itself.
func (service *Service) fingerprintProbePath() string {
	if service.config.FFprobePath != "" {
		return service.config.FFprobePath
	}
	if service.config.FFmpegPath == "" {
		return ""
	}
	return ffmpegGenerator{path: service.config.FFmpegPath}.probeTool()
}

// snapshotParams derives every Stash input of a reproduction from the
// verified snapshot itself, never from the mount: it re-probes the snapshot
// with the service's FFprobe (duration and layout, hence frame times), or,
// with none configured, leaves the generator to probe the snapshot. A
// rejection of the verified snapshot is final (errMediaUndecodable).
func (service *Service) snapshotParams(ctx context.Context, snapshot string,
	params GenerateThumbnailParams) (GenerateThumbnailParams, error) {
	params.stashSource = nil
	probePath := service.fingerprintProbePath()
	if probePath == "" {
		return params, nil
	}
	source, err := probeStashPHashSource(ctx, probePath, snapshot)
	if errors.Is(err, errStashProbeRejected) {
		return params, fmt.Errorf("%w: %w", errMediaUndecodable, err)
	}
	if err != nil {
		return params, err
	}
	params.stashSource = &source
	return params, nil
}

// contentInvalidCandidate reports whether a pHash failure would count
// against the content if it held on the cataloged bytes: a decode failure
// (media_undecodable once confirmed) or a damage report.
func contentInvalidCandidate(code string) bool {
	return code == "media_decode_failed" || code == "media_damaged"
}

// confirmedContentFailure is the final error for a content-invalid failure
// seen on a verified snapshot: damage stays media_damaged, and a decode
// failure becomes errMediaUndecodable.
func confirmedContentFailure(err error) error {
	if errors.Is(err, errMediaDamaged) {
		return err
	}
	return fmt.Errorf("%w: %w", errMediaUndecodable, err)
}

// confirmContentFailure re-checks a pHash decode failure or damage report
// seen on the mount: once the source is proven intact (prepareReproduction)
// it decodes the verified snapshot again with the same executor. A decode
// failure or damage report on the snapshot is final (confirmedContentFailure);
// a proof failure is errSourceUnproven, anything else is returned as it is,
// and a success is the asset, computed from the snapshot.
func (service *Service) confirmContentFailure(ctx context.Context, generator Generator, work storage.GeneratedAssetWork,
	jobID string, location storage.InspectionLocation, input string, params GenerateThumbnailParams) (storage.GeneratedAsset, error) {
	reproduction, err := service.prepareReproduction(ctx, location, input, work.SourceSHA256)
	if err != nil {
		return storage.GeneratedAsset{}, err
	}
	defer reproduction.cleanup()
	params, err = service.snapshotParams(ctx, reproduction.input, params)
	if err != nil {
		return storage.GeneratedAsset{}, err
	}
	asset, err := service.generate(ctx, generator, work, jobID, location, reproduction.input, params)
	if err == nil {
		return asset, nil
	}
	if code, _ := classifyGenerationFailure(err); contentInvalidCandidate(code) {
		return storage.GeneratedAsset{}, confirmedContentFailure(err)
	}
	return storage.GeneratedAsset{}, err
}

func classifyGenerationFailure(err error) (string, bool) {
	if err == nil {
		return "software_generation_failed", true
	}
	if errors.Is(err, assetstore.ErrUnavailable) || errors.Is(err, assetstore.ErrIntegrity) {
		return "asset_storage_unavailable", true
	}
	if errors.Is(err, assetstore.ErrInvalid) {
		return "asset_storage_invalid", false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "generation_timeout", true
	}
	// Checked before any content code: a stalled GPU says nothing about the
	// source, whatever the killed decoder left on stderr.
	if errors.Is(err, errHardwareDecodeStalled) {
		return "hardware_decode_stalled", true
	}
	// Also before any content code: a fallback that ran out of time says
	// nothing about the source. Not retryable as a job: the repair pass
	// retries it after a long backoff (storage.FingerprintDeferredRepairDelay).
	if errors.Is(err, errFingerprintDeferred) {
		return storage.FingerprintDeferredSlowSeek, false
	}
	// A starved fallback is an ordinary retryable failure (Service.Run
	// defers it once it keeps repeating).
	if errors.Is(err, errFallbackStarved) {
		return storage.FingerprintFallbackStarved, true
	}
	if errors.Is(err, errMediaDamaged) {
		return "media_damaged", false
	}
	if errors.Is(err, errMediaUndecodable) {
		return "media_undecodable", false
	}
	if errors.Is(err, errSourceUnproven) {
		return "source_unavailable", true
	}
	if errors.Is(err, errHardwareUnsupported) {
		return "hardware_unsupported", true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"invalid data found", "could not find codec parameters", "moov atom not found", "no fingerprint frames were decoded"} {
		if strings.Contains(message, marker) {
			return "media_decode_failed", false
		}
	}
	if strings.Contains(message, "permission denied") {
		return "source_unreadable", false
	}
	if strings.Contains(message, "no such file") || strings.Contains(message, "source changed during generation") {
		return "source_unavailable", true
	}
	if strings.Contains(message, "resource temporarily unavailable") || strings.Contains(message, "signal: killed") {
		return "executor_resource_exhausted", true
	}
	return "software_generation_failed", true
}

func generatedAssetFailureText(code string, cause error) string {
	message := storage.GeneratedAssetFailureMessage(code)
	if cause == nil {
		return message
	}
	detail := strings.Join(strings.Fields(cause.Error()), " ")
	if detail == "" {
		return message
	}
	if len(detail) > 160 {
		detail = detail[:160]
	}
	return message + " " + detail
}

func capabilityKeyForExecutor(executor string) string {
	return executor + ":default:thumbnail:unprobed"
}

func (service *Service) generate(ctx context.Context, generator Generator, work storage.GeneratedAssetWork, jobID string,
	location storage.InspectionLocation, input string, params GenerateThumbnailParams) (storage.GeneratedAsset, error) {
	pattern := generatedAssetTemporaryPattern(work.Asset.Type)
	if work.Asset.Type == "thumbnail" && params.Format == storage.ThumbnailFormatPNG {
		pattern = "thumbnail-*.png"
	}
	temporary, err := os.CreateTemp(service.runtimeRoot(), pattern)
	if err != nil {
		return storage.GeneratedAsset{}, err
	}
	tempPath := temporary.Name()
	_ = temporary.Close()
	defer os.Remove(tempPath)
	if err = generator.Generate(ctx, input, tempPath, params); err != nil {
		if ctx.Err() != nil {
			return storage.GeneratedAsset{}, ctx.Err()
		}
		return storage.GeneratedAsset{}, err
	}
	if recipe, ok := seekRuntimeRecipes[work.Asset.Type]; ok {
		err = recipe.Validate(service, ctx, tempPath, params)
	} else {
		switch work.Asset.Type {
		case "clip":
			err = validateClip(ctx, tempPath, params, service.config.FFprobePath)
		case "transcoded_rendition":
			err = validateTranscodedRendition(ctx, tempPath, params, service.config.FFprobePath)
		default:
			err = validateThumbnail(tempPath, params)
		}
	}
	if err != nil {
		return storage.GeneratedAsset{}, fmt.Errorf("%w: %v", ErrInvalidOutput, err)
	}
	digestCtx, cancelDigest := context.WithTimeout(context.WithoutCancel(ctx), sourceDigestTimeout)
	defer cancelDigest()
	if err := verifyMediaInput(digestCtx, location, input, work.SourceSHA256); err != nil {
		return storage.GeneratedAsset{}, fmt.Errorf("source changed during generation: %w", err)
	}
	var fingerprintDocument *perceptualFingerprintDocument
	if work.Asset.Type == string(storage.SeekAssetFingerprint) {
		document, parseErr := readFingerprintDocument(tempPath)
		if parseErr != nil {
			return storage.GeneratedAsset{}, parseErr
		}
		if document.Version != work.Asset.GeneratorVersion {
			return storage.GeneratedAsset{}, fmt.Errorf("%w: fingerprint recipe %q differs from requested %q",
				ErrInvalidOutput, document.Version, work.Asset.GeneratorVersion)
		}
		fingerprintDocument = &document
	}
	// A PNG still's tone is measured on the validated output, before it is
	// published.
	pngStill := work.Asset.Type == "thumbnail" && params.Format == storage.ThumbnailFormatPNG
	tone := ""
	if pngStill {
		if tone, err = pngTone(tempPath); err != nil {
			return storage.GeneratedAsset{}, fmt.Errorf("%w: %v", ErrInvalidOutput, err)
		}
	}
	published, err := service.config.AssetStore.Publish(ctx, work.StorageKey, tempPath)
	if err != nil {
		return storage.GeneratedAsset{}, err
	}
	checksum, size := published.SHA256, published.Size
	work.StorageKey = published.Key
	var completed storage.GeneratedAsset
	if fingerprintDocument != nil {
		completed, err = service.repository.CompleteGeneratedAssetWithFingerprints(ctx, work.Asset.ID, jobID,
			work.StorageKey, checksum, size, work.Asset.BlobID, []storage.MediaFingerprintInput{{
				Algorithm: fingerprintDocument.StashVideo.Algorithm, AlgorithmVersion: fingerprintDocument.StashVideo.AlgorithmVersion,
				Value: fingerprintDocument.StashVideo.Value, DurationMS: fingerprintDocument.StashVideo.DurationMS,
			}})
	} else if pngStill {
		completed, err = service.repository.CompleteGeneratedAssetWithImageTone(ctx, work.Asset.ID, jobID,
			work.StorageKey, checksum, size, tone)
	} else {
		completed, err = service.repository.CompleteGeneratedAsset(ctx, work.Asset.ID, jobID, work.StorageKey, checksum, size)
	}
	if err != nil {
		// A commit error can be ambiguous: the database may have committed even when the client did not
		// receive confirmation. Preserve the content-addressed file so a ready row can never reference
		// deleted storage; unreferenced files are safer and can be reconciled independently.
		return storage.GeneratedAsset{}, err
	}
	return completed, nil
}

// verifyMediaInput confirms input still holds the cataloged blob. A local file
// whose size and modification second match what the scan recorded when it
// hashed the file is trusted, as the scan and file lifecycle checks trust it;
// archive members, remote copies, and changed files are hashed in full.
func verifyMediaInput(ctx context.Context, location storage.InspectionLocation, input, expected string) error {
	if expected == "" {
		return nil
	}
	if location.Size > 0 && !location.ModifiedAt.IsZero() && location.ArchiveMemberPath == "" &&
		!assetstore.IsRemoteSource(location.SourceRoot) {
		info, err := os.Lstat(input)
		if err == nil && info.Mode().IsRegular() && info.Size() == location.Size &&
			info.ModTime().UTC().Truncate(time.Second).Equal(location.ModifiedAt.UTC().Truncate(time.Second)) {
			return nil
		}
	}
	return verifyMediaInputDigest(ctx, input, expected)
}

func verifyMediaInputDigest(ctx context.Context, path, expected string) error {
	if expected == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open generated asset source: %w", err)
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, &contextReader{ctx: ctx, reader: file}); err != nil {
		return fmt.Errorf("hash generated asset source: %w", err)
	}
	if actual := hex.EncodeToString(digest.Sum(nil)); !strings.EqualFold(actual, expected) {
		return errors.New("generated asset source no longer matches the cataloged blob")
	}
	return nil
}

func generatedAssetTemporaryPattern(assetType string) string {
	if recipe, ok := seekRuntimeRecipes[assetType]; ok {
		return recipe.TemporaryPattern
	}
	switch assetType {
	case "clip", "transcoded_rendition":
		return assetType + "-*.mp4"
	default:
		return assetType + "-*.jpg"
	}
}

func (service *Service) runtimeRoot() string {
	if service.config.RuntimeRoot != "" {
		return service.config.RuntimeRoot
	}
	return os.TempDir()
}

func validateThumbnail(path string, params GenerateThumbnailParams) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	var decoded image.Image
	if params.Format == storage.ThumbnailFormatPNG {
		decoded, err = png.Decode(file)
	} else {
		decoded, err = jpeg.Decode(file)
	}
	if err != nil {
		return err
	}
	bounds := decoded.Bounds()
	if bounds.Dx() < 1 || bounds.Dy() < 1 || int64(bounds.Dx()) > params.Width || int64(bounds.Dy()) > params.Height {
		return fmt.Errorf("unexpected dimensions %dx%d", bounds.Dx(), bounds.Dy())
	}
	if params.Square && bounds.Dx() != bounds.Dy() {
		return fmt.Errorf("square still is %dx%d", bounds.Dx(), bounds.Dy())
	}
	return nil
}

func validateClip(ctx context.Context, path string, params GenerateThumbnailParams, ffprobePath string) error {
	if params.DurationMS < 250 || params.DurationMS > 30_000 {
		return errors.New("clip duration is outside the supported bounds")
	}
	if strings.TrimSpace(ffprobePath) == "" {
		return errors.New("clip validation is unavailable")
	}
	command := mediaexec.FFprobe(ctx, ffprobePath, "-v", "error", "-show_entries",
		"stream=codec_type,width,height:format=duration", "-of", "json", path)
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("probe clip: %w", err)
	}
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int64  `json:"width"`
			Height    int64  `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return fmt.Errorf("decode clip probe: %w", err)
	}
	validVideo := false
	for _, stream := range probe.Streams {
		if stream.CodecType == "video" && stream.Width > 0 && stream.Height > 0 &&
			stream.Width <= params.Width && stream.Height <= params.Height {
			validVideo = true
			break
		}
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 0 {
		return errors.New("clip has an invalid duration")
	}
	durationMS := int64(duration * 1000)
	if !validVideo || durationMS < params.DurationMS-250 || durationMS > params.DurationMS+1000 {
		return errors.New("clip does not match the requested video geometry and duration")
	}
	return nil
}

func validateTranscodedRendition(ctx context.Context, path string, params GenerateThumbnailParams,
	ffprobePath string) error {
	if params.DurationMS < 1 || strings.TrimSpace(ffprobePath) == "" {
		return errors.New("generated rendition validation is unavailable")
	}
	command := mediaexec.FFprobe(ctx, ffprobePath, "-v", "error", "-show_entries",
		"stream=codec_type,codec_name,width,height,pix_fmt,color_transfer:format=format_name,duration", "-of", "json", path)
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("probe generated rendition: %w", err)
	}
	var probe struct {
		Streams []struct {
			CodecType     string `json:"codec_type"`
			CodecName     string `json:"codec_name"`
			PixelFormat   string `json:"pix_fmt"`
			ColorTransfer string `json:"color_transfer"`
			Width         int64  `json:"width"`
			Height        int64  `json:"height"`
		} `json:"streams"`
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return fmt.Errorf("decode generated rendition probe: %w", err)
	}
	videoSeen, audioSeen, subtitleSeen := false, false, false
	for _, stream := range probe.Streams {
		switch stream.CodecType {
		case "video":
			videoSeen = codecMatches(stream.CodecName, params.StreamPlan.Video.OutputCodec) && stream.Width > 0 &&
				stream.Height > 0 && stream.Width <= params.Width && stream.Height <= params.Height
			if params.StreamPlan.ToneMapHDR && (strings.EqualFold(stream.ColorTransfer, "smpte2084") ||
				strings.EqualFold(stream.ColorTransfer, "arib-std-b67") || strings.Contains(stream.PixelFormat, "10")) {
				return errors.New("generated rendition retained HDR transfer after tone mapping")
			}
		case "audio":
			audioSeen = codecMatches(stream.CodecName, params.StreamPlan.Audio.OutputCodec)
		case "subtitle":
			subtitleSeen = codecMatches(stream.CodecName, params.StreamPlan.Subtitle.OutputCodec)
		}
	}
	duration, durationErr := strconv.ParseFloat(probe.Format.Duration, 64)
	durationMS := int64(duration * 1000)
	if durationErr != nil || math.IsNaN(duration) || math.IsInf(duration, 0) ||
		durationMS < params.DurationMS-1_000 || durationMS > params.DurationMS+2_000 || !videoSeen ||
		(params.StreamPlan.Audio.Action != transcode.ActionOmit && !audioSeen) ||
		(params.StreamPlan.Audio.Action == transcode.ActionOmit && audioSeen) ||
		(params.StreamPlan.Subtitle.Action != transcode.ActionOmit && !subtitleSeen) ||
		(params.StreamPlan.Subtitle.Action == transcode.ActionOmit && subtitleSeen) ||
		(!strings.Contains(strings.ToLower(probe.Format.Name), "mp4") &&
			!strings.Contains(strings.ToLower(probe.Format.Name), "mov")) {
		return errors.New("generated rendition does not match the requested stream plan")
	}
	return nil
}

func codecMatches(observed, planned string) bool {
	observed, planned = strings.ToLower(strings.TrimSpace(observed)), strings.ToLower(strings.TrimSpace(planned))
	if observed == planned {
		return true
	}
	return planned == "h264" && observed == "avc1" || planned == "webvtt" && (observed == "webvtt" || observed == "mov_text") ||
		planned == "aac" && observed == "aac"
}

func validateVTT(path string, params GenerateThumbnailParams) error {
	payload, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	expected, err := renderVTT(params)
	if err != nil || len(payload) > 2<<20 || string(payload) != expected {
		return errors.New("VTT output is not a bounded authorized seek manifest")
	}
	return nil
}

func validateSprite(path string, params GenerateThumbnailParams) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	config, err := jpeg.DecodeConfig(file)
	if err != nil {
		return err
	}
	if int64(config.Width) != params.Width*params.Columns || int64(config.Height) != params.Height*params.Rows ||
		int64(config.Width)*int64(config.Height) > 32_000_000 {
		return fmt.Errorf("unexpected sprite dimensions %dx%d", config.Width, config.Height)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := jpeg.Decode(file); err != nil {
		return fmt.Errorf("decode complete sprite: %w", err)
	}
	return nil
}

type perceptualFingerprintDocument struct {
	Version    string                        `json:"version"`
	StashVideo stashVideoFingerprintDocument `json:"stashVideo"`
}

type stashVideoFingerprintDocument struct {
	Algorithm        storage.FingerprintAlgorithm `json:"algorithm"`
	AlgorithmVersion string                       `json:"algorithmVersion"`
	Value            string                       `json:"value"`
	DurationMS       int64                        `json:"durationMs"`
}

// computesPHashRecipe reports whether this generator computes the supported
// pHash recipe of a fingerprint asset's generator version.
func computesPHashRecipe(generatorVersion string) bool {
	recipe, supported := storage.PHashRecipeForGenerator(generatorVersion)
	return supported && recipe.GeneratorVersion == perceptualFingerprintVersion &&
		recipe.AlgorithmVersion == storage.FingerprintPHashVersion
}

// validateFingerprint accepts a document only when its generator version and
// stored algorithm version are the same supported pHash recipe.
func validateFingerprint(path string) error {
	document, err := readFingerprintDocument(path)
	if err != nil {
		return errors.New("fingerprint output is invalid")
	}
	recipe, supported := storage.PHashRecipeForGenerator(document.Version)
	if !supported {
		return errors.New("fingerprint output is invalid")
	}
	stash := document.StashVideo
	if stash.Algorithm != storage.FingerprintStashVideoPHash ||
		stash.AlgorithmVersion != recipe.AlgorithmVersion || stash.DurationMS < 1 || len(stash.Value) != 16 {
		return errors.New("Stash video fingerprint is invalid")
	}
	if _, err := hex.DecodeString(stash.Value); err != nil {
		return errors.New("Stash video fingerprint is invalid")
	}
	return nil
}

func readFingerprintDocument(path string) (perceptualFingerprintDocument, error) {
	payload, err := os.ReadFile(path)
	if err != nil || len(payload) > 4<<20 {
		return perceptualFingerprintDocument{}, errors.New("fingerprint output is unavailable or too large")
	}
	var document perceptualFingerprintDocument
	if err := json.Unmarshal(payload, &document); err != nil {
		return perceptualFingerprintDocument{}, errors.New("fingerprint output is invalid")
	}
	return document, nil
}

type seekHeatmapDocument struct {
	Version    string    `json:"version"`
	DurationMS int64     `json:"durationMs"`
	Bins       []float64 `json:"bins"`
}

func validateHeatmap(path string) error {
	payload, err := os.ReadFile(path)
	if err != nil || len(payload) > 1<<20 {
		return errors.New("heatmap output is unavailable or too large")
	}
	var document seekHeatmapDocument
	if json.Unmarshal(payload, &document) != nil || document.Version != seekHeatmapVersion ||
		document.DurationMS < 1 || len(document.Bins) != 100 {
		return errors.New("heatmap output is invalid")
	}
	for _, value := range document.Bins {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return errors.New("heatmap bin is invalid")
		}
	}
	return nil
}

// decodesOnHardware reports whether executor decodes on a GPU.
func decodesOnHardware(executor PlannedExecutor) bool {
	generator, ok := executor.Generator.(ffmpegGenerator)
	return ok && generator.hwaccel != ""
}

// failForSoftwareRetry ends a fingerprint attempt that must not decode in
// software as a retryable failure whose retry decodes in software only, in
// a software fingerprint slot in the fingerprint lane
// (RunError.SoftwareRetry, WithSoftwareFingerprintRetry). A job deadline
// that ended the GPU attempt is generation_timeout. A stall, or hardware decoding
// found paused with no hardware attempt made, is hardware_decode_stalled;
// any other hardware failure keeps its own code, so an unsupported source or
// a parity mismatch is not reported as a stalled GPU. code and cause are the
// hardware attempt's, empty and nil when none ran.
func (service *Service) failForSoftwareRetry(ctx context.Context, work storage.GeneratedAssetWork, jobID, code string,
	cause error) (storage.GeneratedAsset, error) {
	if cause == nil {
		code, cause = "hardware_decode_stalled", errHardwarePaused("pHash")
	} else if errors.Is(cause, errHardwareDecodeStalled) {
		code = "hardware_decode_stalled"
	}
	asset, err := service.fail(ctx, work, jobID, code, cause, true)
	var runErr *RunError
	if errors.As(err, &runErr) {
		runErr.SoftwareRetry = true
	}
	return asset, err
}

func (service *Service) fail(ctx context.Context, work storage.GeneratedAssetWork, jobID, code string, cause error, retryable bool) (storage.GeneratedAsset, error) {
	failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := service.repository.FailGeneratedAsset(failureCtx, work.Asset.ID, jobID, code, generatedAssetFailureText(code, cause)); err != nil {
		return storage.GeneratedAsset{}, fmt.Errorf("persist generated asset failure: %w", err)
	}
	return storage.GeneratedAsset{}, &RunError{Code: code, Retryable: retryable, Cause: cause}
}

func (service *Service) cancel(work storage.GeneratedAssetWork, jobID string, cause error) (storage.GeneratedAsset, error) {
	cancelCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := service.repository.CancelGeneratedAsset(cancelCtx, work.Asset.ID, jobID); err != nil {
		return storage.GeneratedAsset{}, fmt.Errorf("persist generated asset cancellation: %w", err)
	}
	return storage.GeneratedAsset{}, cause
}

func (generator ffmpegGenerator) Generate(ctx context.Context, input, output string, params GenerateThumbnailParams) error {
	if params.AssetType == string(storage.SeekAssetPreview) && len(params.SegmentStarts) > 0 {
		return generator.generateSegmentedPreview(ctx, input, output, params)
	}
	if recipe, ok := seekRuntimeRecipes[params.AssetType]; ok && recipe.Generate != nil {
		return recipe.Generate(generator, ctx, input, output, params)
	}
	if params.AssetType == "transcoded_rendition" {
		return generator.generateTranscodedRendition(ctx, input, output, params)
	}
	if len(params.PickFromMS) > 0 && params.DurationMS == 0 {
		return generator.generatePickedFrame(ctx, input, output, params)
	}
	if params.AssetType == "thumbnail" && params.Format == storage.ThumbnailFormatPNG {
		return generator.generateStillPNG(ctx, input, output, params)
	}
	// A cover frame (thumbnail) keeps its frame on the GPU until the GPU
	// scaler has shrunk it, on every backend with one (hwgraph CoverFrame).
	if params.DurationMS == 0 && generator.graph(hwgraph.CoverFrame).Resident() {
		checked, err := generator.checkHardwareSource(ctx, input)
		if err != nil {
			return err
		}
		generator = checked
	}
	// A device that bounds a decode class needs the source's size to hold
	// the right slot.
	generator = generator.withBoundedSourceLayout(ctx, input)
	arguments := frameArgs(generator, input, output, params)
	_, err := generator.runWatchedDecode(ctx, params.AssetType+" decode", stallOperation(params.AssetType), !params.capabilityProbe, func(runCtx context.Context) *exec.Cmd {
		return mediaexec.FFmpeg(runCtx, generator.path, arguments...)
	})
	return err
}

// frameArgs is the FFmpeg command of a cover frame (thumbnail) or a looped
// clip. A cover frame decodes on the generator's GPU and, on every backend
// with a GPU scaler, keeps the frame there until it is shrunk (hwgraph
// CoverFrame); a clip decodes on the GPU and scales on the CPU.
func frameArgs(generator ffmpegGenerator, input, output string, params GenerateThumbnailParams) []string {
	filter := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", params.Width, params.Height)
	if params.DurationMS > 0 {
		filter += ":force_divisible_by=2"
	}
	if params.AssetType == string(storage.SeekAssetPreview) {
		filter += ":flags=fast_bilinear"
	}
	cover := generator.graph(hwgraph.CoverFrame)
	arguments := []string{"-nostdin", "-v", "error"}
	arguments = append(arguments, cover.DecodeArgs()...)
	if params.DurationMS == 0 {
		arguments = append(arguments, frameGrabThreadArgs(cover)...)
		arguments = append(arguments, cover.KeepOnDevice()...)
	}
	if params.DurationMS > 0 && params.AssetType != string(storage.SeekAssetPreview) {
		arguments = append(arguments, "-stream_loop", "-1")
	}
	if params.TimestampMS > 0 {
		arguments = append(arguments, "-ss", strconv.FormatFloat(float64(params.TimestampMS)/1000, 'f', 3, 64))
	}
	arguments = append(arguments, "-i", input)
	if params.DurationMS > 0 {
		arguments = append(arguments,
			"-t", strconv.FormatFloat(float64(params.DurationMS)/1000, 'f', 3, 64), "-r", "25",
			"-vf", filter, "-an", "-c:v", "libx264")
		if params.AssetType == string(storage.SeekAssetPreview) {
			arguments = append(arguments, "-preset", "ultrafast")
		}
		arguments = append(arguments, "-pix_fmt", "yuv420p", "-movflags", "+faststart",
			"-f", "mp4", "-y", output)
	} else {
		if shrink := cover.Shrink(params.Width, params.Height); shrink != "" {
			filter = shrink
		}
		arguments = append(arguments, "-frames:v", "1", "-vf", filter, "-q:v", "3", "-y", output)
	}
	return arguments
}

// runWatchedDecode runs the FFmpeg build makes and returns its combined
// output. A hardware decode runs under the stall timer when bounded, else
// trips the breaker if ctx's deadline kills it: while the breaker is open it
// does not start, and a stall fails it; both are errHardwareDecodeStalled,
// so the next executor, software, redoes it.
func (generator ffmpegGenerator) runWatchedDecode(ctx context.Context, what, operation string, bounded bool,
	build func(context.Context) *exec.Cmd) ([]byte, error) {
	return generator.runDecodeUnder(ctx, generator.hardwareWatch(what, operation, bounded), what, build)
}

// runProgressWatchedDecode is runWatchedDecode for one long decode that
// reports its progress: its stall timer re-arms on every
// receive from progress, so a decode is a stall only when it goes the stall
// timeout without progress, however long it runs in all. The job's deadline
// still bounds it. A nil progress is a bounded runWatchedDecode.
func (generator ffmpegGenerator) runProgressWatchedDecode(ctx context.Context, what, operation string,
	progress <-chan struct{}, build func(context.Context) *exec.Cmd) ([]byte, error) {
	watch := generator.hardwareWatch(what, operation, true)
	watch.progress = progress
	return generator.runDecodeUnder(ctx, watch, what, build)
}

func (generator ffmpegGenerator) runDecodeUnder(ctx context.Context, watch decodeWatch, what string,
	build func(context.Context) *exec.Cmd) ([]byte, error) {
	if err := generator.launchRefused(ctx, what); err != nil {
		return nil, err
	}
	var output bytes.Buffer
	stalled, err := watch.run(ctx, func(runCtx context.Context) *exec.Cmd {
		command := build(runCtx)
		command.Stdout, command.Stderr = &output, &output
		return command
	})
	// A watcher of this decode (a sprite pass's tile poll) can see the file
	// quarantined, or the device paused, by this run's own stall and cancel
	// ctx with that refusal before the run returns; the run's stall is still
	// the outcome. Any other end of ctx (the job's) is not a stall.
	if stalled && (ctx.Err() == nil || errors.Is(context.Cause(ctx), errDecodePaused)) {
		return nil, stalledDecodeError(what, watch.breaker.timeout())
	}
	if errors.Is(err, errCommandAbandoned) {
		// Its output may still be being copied.
		return nil, err
	}
	return output.Bytes(), err
}

func (generator ffmpegGenerator) generateTranscodedRendition(ctx context.Context, input, output string,
	params GenerateThumbnailParams) error {
	plan := params.StreamPlan
	if plan.Intent != transcode.IntentTranscode || plan.Video.Action == "" {
		return errors.New("invalid generated rendition stream plan")
	}
	if err := generator.launchRefused(ctx, "rendition transcode"); err != nil {
		return err
	}
	arguments := []string{"-nostdin", "-v", "error"}
	if plan.Video.Action == transcode.ActionTranscode && generator.hwaccel != "" {
		decode, err := transcode.HardwareDecodeArgs(generator.hwaccel, generator.device)
		if err != nil {
			return err
		}
		arguments = append(arguments, decode...)
	}
	arguments = append(arguments, "-i", input, "-map", "0:v:0")
	if plan.Audio.Action != transcode.ActionOmit {
		arguments = append(arguments, "-map", "0:a:0")
	}
	if plan.Subtitle.Action != transcode.ActionOmit {
		arguments = append(arguments, "-map", "0:s:0")
	}
	if plan.Video.Action == transcode.ActionCopy {
		arguments = append(arguments, "-c:v", "copy")
	} else {
		filters := make([]string, 0, 2)
		if params.Derived2D {
			filter, err := transcode.Derived2DFilter(params.Presentation, transcode.Derived2DSize{
				SourceWidth: plan.SourceWidth, SourceHeight: plan.SourceHeight,
				Width: plan.ExpectedWidth, Height: plan.ExpectedHeight})
			if err != nil {
				return err
			}
			filters = append(filters, filter)
		}
		if params.Width > 0 && params.Height > 0 {
			filters = append(filters, fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2", params.Width, params.Height))
		}
		if plan.ToneMapHDR {
			filters = append(filters, transcode.HDRToneMapFilter())
		}
		filters = append(filters, transcode.HardwareFilterSuffix(generator.hwaccel)...)
		if len(filters) > 0 {
			arguments = append(arguments, "-vf", strings.Join(filters, ","))
		}
		encoder, extra, err := transcode.VideoEncoder(generator.hwaccel, generator.device, false, generator.encodeMode)
		if err != nil {
			return err
		}
		arguments = append(arguments, "-c:v", encoder)
		arguments = append(arguments, extra...)
	}
	switch plan.Audio.Action {
	case transcode.ActionCopy:
		arguments = append(arguments, "-c:a", "copy")
	case transcode.ActionTranscode:
		arguments = append(arguments, "-c:a", "aac")
	case transcode.ActionOmit:
		arguments = append(arguments, "-an")
	}
	if plan.Subtitle.Action != transcode.ActionOmit {
		arguments = append(arguments, "-c:s", "mov_text")
	}
	if plan.Video.Action == transcode.ActionTranscode {
		arguments = append(arguments, transcode.RateControlArgs(params.Bitrate, false)...)
	}
	if params.ProbeDurationMS > 0 {
		arguments = append(arguments, "-t", strconv.FormatFloat(float64(params.ProbeDurationMS)/1000, 'f', 3, 64))
	}
	arguments = append(arguments, "-movflags", "+faststart", "-f", "mp4", "-y", output)
	if plan.Video.Action == transcode.ActionTranscode && generator.hwaccel != "" {
		return generator.withBoundedSourceLayout(ctx, input).runHardwareRendition(ctx, arguments)
	}
	command := mediaexec.FFmpeg(ctx, generator.path, arguments...)
	result, err := combinedOutputKillable(ctx, command)
	if err != nil {
		return fmt.Errorf("generate transcoded rendition: %w (%s)", err, strings.TrimSpace(string(result)))
	}
	return nil
}

// runHardwareRendition runs a rendition that decodes on the GPU. It has no
// stall timer (it runs for hours), but it holds its device's slot for its
// source's decode class, which playback can ask back, and a GPU decode error
// is judged as on any watched decode: the run is killed, the
// breaker it obeys at launch is told of a strong error (a weak one blames
// nothing), and the error is errHardwareDecodeError. Either way the plan's
// software executor redoes it.
func (generator ffmpegGenerator) runHardwareRendition(ctx context.Context, arguments []string) error {
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	breaker := generator.decode
	if breaker == nil {
		breaker = generator.gate
	}
	var watch decodeWatch
	if breaker != nil {
		media := generator.stallMedia("transcoded_rendition")
		watch = decodeWatch{breaker: breaker, device: hardwarestall.DeviceKey(generator.hwaccel, generator.device),
			backend: string(hwgraph.ForHWAccel(generator.hwaccel)), what: "rendition transcode",
			operation: "transcoded_rendition", media: media, class: hardwarestall.DecodeClass(media)}
		// Checked again once held (refusedAfterSlot).
		release, err := watch.acquireSlot(ctx, func() { cancel(errDecodeYielded) })
		if err != nil {
			return err
		}
		defer release()
	}
	var output bytes.Buffer
	command := mediaexec.FFmpeg(runCtx, generator.path, arguments...)
	command.Stdout, command.Stderr = &output, &output
	decodeErrors := watchDecodeErrors(command, func(hardwarestall.DecodeError) { cancel(errHardwareDecodeError) })
	err := runKillableCommand(runCtx, command)
	if breaker != nil {
		// A run stopped for playback is never blamed for what its kill
		// printed.
		if yielded := watch.yieldedDecodeError(runCtx, err); yielded != nil {
			return yielded
		}
	}
	if found, ok := decodeErrors.Found(); ok {
		if breaker == nil {
			return hardwareDecodeErrorFor("rendition transcode", found)
		}
		return watch.decodeErrorFound(ctx, found, errors.Is(err, errCommandAbandoned))
	}
	if errors.Is(err, errCommandAbandoned) {
		return err
	}
	if err != nil {
		return fmt.Errorf("generate transcoded rendition: %w (%s)", err, strings.TrimSpace(output.String()))
	}
	return nil
}

func (generator ffmpegGenerator) generateSegmentedPreview(ctx context.Context, input, output string, params GenerateThumbnailParams) error {
	if len(params.SegmentStarts) == 0 || params.SegmentMS < 1 || params.Width < 2 || params.Height < 2 {
		return errors.New("preview segments are missing")
	}
	generator, err := generator.checkHardwareSource(ctx, input)
	if err != nil {
		return err
	}
	return generator.generatePreviewParts(ctx, input, output, params, hardwarestall.OperationPreview, segmentedPreviewArgs)
}

// segmentedPreviewArgs opens the source once per segment. The first and
// last windowed cuts seek accurately. Interior cuts can keep nearby
// keyframes within the window. Older previews keep their original
// keyframe-based cuts. On every backend
// with a GPU scaler (hwgraph PreviewSegments) the frames stay on the GPU
// until it has shrunk them, because FFmpeg's implicit copy of every
// full-size frame is slow and memory-heavy for 8K VR, and fails on large
// Intel surfaces such as 5400x2700 HEVC.
func segmentedPreviewArgs(generator ffmpegGenerator, input, output string, params GenerateThumbnailParams) []string {
	graph := generator.graph(hwgraph.PreviewSegments)
	arguments := segmentInputArgs(graph, input, params)
	var filter strings.Builder
	for index := range params.previewSegments() {
		trim := segmentTrim(params, params.firstSegment+index)
		if shrink := graph.Shrink(params.Width, params.Height); shrink != "" {
			fmt.Fprintf(&filter, "[%d:v]%s,%s,setsar=1[v%d];", index, trim, shrink, index)
			continue
		}
		fmt.Fprintf(&filter, "[%d:v]%s,scale=%d:%d:force_original_aspect_ratio=decrease:force_divisible_by=2:flags=fast_bilinear,setsar=1[v%d];",
			index, trim, params.Width, params.Height, index)
	}
	for index := range params.previewSegments() {
		fmt.Fprintf(&filter, "[v%d]", index)
	}
	fmt.Fprintf(&filter, "concat=n=%d:v=1:a=0[v]", len(params.previewSegments()))
	return append(arguments, previewEncoderArgs(filter.String(), output)...)
}

// segmentInputArgs opens the source once per preview segment, decoding
// with graph's input options.
func segmentInputArgs(graph hwgraph.Graph, input string, params GenerateThumbnailParams) []string {
	arguments := []string{"-nostdin", "-v", "error"}
	for index, start := range params.previewSegments() {
		arguments = append(arguments, graph.InputArgs()...)
		if !params.WindowedPreview || previewKeyframeDriftMS(params, params.firstSegment+index) > 0 {
			arguments = append(arguments, "-noaccurate_seek")
		}
		arguments = append(arguments, "-ss", strconv.FormatFloat(float64(start)/1000, 'f', 3, 64),
			"-i", input)
	}
	return arguments
}

// An interior cut can use the gap after the preceding excerpt, up to
// half the distance between targets and at most eight seconds. Without
// a gap the input seeks accurately.
func previewKeyframeDriftMS(params GenerateThumbnailParams, index int) int64 {
	if !params.WindowedPreview || index == 0 || index == len(params.SegmentStarts)-1 {
		return 0
	}
	distance := params.SegmentStarts[index] - params.SegmentStarts[index-1]
	return max(0, min(int64(8_000), distance/2, distance-params.SegmentMS))
}

func segmentTrim(params GenerateThumbnailParams, index int) string {
	trim := ""
	if params.WindowedPreview {
		// Input timestamps are relative to the seek target. Cap every cut
		// at target + length even when its first decoded frame arrives late.
		// This leaves the gap used by the next cut free of source frames.
		end := float64(params.SegmentMS) / 1000
		if drift := previewKeyframeDriftMS(params, index); drift > 0 {
			trim = fmt.Sprintf("trim=start=-%.3f:end=%.3f,", float64(drift)/1000, end)
		} else {
			trim = fmt.Sprintf("trim=end=%.3f,", end)
		}
	}
	return trim + "trim=duration=" + strconv.FormatFloat(float64(params.SegmentMS)/1000, 'f', 3, 64) + ",setpts=PTS-STARTPTS"
}

// previewEncoderArgs encodes a preview filter graph's [v] output as a silent
// 25 fps H.264 MP4.
func previewEncoderArgs(filter, output string) []string {
	return []string{"-filter_complex", filter, "-map", "[v]", "-an", "-r", "25",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
		"-f", "mp4", "-y", output}
}

func (generator ffmpegGenerator) generateStereoPreview(ctx context.Context, input, output string,
	params GenerateThumbnailParams) error {
	if len(params.SegmentStarts) == 0 || params.SegmentMS < 1 || params.Stereo == nil || !params.Stereo.Valid() {
		return errors.New("stereo preview layout or segments are missing")
	}
	generator, err := generator.checkHardwareSource(ctx, input)
	if err != nil {
		return err
	}
	return generator.generatePreviewParts(ctx, input, output, params, hardwarestall.OperationStereoPreview, stereoPreviewArgs)
}

// stereoPreviewArgs samples the same segments as segmentedPreviewArgs and,
// for each, crops the center of the left and right eye (the layout's
// crops), scales each to the eye size and packs them left|right. On a
// backend with a GPU scaler (hwgraph StereoEyeCrop) no full-size frame is
// copied to memory, only the two small eyes: VAAPI and VideoToolbox scale
// just the region a crop marks on the GPU surface, vpp_qsv crops itself,
// and CUDA shrinks the whole frame so the eye becomes its size and crops it
// on the CPU from the small frame.
func stereoPreviewArgs(generator ffmpegGenerator, input, output string, params GenerateThumbnailParams) []string {
	layout := params.Stereo
	if generator.source.Width == 0 || generator.source.Height == 0 {
		generator.source.Width, generator.source.Height = layout.SourceWidth, layout.SourceHeight
	}
	graph := generator.graph(hwgraph.StereoEyeCrop)
	rect := func(crop stereopreview.Crop) hwgraph.Rect {
		return hwgraph.Rect{X: crop.X, Y: crop.Y, Width: crop.Width, Height: crop.Height}
	}
	left := graph.EyeCrop(rect(layout.Left), layout.EyeWidth, layout.EyeHeight)
	right := graph.EyeCrop(rect(layout.Right), layout.EyeWidth, layout.EyeHeight)
	if graph.Resident() && (left == "" || right == "") {
		graph = graph.WithCPUScale("an eye crop cannot be placed on the GPU frame")
		left, right = "", ""
	}
	eye := func(gpu string, crop stereopreview.Crop) string {
		if gpu != "" {
			return gpu + ",setsar=1"
		}
		return fmt.Sprintf("crop=w=%d:h=%d:x=%d:y=%d,scale=%d:%d:flags=fast_bilinear,setsar=1", crop.Width, crop.Height,
			crop.X, crop.Y, layout.EyeWidth, layout.EyeHeight)
	}
	arguments := segmentInputArgs(graph, input, params)
	var filter strings.Builder
	for index := range params.previewSegments() {
		trim := segmentTrim(params, params.firstSegment+index)
		fmt.Fprintf(&filter, "[%d:v]%s,split=2[l%d][r%d];[l%d]%s[le%d];[r%d]%s[re%d];[le%d][re%d]hstack=inputs=2[v%d];",
			index, trim, index, index, index, eye(left, layout.Left), index, index, eye(right, layout.Right), index, index,
			index, index)
	}
	for index := range params.previewSegments() {
		fmt.Fprintf(&filter, "[v%d]", index)
	}
	fmt.Fprintf(&filter, "concat=n=%d:v=1:a=0[v]", len(params.previewSegments()))
	return append(arguments, previewEncoderArgs(filter.String(), output)...)
}

// validateStereoPreview checks a stereo preview holds the packed frame its
// layout names, exactly, and the sampled video.
func validateStereoPreview(ctx context.Context, path string, params GenerateThumbnailParams, ffprobePath string) error {
	if params.Stereo == nil || len(params.SegmentStarts) == 0 || strings.TrimSpace(ffprobePath) == "" {
		return errors.New("stereo preview validation is unavailable")
	}
	command := mediaexec.FFprobe(ctx, ffprobePath, "-v", "error", "-show_entries",
		"stream=codec_type,codec_name,width,height:format=duration", "-of", "json", path)
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("probe stereo preview: %w", err)
	}
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
			Width     int64  `json:"width"`
			Height    int64  `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return fmt.Errorf("decode stereo preview probe: %w", err)
	}
	video := 0
	for _, stream := range probe.Streams {
		if stream.CodecType == "audio" {
			return errors.New("stereo preview has an audio stream")
		}
		if stream.CodecType == "video" && stream.CodecName == "h264" &&
			stream.Width == params.Stereo.FrameWidth() && stream.Height == params.Stereo.FrameHeight() {
			video++
		}
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 0.5 || video != 1 {
		return errors.New("stereo preview does not hold the packed eyes of the sampled video")
	}
	return nil
}

func validateSegmentedPreview(ctx context.Context, path string, params GenerateThumbnailParams, ffprobePath string) error {
	if len(params.SegmentStarts) == 0 || strings.TrimSpace(ffprobePath) == "" {
		return errors.New("preview validation is unavailable")
	}
	command := mediaexec.FFprobe(ctx, ffprobePath, "-v", "error", "-show_entries",
		"stream=codec_type,width,height:format=duration", "-of", "json", path)
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("probe preview: %w", err)
	}
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int64  `json:"width"`
			Height    int64  `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return fmt.Errorf("decode preview probe: %w", err)
	}
	validVideo := false
	for _, stream := range probe.Streams {
		if stream.CodecType == "video" && stream.Width > 0 && stream.Height > 0 &&
			stream.Width <= params.Width && stream.Height <= params.Height {
			validVideo = true
			break
		}
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	minimum := 0.5
	if params.WindowedPreview && params.DurationMS > 0 {
		minimum = min(minimum, float64(params.DurationMS)/2000)
	}
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration < minimum || !validVideo {
		return errors.New("preview does not contain the sampled video")
	}
	return nil
}

const maxSpriteGenerationTimeout = 15 * time.Minute

func spriteGenerationTimeout(base time.Duration, columns, rows int64) time.Duration {
	frames := columns * rows
	if frames < 1 {
		return base
	}
	// Each tile is one seek and one frame, not a decode of the whole file.
	// The single pass decodes the file's key frames once and
	// usually ends well inside this; the budget still covers the per-tile
	// loop it falls back to.
	budget := time.Duration(frames) * 2 * time.Second
	if budget < base {
		budget = base
	}
	if budget > maxSpriteGenerationTimeout {
		return maxSpriteGenerationTimeout
	}
	return budget
}

// watchHardwareDecodes gives every hardware FFmpeg executor the service's
// breaker, so its decodes run under the stall timer and report stalls.
func (service *Service) watchHardwareDecodes(executors []PlannedExecutor) []PlannedExecutor {
	watched := make([]PlannedExecutor, len(executors))
	for index, executor := range executors {
		if generator, ok := executor.Generator.(ffmpegGenerator); ok && generator.hwaccel != "" && generator.decode == nil {
			generator.decode = &service.hardwareDecode
			executor.Generator = generator
		}
		watched[index] = executor
	}
	return watched
}

// errHardwareUnsupported marks a source the hardware executor cannot decode.
// It says nothing about the device's health, so the next executor runs.
var errHardwareUnsupported = errors.New("hardware cannot decode this source")

// errMediaUndecodable marks a source whose decode failure repeated after the
// source was confirmed reachable and unchanged: its content is invalid.
var errMediaUndecodable = errors.New("source media cannot be decoded")

// errMediaDamaged marks a source whose bitstream the decoder had to conceal.
// Decoders conceal damage differently, so its pHash would match neither Stash
// nor another decoder, and retrying cannot repair the file.
var errMediaDamaged = errors.New("source media is damaged")

// streamDamageMarkers are FFmpeg decoder messages that mean the bitstream is
// corrupt, not merely unusual. Messages such as HEVC's "Duplicate POC in a
// sequence" also appear on intact sources and are deliberately absent.
var streamDamageMarkers = []string{
	"Invalid NAL unit size",
	"Error splitting the input into NAL units",
	"is outside the valid range",
	"CABAC_MAX_BIN",
	"error while decoding MB",
	"concealing",
}

// streamDamageReport returns the first stderr line of an FFmpeg run that
// reports bitstream damage, or "" when there is none.
func streamDamageReport(stderr string) string {
	for line := range strings.Lines(stderr) {
		for _, marker := range streamDamageMarkers {
			if strings.Contains(line, marker) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// frameGrabDecodeThreads bounds the decoder threads of an FFmpeg run that
// keeps one frame. FFmpeg otherwise starts a thread per core for every run,
// so concurrent grabs from large sources oversubscribe the host while one
// frame gains little from more threads. Thread count does not change the
// pixels of an intact stream. pHash frames do not use it: Stash passes no
// -threads, so they decode with FFmpeg's default (see stash_phash.go). A
// hardware grab does not use it either: graph.DecodeArgs already sets
// hwgraph.HardwareDecodeThreads.
const frameGrabDecodeThreads = 4

// frameGrabThreadArgs are a frame grab's decoder threads beyond what graph's
// DecodeArgs set: frameGrabDecodeThreads for a CPU decode, nothing for a GPU
// one, which decodes with hwgraph.HardwareDecodeThreads.
func frameGrabThreadArgs(graph hwgraph.Graph) []string {
	if graph.Decode == hwgraph.GPU {
		return nil
	}
	return []string{"-threads", strconv.Itoa(frameGrabDecodeThreads)}
}

// spriteFrameArgs grabs the first keyframe at or after timestamp, decoding no
// other frame. A tile only has to show its moment roughly, and decoding
// forward to the exact frame cost about a second per tile on large VR
// sources, so 400-tile sprites outlasted their timeout. On every backend
// with a GPU scaler (hwgraph SpriteTile) the frame stays on the GPU until it
// has shrunk it, as FFmpeg's implicit full-size copy is slow for 8K and
// fails on large Intel surfaces.
func spriteFrameArgs(generator ffmpegGenerator, input, framePath string, timestamp float64, params GenerateThumbnailParams) []string {
	arguments, filter := spriteDecodeAndScale(generator, params)
	return append(arguments, "-skip_frame", "nokey",
		"-ss", strconv.FormatFloat(timestamp, 'f', 3, 64),
		"-i", input,
		"-frames:v", "1",
		"-vf", filter,
		"-q:v", "3",
		"-y", framePath,
	)
}

// spriteDecodeAndScale is what every sprite FFmpeg run shares: its leading
// options (the SpriteTile graph's decode options and threads, and, when the
// backend scales on the GPU, the options that keep frames there) and the
// filter that fits a frame into its tile and pads it to exactly the tile.
func spriteDecodeAndScale(generator ffmpegGenerator, params GenerateThumbnailParams) ([]string, string) {
	graph := generator.graph(hwgraph.SpriteTile)
	scale := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease", params.Width, params.Height)
	arguments := []string{"-nostdin", "-v", "error"}
	arguments = append(arguments, graph.DecodeArgs()...)
	arguments = append(arguments, frameGrabThreadArgs(graph)...)
	if shrink := graph.Shrink(params.Width, params.Height); shrink != "" {
		arguments = append(arguments, graph.KeepOnDevice()...)
		scale = shrink
	}
	return arguments, fmt.Sprintf("%s,pad=%d:%d:(ow-iw)/2:(oh-ih)/2", scale, params.Width, params.Height)
}

// spriteFramePattern is the name of every sprite tile in its scratch
// directory, which tileSpriteFrames reads back in order.
const spriteFramePattern = "frame-%04d.jpg"

func spriteFramePath(directory string, index int64) string {
	return filepath.Join(directory, fmt.Sprintf(spriteFramePattern, index))
}

// spriteSinglePassArgs writes every tile of a sprite in one FFmpeg run.
// The decoder outputs key frames only (-skip_frame nokey),
// and two filters pick each tile's frame, slots counted from 0:
//
//   - select passes a frame only when it is the first to land in a slot
//     (floor(t/interval) above that of the last frame it passed), so each
//     tile is the first key frame at or after its moment, the frame
//     spriteFrameArgs grabs. Without it fps would keep the last key frame of
//     a slot that holds several (round=down), up to almost one interval
//     later than the per-tile loop's.
//   - fps then emits one frame per slot: the one select passed, or, in a
//     slot with no key frame, the tile before it repeated, where the
//     per-tile loop showed the next key frame. A sprite is a scrub preview,
//     not a fingerprint, so that is enough. eof_action=pass keeps the last
//     key frame: rounded down, it would end the output before its own tile.
//
// The demuxer still reads every packet. -discard nokey would have it read
// key-frame packets only, but the MP4/MOV demuxer then gives key frames the
// wrong timestamps (each a few frames early or late, H.264 and HEVC alike,
// FFmpeg 9.0): its composition offsets fall out of step with the samples it
// skips. A key frame a few frames into a slot then counts for the slot
// before, and its own tile shows the next key frame, or none. Matroska
// ignores the option. The gate (spriteLoopReason) keeps intervals short
// enough that a healthy pass writes a tile well within the stall timeout.
//
// The filtergraph quotes select's expression itself, since its commas would
// otherwise split the chain; the argument reaches FFmpeg as one argv element
// with no shell, so the quotes are FFmpeg's.
//
// select and fps come before the scaler, so a frame they drop is never
// scaled. On a backend that scales on the GPU the frames reach them still
// on the device: both only pass, drop, repeat or retime frame references,
// and neither declares formats (select restricts them only for scene
// detection, which this expression does not use), so FFmpeg's default
// format list offers them every pixel format, hardware ones included, on
// every backend.
func spriteSinglePassArgs(generator ffmpegGenerator, input, directory string, params GenerateThumbnailParams) []string {
	arguments, filter := spriteDecodeAndScale(generator, params)
	return append(arguments, "-skip_frame", "nokey",
		"-i", input,
		"-vf", spriteSinglePassPick(params.IntervalMS)+","+filter,
		"-frames:v", strconv.FormatInt(params.Columns*params.Rows, 10),
		"-start_number", "0",
		"-q:v", "3",
		"-y", filepath.Join(directory, spriteFramePattern),
	)
}

// spriteSinglePassPick is the single pass's select and fps, which pick one
// frame per interval of intervalMS (spriteSinglePassArgs).
func spriteSinglePassPick(intervalMS int64) string {
	return fmt.Sprintf("select='if(isnan(prev_selected_t),1,gt(floor(t*1000/%[1]d),floor(prev_selected_t*1000/%[1]d)))',"+
		"fps=fps=1000/%[1]d:round=down:eof_action=pass:start_time=0", intervalMS)
}

// spriteKeyframeTailMS is the longest stretch at the end of a source with no
// key frame that a complete single pass may leave without tiles.
const spriteKeyframeTailMS int64 = 20_000

// spritePassComplete reports whether a single pass that wrote tiles 0 to
// written-1 and exited cleanly reached the end of its source, so that the
// remaining tiles may be blank. Only the source's duration
// (params.DurationMS, the rendition's, set with the sprite's identity) tells
// a file that ended from a decoder that stopped early:
//
//   - A pass that wrote every tile is complete.
//   - The source has a tile for every interval that starts before its end,
//     expected = ceil(duration/interval) of them, at most every tile. fps
//     repeats a key frame until a newer one arrives, so only the slots after
//     the last key frame can go unwritten, as with the per-tile loop, where a
//     tile past the last key frame writes nothing. A pass may be short by
//     the slots of spriteKeyframeTailMS (rounded up), but by no more than a
//     tenth of expected (at least one slot): on a short source a 20s tail is
//     most of its tiles, and a pass that stopped there would leave them
//     blank. A pass short by no more than that is complete.
//   - A pass short by more than that, or one whose source duration is
//     unknown and that did not write every tile, is not: it may have
//     stopped early, and the per-tile loop redoes the sprite and proves
//     each missing tile. A source whose last key frame is further from its
//     end than that allows costs that loop, never blank tiles.
func spritePassComplete(written int64, params GenerateThumbnailParams) bool {
	tiles := params.Columns * params.Rows
	if written >= tiles {
		return true
	}
	if written < 1 || params.DurationMS < 1 || params.IntervalMS < 1 {
		return false
	}
	expected := min(tiles, (params.DurationMS+params.IntervalMS-1)/params.IntervalMS)
	tail := min((spriteKeyframeTailMS+params.IntervalMS-1)/params.IntervalMS, max(1, expected/10))
	return expected-written <= tail
}

// spriteFramesWritten is how many tiles from tile 0 on are written, without
// a gap.
func spriteFramesWritten(directory string, tiles int64) int64 {
	written := int64(0)
	for written < tiles && spriteFrameWritten(spriteFramePath(directory, written)) {
		written++
	}
	return written
}

// clearSpriteFrames removes everything a pass left in the scratch directory.
func clearSpriteFrames(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(directory, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (generator ffmpegGenerator) generateSprite(ctx context.Context, input, output string, params GenerateThumbnailParams) error {
	frameCount := params.Columns * params.Rows
	if frameCount < 1 || params.Width < 1 || params.Height < 1 || params.IntervalMS < 1 {
		return errors.New("invalid sprite parameters")
	}
	generator, err := generator.checkHardwareSource(ctx, input)
	if err != nil {
		return err
	}
	directory, err := os.MkdirTemp(filepath.Dir(output), "sprite-frames-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	if gate := generator.spriteLoopReason(ctx, input, params); gate.reason != "" {
		// A probe cut short by the job's own end reads no codec; that is
		// the job ending, not an unknown codec.
		if err := ctx.Err(); err != nil {
			return err
		}
		attributes := []any{"reason", gate.reason, "interval_ms", params.IntervalMS, "codec", gate.codec,
			"codec_source", gate.codecSource, "container", params.inspected.Container,
			"asset_id", params.assetID, "blob_id", params.blobID}
		if gate.errorClass != "" {
			attributes = append(attributes, "error_class", gate.errorClass)
		}
		slog.Info("a sprite grabs each tile on its own instead of in one pass", attributes...)
		if err := generator.grabSpriteFrames(ctx, input, directory, params); err != nil {
			return err
		}
	} else if err := generator.spriteInOnePass(ctx, input, directory, params); err != nil {
		return err
	}
	if generator.hwaccel != "" {
		// All hardware work has finished before the CPU-only mux.
		releaseBackgroundGPU(ctx)
		var release func()
		var err error
		ctx, release, err = backgroundExecutor(ctx, PlannedExecutor{}, false)
		if err != nil {
			return err
		}
		defer release()
	}
	return tileSpriteFrames(ctx, generator.path, directory, output, params.Columns, params.Rows)
}

// spriteInOnePass writes a sprite's tiles into directory with its single
// pass (spriteSinglePass), blanking the tiles past the end of a complete one,
// or, when the pass fell back, with the per-tile loop after it.
func (generator ffmpegGenerator) spriteInOnePass(ctx context.Context, input, directory string,
	params GenerateThumbnailParams) error {
	frameCount := params.Columns * params.Rows
	pass, err := generator.spriteSinglePass(ctx, input, directory, params)
	if err != nil {
		return err
	}
	if pass.fallback == "" {
		for rest := pass.written; rest < frameCount; rest++ {
			if err := writeBlankSpriteFrame(spriteFramePath(directory, rest), int(params.Width), int(params.Height)); err != nil {
				return err
			}
		}
		return nil
	}
	slog.Info("a single-pass sprite fell back to grabbing each tile", "reason", pass.fallback,
		"detail", pass.detail, "tiles_written", pass.written, "tiles", frameCount,
		"backend", string(hwgraph.ForHWAccel(generator.hwaccel)))
	if err := clearSpriteFrames(directory); err != nil {
		return err
	}
	return generator.grabSpriteFrames(ctx, input, directory, params)
}

// spriteSinglePassMaxIntervalMS is the longest tile interval a sprite makes
// in one pass. The pass's only sign of progress is a new tile,
// one interval of the source apart, and between two tiles it reads every
// packet of that interval (spriteSinglePassArgs says why not only the key
// frames') and decodes its key frames: a long interval, or a slow network
// filesystem, can go the stall timeout (or the job's deadline)
// without a tile while it is healthy, and be taken for a stalled GPU that
// quarantines the file, or a failure the per-tile loop never redoes. Each
// tile of the loop is one seek and one frame, however long the interval.
// Background sprites use max(10s, duration/400) (jobs), so 60s keeps the
// pass for sources up to about 6.7 hours; the interactive API allows
// intervals up to a day. 60s is two thirds of the default stall timeout
// (config.DefaultHardwareDecodeStallTimeout): a GPU pass must read an
// interval faster than that timeout, so an operator who shortens it
// should know a slow filesystem can make a healthy pass look stalled
// (docs/operations/background-admission.md).
const spriteSinglePassMaxIntervalMS int64 = 60_000

// spriteSinglePassCodecs are the video codecs a sprite makes in one pass:
// known inter-frame codecs, whose key frames are a small share of their
// frames, so decoding key frames only skips most of the file. A codec
// outside the list (an intra-only one such as mjpeg, prores, dnxhd or ffv1,
// where every frame is a key frame, or one this list does not know) gains
// nothing from it and gets the per-tile loop, as does an unknown codec.
var spriteSinglePassCodecs = map[string]bool{
	"h264": true, "hevc": true, "av1": true, "vp9": true, "vp8": true,
	"mpeg2video": true, "mpeg4": true, "vc1": true, "wmv3": true,
}

// Reasons a sprite skips its single pass for the per-tile loop
// (spriteLoopReason), as logged.
const (
	spriteLoopLongInterval       = "long_interval"
	spriteLoopUnknownCodec       = "unknown_codec"
	spriteLoopNotInterFrameCodec = "not_inter_frame_codec"
	// spriteLoopProbeTimeout and spriteLoopProbeFailed are a codec probe
	// that ran out of time or failed: the codec was never
	// read, which says nothing about the source. unknown_codec is a probe
	// that succeeded and reported no codec.
	spriteLoopProbeTimeout = "probe_timeout"
	spriteLoopProbeFailed  = "probe_failed"
)

// Where a sprite gate's codec came from (spriteGate.codecSource), as logged.
const (
	spriteCodecFromLayout     = "layout"
	spriteCodecFromInspection = "inspection"
	spriteCodecFromProbe      = "probe"
)

// spriteGateProbeTimeout bounds the FFprobe a software sprite's gate runs
// when neither a hardware probe nor the stored inspection gave the codec.
// It is the media inspector's own default (VELVET_FFPROBE_TIMEOUT, 20s):
// reading the header of a large file on a network filesystem with a cold
// cache can take longer than the 5s other layout probes allow, and a probe
// that timed out sent the sprite to the per-tile loop, about three times
// slower, as if its codec were unknown.
const spriteGateProbeTimeout = 20 * time.Second

// spriteGateProbe is the gate's FFprobe run; tests replace it.
var spriteGateProbe = probeVideoLayoutWithin

// spriteGate is a sprite's single-pass decision (spriteLoopReason): reason
// is why it must be made with the per-tile loop, "" when the pass is safe;
// codec is the source's codec as far as it was read, codecSource where it
// came from, and errorClass what kind of failure a failed probe was
// (classifyProbeFailure).
type spriteGate struct {
	reason, codec, codecSource, errorClass string
}

// spriteLoopReason is whether a sprite must be made with the per-tile loop
// (grabSpriteFrames) instead of its single pass, decided before any decode
// starts. A hardware generator has its source's layout already
// (checkHardwareSource), and that probe stays what its decision trusts; a
// software one uses the codec the source's media inspection stored (in
// FFprobe's codec_name, the same name the probe reads) and only without it
// reads the codec with FFprobe, once, when the interval allows the pass.
// A hardware generator whose layout probe read no codec takes the loop: the
// GPU trust decision never saw a codec, so a stored one must not start a
// pass on that GPU, and probing again would hold the device's background
// permit for another probe timeout.
func (generator ffmpegGenerator) spriteLoopReason(ctx context.Context, input string,
	params GenerateThumbnailParams) spriteGate {
	software := generator.hwaccel == ""
	gate := spriteGate{codec: generator.source.Codec, codecSource: spriteCodecFromLayout}
	if gate.codec == "" && software {
		gate.codec, gate.codecSource = params.inspected.Codec, spriteCodecFromInspection
	}
	if gate.codec == "" {
		gate.codecSource = ""
	}
	if params.IntervalMS > spriteSinglePassMaxIntervalMS {
		gate.reason = spriteLoopLongInterval
		return gate
	}
	if gate.codec == "" && software {
		if probe := generator.probeTool(); probe != "" {
			layout, err := spriteGateProbe(ctx, probe, input, spriteGateProbeTimeout)
			switch {
			case errors.Is(err, errProbeTimedOut):
				gate.reason, gate.errorClass = spriteLoopProbeTimeout, classifyProbeFailure(err)
				return gate
			case err != nil:
				gate.reason, gate.errorClass = spriteLoopProbeFailed, classifyProbeFailure(err)
				return gate
			}
			gate.codec, gate.codecSource = layout.codec, spriteCodecFromProbe
		}
	}
	switch {
	case gate.codec == "":
		gate.reason = spriteLoopUnknownCodec
	case !spriteSinglePassCodecs[gate.codec]:
		gate.reason = spriteLoopNotInterFrameCodec
	}
	return gate
}

// Reasons a single-pass sprite falls back to the per-tile loop, as logged.
const (
	spritePassFailed = "ffmpeg_failed"
	spritePassNoTile = "no_first_tile"
	spritePassShort  = "ended_short"
)

// spritePass is how a single-pass sprite ended: the tiles it wrote from
// tile 0 on, and, when the per-tile loop must redo the sprite, why
// (fallback, one of the spritePass* reasons) and what FFmpeg said (detail).
// fallback is "" when the pass is complete (spritePassComplete) and the
// remaining tiles are blank.
type spritePass struct {
	written          int64
	fallback, detail string
}

// spriteSinglePass writes a sprite's tiles into directory with one FFmpeg
// run (spriteSinglePassArgs). Its error is an outcome the per-tile loop must
// not retry on the GPU: a stall (no new tile for the stall timeout), a GPU
// decode error, a yield to playback, a busy decode slot, a paused device or
// quarantined file (each errors.Is errHardwareDecodeStalled, so software
// redoes the sprite, as after a tile of the loop), or the job's end.
func (generator ffmpegGenerator) spriteSinglePass(ctx context.Context, input, directory string,
	params GenerateThumbnailParams) (spritePass, error) {
	tiles := params.Columns * params.Rows
	passCtx, cancelPass := context.WithCancelCause(ctx)
	defer cancelPass(nil)
	var progress <-chan struct{}
	if generator.hwaccel != "" && generator.decode != nil {
		progress = generator.watchSpritePass(passCtx, cancelPass, directory, tiles, generator.decode.timeout())
	}
	// A hardware pass is one watched decode: it holds its device's decode
	// slot for the whole file, one longer run where the loop
	// held it for many short ones, and still gives it up to playback.
	output, runErr := generator.runProgressWatchedDecode(passCtx, "sprite single pass", hardwarestall.OperationSprite,
		progress, func(runCtx context.Context) *exec.Cmd {
			return mediaexec.FFmpeg(runCtx, generator.path, spriteSinglePassArgs(generator, input, directory, params)...)
		})
	if errors.Is(runErr, errHardwareDecodeStalled) {
		// The run's own outcome first: a stall pauses the device itself, and
		// the poll may then see it paused before the run returns.
		return spritePass{}, runErr
	}
	if refused := context.Cause(passCtx); runErr != nil && ctx.Err() == nil && errors.Is(refused, errHardwareDecodeStalled) {
		// The device paused, or the file was quarantined, while the pass
		// ran: software redoes the sprite, as the loop did at its next tile.
		return spritePass{}, refused
	}
	if err := ctx.Err(); err != nil {
		return spritePass{}, err
	}
	pass := spritePass{written: spriteFramesWritten(directory, tiles)}
	switch {
	case runErr != nil:
		pass.fallback, pass.detail = spritePassFailed, runErr.Error()
		if line := firstLine(string(output)); line != "" {
			pass.detail += ": " + line
		}
	case pass.written == 0:
		pass.fallback, pass.detail = spritePassNoTile, firstLine(string(output))
	case !spritePassComplete(pass.written, params):
		pass.fallback = spritePassShort
	}
	return pass, nil
}

// spritePassPollInterval is how often a hardware single pass looks for its
// next tile, at most a quarter of the stall timeout.
var spritePassPollInterval = time.Second

// watchSpritePass reports a hardware single pass's progress: each new tile
// file is progress, which re-arms the pass's stall timer
// (decodeWatch.progress). A new tile is the signal because it is the output
// the pass exists for, appears on every backend and FFmpeg build alike, and
// needs no second output stream beside the one the decode error watch reads;
// FFmpeg's -progress counters advance with the same output frames, so they
// would tell nothing sooner. Tiles are an interval of the source apart, so a
// pass is a stall only when the GPU decodes no interval's worth of key
// frames for the stall timeout. On each poll it also checks, as every tile of
// the per-tile loop did at launch, that the device has not paused and the
// file has not been quarantined meanwhile; if either happened it stops the
// pass with that refusal as passCtx's cause.
func (generator ffmpegGenerator) watchSpritePass(passCtx context.Context, cancelPass context.CancelCauseFunc,
	directory string, tiles int64, stallTimeout time.Duration) <-chan struct{} {
	progress := make(chan struct{}, 1)
	interval := min(spritePassPollInterval, stallTimeout/4)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		next := int64(0)
		for {
			select {
			case <-passCtx.Done():
				return
			case <-ticker.C:
			}
			if refused := generator.launchRefused(passCtx, "sprite single pass"); refused != nil {
				cancelPass(refused)
				return
			}
			advanced := false
			for next < tiles && spriteFrameWritten(spriteFramePath(directory, next)) {
				next, advanced = next+1, true
			}
			if advanced {
				select {
				case progress <- struct{}{}:
				default:
				}
			}
		}
	}()
	return progress
}

// firstLine is text's first line that is not blank.
func firstLine(text string) string {
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// grabSpriteFrames writes a sprite's tiles into directory one FFmpeg run per
// tile: the fallback of a single pass that failed or ended short.
func (generator ffmpegGenerator) grabSpriteFrames(ctx context.Context, input, directory string, params GenerateThumbnailParams) error {
	frameCount := params.Columns * params.Rows
	for index := int64(0); index < frameCount; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		framePath := filepath.Join(directory, fmt.Sprintf("frame-%04d.jpg", index))
		timestamp := float64(index*params.IntervalMS) / 1000
		result, runErr := generator.grabSpriteFrame(ctx, input, framePath, timestamp, params)
		if errors.Is(runErr, errHardwareDecodeStalled) {
			return runErr
		}
		if runErr != nil && index > 0 && generator.hwaccel != "" && ctx.Err() == nil {
			// A tile after the last keyframe or past the end writes nothing on
			// any decoder. If software writes this one, the GPU failed, so the
			// attempt fails and software redoes the sprite rather than leaving
			// the remaining tiles blank.
			// A missing tile ends this hardware pass. Either software proves
			// a decode failure or the remaining tiles are blank.
			releaseBackgroundGPU(ctx)
			softwareGenerator := ffmpegGenerator{path: generator.path}
			softwareCtx, release, admissionErr := backgroundExecutor(ctx, PlannedExecutor{Generator: softwareGenerator}, false)
			if admissionErr != nil {
				return admissionErr
			}
			software := mediaexec.FFmpeg(softwareCtx, generator.path,
				spriteFrameArgs(softwareGenerator, input, framePath, timestamp, params)...)
			softwareErr := runKillableCommand(softwareCtx, software)
			release()
			if softwareErr == nil && spriteFrameWritten(framePath) {
				return fmt.Errorf("extract sprite frame: %w: %s", runErr, strings.TrimSpace(string(result)))
			}
		}
		if runErr != nil || !spriteFrameWritten(framePath) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if index == 0 {
				detail := strings.TrimSpace(string(result))
				if runErr == nil {
					return fmt.Errorf("extract sprite frame: %s", detail)
				}
				return fmt.Errorf("extract sprite frame: %w: %s", runErr, detail)
			}
			for rest := index; rest < frameCount; rest++ {
				if err := writeBlankSpriteFrame(filepath.Join(directory, fmt.Sprintf("frame-%04d.jpg", rest)), int(params.Width), int(params.Height)); err != nil {
					return err
				}
			}
			break
		}
	}
	return nil
}

// grabSpriteFrame extracts one sprite tile. A hardware tile decodes one
// keyframe, so one that outlasts the stall timeout is a wedged GPU: it is
// killed, the breaker trips, and the attempt fails with
// errHardwareDecodeStalled so software redoes the sprite. Each hardware tile
// checks the breaker first, so a sprite already running when another decode
// trips it stops at its next tile the same way.
func (generator ffmpegGenerator) grabSpriteFrame(ctx context.Context, input, framePath string, timestamp float64,
	params GenerateThumbnailParams) ([]byte, error) {
	return generator.runWatchedDecode(ctx, "sprite tile at "+formatSeconds(timestamp), hardwarestall.OperationSprite, true, func(runCtx context.Context) *exec.Cmd {
		return mediaexec.FFmpeg(runCtx, generator.path, spriteFrameArgs(generator, input, framePath, timestamp, params)...)
	})
}

func tileSpriteFrames(ctx context.Context, ffmpegPath, directory, output string, columns, rows int64) error {
	tile := mediaexec.FFmpeg(ctx, ffmpegPath, "-nostdin", "-v", "error",
		"-framerate", "1", "-i", filepath.Join(directory, "frame-%04d.jpg"),
		"-vf", fmt.Sprintf("tile=%dx%d", columns, rows),
		"-frames:v", "1", "-q:v", "3", "-y", output)
	result, err := combinedOutputKillable(ctx, tile)
	if err != nil {
		return fmt.Errorf("tile sprite frames: %w: %s", err, strings.TrimSpace(string(result)))
	}
	return nil
}

func spriteFrameWritten(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

func writeBlankSpriteFrame(path string, width, height int) error {
	if width < 1 || height < 1 {
		return errors.New("invalid blank sprite frame")
	}
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return jpeg.Encode(file, imaging.New(width, height, color.Black), &jpeg.Options{Quality: 80})
}

func generateVTT(output string, params GenerateThumbnailParams) error {
	payload, err := renderVTT(params)
	if err != nil {
		return err
	}
	return os.WriteFile(output, []byte(payload), 0o600)
}

func renderVTT(params GenerateThumbnailParams) (string, error) {
	if params.IntervalMS < 1 || params.DurationMS < 1 || params.Width < 1 || params.Height < 1 || params.Columns < 1 {
		return "", errors.New("invalid VTT parameters")
	}
	var builder strings.Builder
	builder.WriteString("WEBVTT\n\n")
	for index, start := int64(0), int64(0); start < params.DurationMS; index, start = index+1, start+params.IntervalMS {
		end := min(start+params.IntervalMS, params.DurationMS)
		x := (index % params.Columns) * params.Width
		y := (index / params.Columns) * params.Height
		fmt.Fprintf(&builder, "%s --> %s\n../%s/content#xywh=%d,%d,%d,%d\n\n",
			formatVTTTime(start), formatVTTTime(end), params.SpriteAssetID, x, y, params.Width, params.Height)
	}
	return builder.String(), nil
}

func formatVTTTime(milliseconds int64) string {
	hours := milliseconds / 3_600_000
	minutes := (milliseconds / 60_000) % 60
	seconds := (milliseconds / 1_000) % 60
	return fmt.Sprintf("%02d:%02d:%02d.%03d", hours, minutes, seconds, milliseconds%1_000)
}

// videoLayout is the first video stream's codec, pixel format, profile, and
// size, each zero when it cannot be read.
type videoLayout struct {
	codec, pixelFormat, profile string
	width, height               int
}

// videoLayoutProbeTimeout bounds a layout probe that may fail quietly: an
// unreadable layout stays unknown (probeVideoLayout).
const videoLayoutProbeTimeout = 5 * time.Second

func probeVideoLayout(ctx context.Context, probePath, input string) videoLayout {
	layout, _ := probeVideoLayoutWithin(ctx, probePath, input, videoLayoutProbeTimeout)
	return layout
}

// errProbeTimedOut is a layout probe that ran past its own timeout while its
// caller's context was still live.
var errProbeTimedOut = errors.New("FFprobe timed out")

// probeVideoLayoutWithin reads the first video stream's layout with FFprobe
// within timeout. Its error is errProbeTimedOut when the probe's own timeout
// ended it, and otherwise FFprobe's (exec's) error, which never carries the
// input's path.
func probeVideoLayoutWithin(ctx context.Context, probePath, input string, timeout time.Duration) (videoLayout, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := mediaexec.FFprobe(probeCtx, probePath, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,pix_fmt,profile,width,height", "-of", "default=noprint_wrappers=1", input).Output()
	if err != nil {
		if ctx.Err() == nil && errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			return videoLayout{}, fmt.Errorf("%w after %s", errProbeTimedOut, timeout)
		}
		return videoLayout{}, err
	}
	return parseVideoLayout(string(output)), nil
}

// classifyProbeFailure is the kind of a failed FFprobe run, for logs: never the
// error's text, which may name a path.
// Its values are log fields, not job failure codes: its name keeps it out of
// the problem-report failure-code scan (problemreports.JobFailureCodes).
func classifyProbeFailure(err error) string {
	var exit *exec.ExitError
	switch {
	case errors.Is(err, errProbeTimedOut):
		return "timeout"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return "not_found"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.As(err, &exit):
		return "exit_status"
	}
	return "exec"
}

func parseVideoLayout(output string) videoLayout {
	var layout videoLayout
	for _, line := range strings.Split(output, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "codec_name":
			layout.codec = value
		case "pix_fmt":
			layout.pixelFormat = value
		case "profile":
			layout.profile = value
		case "width":
			layout.width, _ = strconv.Atoi(value)
		case "height":
			layout.height, _ = strconv.Atoi(value)
		}
	}
	return layout
}

func validStashPHashFrameDimensions(width, height int) bool {
	return width == stashPHashWidth && height > 0 && height <= stashPHashMaxHeight &&
		width <= stashPHashMaxPixels/height
}

func stashPHashMontage(frames []image.Image) (image.Image, error) {
	if len(frames) != stashPHashFrameCount {
		return nil, fmt.Errorf("Stash pHash requires %d frames", stashPHashFrameCount)
	}
	size := frames[0].Bounds().Size()
	if !validStashPHashFrameDimensions(size.X, size.Y) {
		return nil, errors.New("Stash pHash frame dimensions are invalid")
	}
	montage := imaging.New(size.X*stashPHashColumns, size.Y*stashPHashColumns, color.NRGBA{})
	for index, frame := range frames {
		if frame.Bounds().Size() != size {
			return nil, errors.New("Stash pHash frame dimensions do not match")
		}
		montage = imaging.Paste(montage, frame,
			image.Pt((index%stashPHashColumns)*size.X, (index/stashPHashColumns)*size.Y))
	}
	return montage, nil
}

type boundedCommandBuffer struct {
	bytes.Buffer
	limit int
}

func (buffer *boundedCommandBuffer) Write(payload []byte) (int, error) {
	if len(payload) > buffer.limit-buffer.Len() {
		return 0, errors.New("command output exceeded limit")
	}
	return buffer.Buffer.Write(payload)
}

func (generator ffmpegGenerator) sampleDHashes(ctx context.Context, input, output string, intervalMS int64) ([]uint64, error) {
	raw, err := os.CreateTemp(filepath.Dir(output), "fingerprint-raw-*.gray")
	if err != nil {
		return nil, err
	}
	rawPath := raw.Name()
	_ = raw.Close()
	defer os.Remove(rawPath)
	filter := fmt.Sprintf("setpts=PTS-STARTPTS,fps=1/%.3f,scale=9:8,format=gray", float64(intervalMS)/1000)
	command := mediaexec.FFmpeg(ctx, generator.path, "-nostdin", "-v", "error", "-i", input,
		"-vf", filter, "-f", "rawvideo", "-pix_fmt", "gray", "-y", rawPath)
	if combined, err := combinedOutputKillable(ctx, command); err != nil {
		return nil, fmt.Errorf("generate fingerprint frames: %w: %s", err, strings.TrimSpace(string(combined)))
	}
	file, err := os.Open(rawPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	frame := make([]byte, 9*8)
	hashes := make([]uint64, 0, 128)
	for len(hashes) < 10_000 {
		if _, err := io.ReadFull(reader, frame); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return nil, err
		}
		var hash uint64
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				hash <<= 1
				if frame[y*9+x] > frame[y*9+x+1] {
					hash |= 1
				}
			}
		}
		hashes = append(hashes, hash)
	}
	if len(hashes) == 0 {
		return nil, errors.New("no fingerprint frames were decoded")
	}
	return hashes, nil
}

func (generator ffmpegGenerator) generateHeatmap(ctx context.Context, input, output string, params GenerateThumbnailParams) error {
	if params.DurationMS < 1 || params.IntervalMS < 1 {
		return errors.New("invalid heatmap duration")
	}
	hashes, err := generator.sampleDHashes(ctx, input, output, params.IntervalMS)
	if err != nil {
		return err
	}
	bins := make([]float64, 100)
	for index := 1; index < len(hashes); index++ {
		bin := min(99, index*100/max(1, len(hashes)-1))
		bins[bin] += float64(bits.OnesCount64(hashes[index]^hashes[index-1])) / 64
	}
	var maximum float64
	for _, value := range bins {
		maximum = max(maximum, value)
	}
	if maximum > 0 {
		for index := range bins {
			bins[index] /= maximum
		}
	}
	payload, _ := json.Marshal(seekHeatmapDocument{Version: seekHeatmapVersion,
		DurationMS: params.DurationMS, Bins: bins})
	return os.WriteFile(output, payload, 0o600)
}

func (service *Service) materializeMediaInput(ctx context.Context, location storage.InspectionLocation, runtimeRoot string) (string, func(), error) {
	if assetstore.IsRemoteSource(location.SourceRoot) {
		return service.config.AssetStore.Materialize(ctx, location.SourceRoot, location.RelativePath, runtimeRoot)
	}
	return materializeMediaInput(ctx, location, runtimeRoot)
}

func materializeMediaInput(ctx context.Context, location storage.InspectionLocation, scratchRoot string) (string, func(), error) {
	archivePath, err := safeMediaPath(location.SourceRoot, location.RelativePath)
	if err != nil || location.ArchiveMemberPath == "" {
		return archivePath, func() {}, err
	}
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", func() {}, fmt.Errorf("open archive source: %w", err)
	}
	defer reader.Close()
	for _, member := range reader.File {
		if filepath.ToSlash(filepath.Clean(member.Name)) != location.ArchiveMemberPath ||
			member.FileInfo().IsDir() || member.UncompressedSize64 > 64<<20 {
			continue
		}
		stream, err := member.Open()
		if err != nil {
			return "", func() {}, fmt.Errorf("open archive member: %w", err)
		}
		temporary, err := os.CreateTemp(scratchRoot, "archive-member-*"+filepath.Ext(location.ArchiveMemberPath))
		if err != nil {
			_ = stream.Close()
			return "", func() {}, fmt.Errorf("stage archive member: %w", err)
		}
		written, copyErr := io.Copy(temporary,
			io.LimitReader(&contextReader{ctx: ctx, reader: stream}, 64<<20+1))
		closeErr := temporary.Close()
		streamErr := stream.Close()
		if copyErr != nil || closeErr != nil || streamErr != nil || written > 64<<20 {
			_ = os.Remove(temporary.Name())
			return "", func() {}, errors.New("stage archive member")
		}
		return temporary.Name(), func() { _ = os.Remove(temporary.Name()) }, nil
	}
	return "", func() {}, errors.New("archive member is unavailable")
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader *contextReader) Read(buffer []byte) (int, error) {
	select {
	case <-reader.ctx.Done():
		return 0, reader.ctx.Err()
	default:
		return reader.reader.Read(buffer)
	}
}

func safeMediaPath(root, relative string) (string, error) {
	canonicalRoot, err := sourceroot.Resolve(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(canonicalRoot, filepath.Clean(relative))
	canonical, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(canonicalRoot, canonical)
	if err != nil || rel == ".." || filepath.IsAbs(rel) || (len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator)) {
		return "", errors.New("source outside configured root")
	}
	return canonical, nil
}
