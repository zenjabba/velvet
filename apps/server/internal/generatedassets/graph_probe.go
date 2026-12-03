package generatedassets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/stereopreview"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
)

// Capability probes per graph. Detection proves that a backend's
// decoder and encoder are packaged; it does not prove that a graph, such as
// scale_cuda then hwdownload or vpp_qsv's crop, runs on this machine's
// driver. So before an operation's GPU graph is used on a device, it runs
// once on a one-frame synthetic clip. The result is kept per FFmpeg build,
// device and operation, in memory: a new build or a restart probes again.
//
//   - A pass lets the graph run on that device for the life of the build.
//   - A failure disables only that operation's graph on that device, which
//     the planner then passes over (the next device, else software); other
//     operations and other devices are untouched. A failure is probed again
//     after graphProbeRetryAfter, as a driver can recover.
//   - A probe is prepared first, under a deadline of its own: the shared
//     one-frame clip is made (or waited for) and, for a pHash probe, the
//     software reference frame is decoded. Running out of it is
//     probe_source_unavailable and never touches the device: it is CPU work.
//   - The hardware run then has graphProbeTimeout of its own. One still
//     running then produced no output from one frame: it is a stall of that
//     device, so its breaker trips (output progress is the only signal, for
//     every vendor). Nothing else a probe does trips a breaker.
//   - A pHash frame grab probe passes only if the hardware frame is
//     byte-for-byte the software frame.
//   - A graph that encodes on the GPU (playback's transcode) is run in each
//     of the encoder's modes (hwgraph.EncodeModes) in order, the defaults
//     first, and stops at the first that passes: that mode is the result's,
//     and every encode on the device uses it (transcode.VideoEncoder). Only
//     a failure that a mode can cause (the encoder refused to open, the run
//     failed, its output was wrong) moves on to the next mode; a timeout, a
//     busy device or a missing clip ends the probe as before. Each mode gets
//     the bounds of a whole probe's run, so a probe of n modes takes at most
//     n of them.
const (
	graphProbeTimeout    = 20 * time.Second
	graphProbeRetryAfter = time.Hour
	// graphProbeValidationTimeout bounds checking a probe's output with
	// software tools, apart from its hardware run.
	graphProbeValidationTimeout = 20 * time.Second
)

// errProbeValidation marks a probe whose output could not be checked, or
// failed the check: a graph failure, never a device stall.
var errProbeValidation = errors.New("graph output check failed")

// errProbeAdmission means the probe never acquired the device.
var errProbeAdmission = errors.New("graph probe device slot unavailable")

// errPixelParity marks a hardware pHash frame that differs from software.
var errPixelParity = errors.New("hardware frame differs from the software frame")

// GraphProbe is one probe result.
type GraphProbe struct {
	Passed   bool
	Reason   string
	Duration time.Duration
	At       time.Time
	// EncodeMode is the encoder mode a graph that encodes on the GPU passed
	// in (hwgraph.EncodeModes); "" for a graph that does not, or a failure.
	EncodeMode string
	// ModeFailures are the modes tried before the one that passed, or every
	// mode tried when none did, each with its failure's reason code.
	ModeFailures []EncodeModeFailure
}

// EncodeModeFailure is one encoder mode a probe tried that did not pass.
type EncodeModeFailure struct {
	Mode, Reason string
}

// graphWorkload is what one run of an operation's graph works on: the probe's
// one-frame clip, or the smoke harness's source.
type graphWorkload struct {
	input  string
	layout videoLayout
	// durationMS is the source's duration (a seek video covers it).
	durationMS int64
	// segments and segmentMS are a preview's samples; tiles a sprite's.
	segments  []int64
	segmentMS int64
	tiles     []float64
	// stereo is a stereo preview plan, nil for a flat source.
	stereo *stereopreview.Layout
	// transcodeFrames bounds a playback transcode run (0: transcodeSeconds).
	transcodeFrames  int
	transcodeSeconds float64
	// fullPHash computes the whole Stash pHash on hardware and software and
	// compares the values; otherwise one frame's bytes are compared.
	// phashReference, when set, is the software value, computed once.
	fullPHash      bool
	phashReference *uint64
	// phashSamples, when set, times grabbing these frames (seconds) on the
	// generator alone, as a background speed measurement does.
	phashSamples []float64
	// phashFrameReference is a pHash probe's software frame, decoded while
	// the probe is prepared, so the hardware run decodes only on the GPU.
	phashFrameReference []byte
	// probe marks a capability probe (its own deadline bounds it).
	probe bool
}

// graphRunner runs one operation's graph with generator.
type graphRunner func(ctx context.Context, generator ffmpegGenerator, operation hwgraph.Operation,
	work graphWorkload, directory string) error

// graphProber runs and remembers the probes.
type graphProber struct {
	ffmpegPath, ffprobePath, scratchRoot string
	// run runs a graph's hardware commands; validate checks what they wrote.
	run, validate graphRunner
	now           func() time.Time
	// timeout bounds a probe's hardware run (graphProbeTimeout when zero).
	timeout time.Duration
	// validationTimeout bounds checking a probe's output, apart from its
	// hardware run (graphProbeValidationTimeout when zero).
	validationTimeout time.Duration
	// reference decodes a pHash probe's software frame while it is
	// prepared (softwarePHashReference when nil).
	reference func(context.Context, ffmpegGenerator, graphWorkload) ([]byte, error)

	// base bounds every probe; close cancels it, so a probe never outlives
	// the service and a probe cut short by shutdown records nothing.
	base   context.Context
	cancel context.CancelFunc
	budget *BackgroundBudget // capability probes take only a device slot

	mu       sync.Mutex
	warming  sync.WaitGroup
	closed   bool
	results  map[string]GraphProbe
	inflight map[string]chan struct{}
	// passedOnce are the graphs that passed on their device at least once on
	// this build, kept apart from results: a recheck that fails replaces the
	// result, but the graph stays one the device is expected to pass, so the
	// recovery check after the cooldown runs it again.
	passedOnce map[string]bool

	// speeds are the background speed measurements, next to the probes and
	// keyed the same way plus the source class (see graph_speed.go);
	// speedFailures the failed ones, retried after graphProbeRetryAfter.
	speeds        map[string]GraphSpeed
	speedFailures map[string]time.Time
	measuring     map[string]chan struct{}
	// timeRun, when set, stands for one timed run of a graph (tests).
	timeRun func(context.Context, ffmpegGenerator, hwgraph.Operation, graphWorkload) (time.Duration, error)

	sourceSlot chan struct{}
	source     graphWorkload
	sourceDir  string
}

func newGraphProber(ffmpegPath, ffprobePath, scratchRoot string) *graphProber {
	base, cancel := context.WithCancel(context.Background())
	return &graphProber{ffmpegPath: ffmpegPath, ffprobePath: ffprobePath, scratchRoot: scratchRoot,
		run: runGraphCommands, validate: validateGraphOutput, base: base, cancel: cancel,
		results:  make(map[string]GraphProbe),
		inflight: make(map[string]chan struct{}), speeds: make(map[string]GraphSpeed),
		speedFailures: make(map[string]time.Time), measuring: make(map[string]chan struct{}),
		sourceSlot: make(chan struct{}, 1)}
}

func (prober *graphProber) probeTimeout() time.Duration {
	if prober.timeout > 0 {
		return prober.timeout
	}
	return graphProbeTimeout
}

func (prober *graphProber) probeValidationTimeout() time.Duration {
	if prober.validationTimeout > 0 {
		return prober.validationTimeout
	}
	return graphProbeValidationTimeout
}

func (prober *graphProber) clock() time.Time {
	if prober.now != nil {
		return prober.now()
	}
	return time.Now()
}

// graphProbeKey is a probe's cache key: the FFmpeg build (with its runtime
// identity), the device and the operation, and for playback's transcode the
// encoder modes it chooses among, so a result chosen from one mode list is
// never read against another.
func graphProbeKey(buildDigest string, capability Capability, operation hwgraph.Operation) string {
	key := buildDigest + "\x00" + capability.Backend + "\x00" + capability.DeviceID + "\x00" + string(operation)
	if operation == hwgraph.PlaybackTranscode || operation == hwgraph.PlaybackEncode {
		key += "\x00modes=" + hwgraph.EncodeModeSignature(hwgraph.Backend(capability.Backend))
	}
	return key
}

// cached is the remembered result of a key.
func (prober *graphProber) cached(key string) (GraphProbe, bool) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	result, known := prober.results[key]
	return result, known
}

// passed reports whether the graph may run: a remembered pass, or a fresh
// one when sync and the result is unknown or a failure is due a retry.
// Without sync an unknown result is probed in the background and counts as a
// pass when unknownPasses; a failure stays a failure until its retry has
// passed.
func (prober *graphProber) passed(ctx context.Context, key string, generator ffmpegGenerator,
	operation hwgraph.Operation, sync, unknownPasses bool) bool {
	result, known := prober.cached(key)
	if known && (result.Passed || prober.clock().Sub(result.At) < graphProbeRetryAfter) {
		return result.Passed
	}
	if !sync {
		if done, started := prober.begin(key); started {
			go prober.execute(key, done, generator, operation)
		}
		return !known && unknownPasses
	}
	result, recorded := prober.probe(ctx, key, generator, operation)
	return recorded && result.Passed
}

// begin registers key's probe as running before it starts, so close always
// waits for it. started is false when one already runs (done is then that
// run's channel) or the prober is closed (done is nil).
func (prober *graphProber) begin(key string) (done chan struct{}, started bool) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	if prober.closed {
		return nil, false
	}
	if running, ok := prober.inflight[key]; ok {
		return running, false
	}
	done = make(chan struct{})
	prober.inflight[key] = done
	return done, true
}

// probe runs key's probe, or waits for the run already going, and returns
// its result; recorded is false when no result could be had (the device was
// paused, the prober closed, or ctx ended while waiting for another run).
func (prober *graphProber) probe(ctx context.Context, key string, generator ffmpegGenerator,
	operation hwgraph.Operation) (GraphProbe, bool) {
	done, started := prober.begin(key)
	if !started {
		if done == nil {
			return GraphProbe{}, false
		}
		select {
		case <-done:
		case <-ctx.Done():
			return GraphProbe{}, false
		}
		return prober.cached(key)
	}
	return prober.execute(key, done, generator, operation)
}

// execute bounds the whole probe. Preparation, the device slot wait and
// the hardware run each get a probe timeout, and validation gets its own.
// Only the hardware run overrunning its deadline trips the breaker.
func (prober *graphProber) execute(key string, done chan struct{}, generator ffmpegGenerator,
	operation hwgraph.Operation) (GraphProbe, bool) {
	defer func() {
		prober.mu.Lock()
		delete(prober.inflight, key)
		prober.mu.Unlock()
		close(done)
	}()
	startedAt := prober.clock()
	modes, encodes := probeEncodeModes(generator, operation)
	// Preparation, then per mode the device slot wait, the hardware run and
	// its validation: a mode's run never meets the whole probe's deadline
	// first, which would read as the device stalling.
	ctx, cancel := context.WithTimeout(prober.base, prober.probeTimeout()+
		time.Duration(len(modes))*(2*prober.probeTimeout()+prober.probeValidationTimeout()))
	defer cancel()
	work, err := prober.prepare(ctx, generator, operation)
	chosen := ""
	var failures []EncodeModeFailure
	if err == nil {
		for _, mode := range modes {
			run := generator
			if encodes {
				run = generator.withEncodeMode(mode.ID)
			}
			err = prober.runHardware(ctx, run, operation, work)
			if err == nil {
				if encodes {
					chosen = mode.ID
				}
				break
			}
			if !encodes {
				break
			}
			reason := graphProbeReason(err)
			failures = append(failures, EncodeModeFailure{Mode: mode.ID, Reason: reason})
			slog.Debug("hardware graph probe: encoder mode did not pass", "backend", hwgraph.ForHWAccel(generator.hwaccel),
				"device", generator.device, "operation", operation, "encode_mode", mode.ID, "reason", reason)
			if !modeCanCause(reason) {
				break
			}
		}
	}
	if prober.base.Err() != nil {
		// Shut down mid-probe: that says nothing about the graph.
		return GraphProbe{}, false
	}
	if errors.Is(err, errProbeAdmission) ||
		(errors.Is(err, errHardwareDecodeStalled) && !errors.Is(err, context.DeadlineExceeded)) {
		// The device was busy or paused: the probe says nothing about the
		// graph, so nothing is recorded.
		return GraphProbe{}, false
	}
	result := GraphProbe{Passed: err == nil, Duration: prober.clock().Sub(startedAt), At: prober.clock(),
		EncodeMode: chosen, ModeFailures: failures}
	backend := hwgraph.ForHWAccel(generator.hwaccel)
	if err != nil {
		result.Reason = graphProbeReason(err)
	}
	// One line per device and operation; each mode's attempt logs at debug.
	if operation == hwgraph.PlaybackEncode {
		// The mode the CPU-decode graph ran in, so readiness can require
		// playback's current mode (CPUDecodePlaybackReady).
		result.EncodeMode = encodeModeID(generator.encodeMode)
		logCPUDecodeProbe(generator, result, err)
	} else if err != nil {
		attributes := []any{"backend", backend, "device", generator.device, "operation", operation,
			"reason", result.Reason}
		if encodes {
			attributes = append(attributes, "encode_modes_failed", describeModeFailures(failures))
		}
		slog.Warn("hardware graph probe failed; this operation's GPU graph is disabled on this device",
			append(attributes, "detail", truncateDetail(err.Error(), 400))...)
	} else {
		attributes := []any{"backend", backend, "device", generator.device, "operation", operation,
			"duration", result.Duration.Round(time.Millisecond).String()}
		if encodes {
			attributes = append(attributes, "encode_mode", chosen)
			if len(failures) > 0 {
				attributes = append(attributes, "encode_modes_failed", describeModeFailures(failures))
			}
		}
		slog.Info("hardware graph probe passed", attributes...)
	}
	prober.mu.Lock()
	prober.results[key] = result
	if result.Passed {
		if prober.passedOnce == nil {
			prober.passedOnce = make(map[string]bool)
		}
		prober.passedOnce[key] = true
	}
	prober.mu.Unlock()
	return result, true
}

// encodeModeID names mode, the encoder's defaults for "".
func encodeModeID(mode string) string {
	if mode == "" {
		return hwgraph.DefaultEncodeMode
	}
	return mode
}

// logCPUDecodeProbe logs, once per device, how its CPU-decode playback
// probe settled. The graph is internal: no client sees it.
func logCPUDecodeProbe(generator ffmpegGenerator, result GraphProbe, err error) {
	attributes := []any{"backend", hwgraph.ForHWAccel(generator.hwaccel),
		"device", hardwarestall.DeviceKey(generator.hwaccel, generator.device), "passed", result.Passed,
		"reason", result.Reason, "encode_mode", result.EncodeMode}
	if err == nil {
		slog.Info("CPU-decode playback probe passed", attributes...)
		return
	}
	slog.Warn("CPU-decode playback probe failed; playback cannot fall back to a CPU decode on this device",
		append(attributes, "detail", truncateDetail(err.Error(), 400))...)
}

// probeEncodeModes are the encoder modes operation's graph is probed in on
// generator's device: every mode of its backend's hardware encoder when the
// graph encodes on the GPU (encodes), else the one run as it is.
func probeEncodeModes(generator ffmpegGenerator, operation hwgraph.Operation) (modes []hwgraph.EncodeMode, encodes bool) {
	if generator.hwaccel == "" || operation != hwgraph.PlaybackTranscode {
		return []hwgraph.EncodeMode{{ID: hwgraph.DefaultEncodeMode}}, false
	}
	graph := generator.graph(operation)
	if graph.Encode != hwgraph.GPU {
		return []hwgraph.EncodeMode{{ID: hwgraph.DefaultEncodeMode}}, false
	}
	return hwgraph.EncodeModes(graph.Backend), true
}

// modeCanCause reports whether a failure with reason is the encoder mode's,
// so the next mode is worth trying: only the encoder's own refusal to open.
// Anything else (a timeout, a driver error, a reset, a bad output, a missing
// clip) would fail or harm every mode alike, and trying more modes would only
// run the device again.
func modeCanCause(reason string) bool {
	return reason == "encoder_open_failed"
}

// describeModeFailures is "mode:reason" for each failed mode, for a log.
func describeModeFailures(failures []EncodeModeFailure) string {
	parts := make([]string, len(failures))
	for index, failure := range failures {
		parts[index] = failure.Mode + ":" + failure.Reason
	}
	return strings.Join(parts, ",")
}

// passedBefore reports whether key's graph passed at least once, whatever
// its latest result.
func (prober *graphProber) passedBefore(key string) bool {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	return prober.passedOnce[key]
}

// prepare makes (or waits for) the one-frame clip and, for a hardware pHash
// probe, decodes the software reference frame, under a deadline of its own.
// Any failure, a timeout included, is errProbeSource: CPU work that says
// nothing about the device.
func (prober *graphProber) prepare(ctx context.Context, generator ffmpegGenerator,
	operation hwgraph.Operation) (graphWorkload, error) {
	ctx, cancel := context.WithTimeout(ctx, prober.probeTimeout())
	defer cancel()
	work, err := prober.probeSource(ctx)
	if err != nil {
		return graphWorkload{}, err
	}
	if operation == hwgraph.PHashFrame && generator.hwaccel != "" {
		decode := prober.reference
		if decode == nil {
			decode = softwarePHashReference
		}
		reference, err := decode(ctx, generator, work)
		if err != nil {
			return graphWorkload{}, fmt.Errorf("%w: software reference frame: %w", errProbeSource, err)
		}
		work.phashFrameReference = reference
	}
	return work, nil
}

// softwarePHashReference decodes the pHash probe's frame in software.
func softwarePHashReference(ctx context.Context, generator ffmpegGenerator, work graphWorkload) ([]byte, error) {
	software := ffmpegGenerator{path: generator.path, probePath: generator.probePath, normalPriority: true}
	frame, err := software.grabStashPHashFrame(ctx, work.input, 0, false, 0)
	return frame.bmp, err
}

// runHardware runs a prepared probe's graph on generator under its own
// graphProbeTimeout, then checks its output under a bound of its own.
// Only the hardware commands overrunning their deadline trip
// the device's breaker: they produced no output from one frame on the GPU.
// A check that fails or never answers fails the graph, as
// errProbeValidation, and leaves the device alone.
func (prober *graphProber) runHardware(probeCtx context.Context, generator ffmpegGenerator,
	operation hwgraph.Operation, work graphWorkload) error {
	timeout := prober.probeTimeout()
	directory, err := os.MkdirTemp(prober.scratch(), "velvet-graph-probe-run-")
	if err != nil {
		return fmt.Errorf("%w: %w", errProbeSource, err)
	}
	defer os.RemoveAll(directory)
	// The probe already knows its clip's layout, so its hardware commands
	// run without asking FFprobe for it: no CPU work counts against the
	// hardware deadline.
	hardware := generator
	if work.layout.codec != "" {
		hardware = generator.withSourceLayout(work.layout)
		hardware.probePath = ""
	}
	release := func() {}
	if prober.budget != nil && hardware.hwaccel != "" {
		waitCtx, cancelWait := context.WithTimeout(probeCtx, timeout)
		_, release, err = prober.budget.wait(waitCtx, hardwarestall.DeviceKey(hardware.hwaccel, hardware.device), 1)
		cancelWait()
		if err != nil {
			return fmt.Errorf("%w: %w", errProbeAdmission, err)
		}
	}
	if err := probeCtx.Err(); err != nil {
		release()
		return fmt.Errorf("%w: %w", errProbeAdmission, err)
	}
	ctx, cancel := context.WithTimeout(probeCtx, timeout)
	err = prober.run(ctx, hardware, operation, work, directory)
	overran := errors.Is(ctx.Err(), context.DeadlineExceeded)
	cancel()
	release()
	if overran {
		if generator.decode != nil && generator.hwaccel != "" && probeChecksDevice(operation) {
			stallOperation := graphStallOperation(operation)
			// A probe decodes its synthetic clip, never a library file: the
			// device is to blame (prober.base carries no file).
			generator.decode.trip(prober.base, hardwarestall.Stall{Device: hardwarestall.DeviceKey(generator.hwaccel, generator.device),
				Backend: string(hwgraph.ForHWAccel(generator.hwaccel)),
				Reason:  "capability probe of " + string(operation) + " produced no output within " + timeout.String(),
				Trigger: hardwarestall.TriggerProbeTimeout, Operation: stallOperation,
				Media: hardware.stallMedia(stallOperation), Timeout: timeout})
		}
		return fmt.Errorf("%w: no output from one frame within %s", context.DeadlineExceeded, timeout)
	}
	if err != nil {
		return err
	}
	checkCtx, cancelCheck := context.WithTimeout(probeCtx, prober.probeValidationTimeout())
	defer cancelCheck()
	if err := prober.validate(checkCtx, generator, operation, work, directory); err != nil {
		return fmt.Errorf("%w: %w", errProbeValidation, err)
	}
	return nil
}

// probeChecksDevice reports whether operation's probe speaks for its
// device's health, so its failure may pause the device or hold back its
// recovery: every graph's but the CPU-decode playback fallback's, whose
// failure only makes that fallback not ready (CPUDecodePlaybackReady).
func probeChecksDevice(operation hwgraph.Operation) bool {
	return operation != hwgraph.PlaybackEncode
}

func graphProbeReason(err error) string {
	switch {
	case errors.Is(err, errProbeSource):
		return "probe_source_unavailable"
	case errors.Is(err, errProbeValidation):
		return "probe_validation_failed"
	case errors.Is(err, context.DeadlineExceeded):
		return "probe_timeout"
	case errors.Is(err, errPixelParity):
		return "pixel_parity_mismatch"
	case errors.Is(err, errHardwareUnsupported):
		return "source_unsupported"
	case errors.Is(err, errEncoderOpen):
		return "encoder_open_failed"
	}
	return "probe_failed"
}

// errEncoderOpen marks a run whose encoder refused to open: the driver
// rejected the encoder's parameters, which another encoder mode may not.
var errEncoderOpen = errors.New("the encoder refused to open")

// encoderOpenMarkers are FFmpeg's own messages (fftools) when an encoder
// refuses to open, whatever its vendor. "Error initializing output stream" is
// not one: FFmpeg prints it for output failures that no encoder mode causes.
var encoderOpenMarkers = []string{"error while opening encoder", "could not open encoder"}

func encoderRefused(output []byte) bool {
	text := strings.ToLower(string(output))
	for _, marker := range encoderOpenMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func truncateDetail(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		return value[:limit] + "…"
	}
	return value
}

func (prober *graphProber) scratch() string {
	if prober.scratchRoot != "" {
		if err := os.MkdirAll(prober.scratchRoot, 0o700); err == nil {
			return prober.scratchRoot
		}
	}
	return os.TempDir()
}

var errProbeSource = errors.New("probe source unavailable")

// probeFrames is the probe clip's length: one second at 25 fps, keyframes
// every 12 frames (syntheticWorkload). A seek video decodes keyframes only
// through fps=2, which emits nothing from a clip with one keyframe, so a
// one-frame clip made an empty seek video every graph "passed" (review
// round 1, #10).
const probeFrames = 25

// probeSource makes, once, the short synthetic clip every probe decodes:
// 640x320 H.264 High 4:2:0, side-by-side frames for the stereo crop.
func (prober *graphProber) probeSource(ctx context.Context) (graphWorkload, error) {
	select {
	case prober.sourceSlot <- struct{}{}:
	case <-ctx.Done():
		return graphWorkload{}, fmt.Errorf("%w: %w", errProbeSource, ctx.Err())
	}
	defer func() { <-prober.sourceSlot }()
	if prober.sourceDir != "" {
		return prober.source, nil
	}
	directory, err := os.MkdirTemp(prober.scratch(), "velvet-graph-probe-")
	if err != nil {
		return graphWorkload{}, fmt.Errorf("%w: %w", errProbeSource, err)
	}
	input := filepath.Join(directory, "probe.mp4")
	work, err := syntheticWorkload(ctx, prober.ffmpegPath, input, "640x320", probeFrames, true)
	if err != nil {
		_ = os.RemoveAll(directory)
		return graphWorkload{}, err
	}
	work.probe = true
	prober.source, prober.sourceDir = work, directory
	return work, nil
}

// syntheticWorkload writes an H.264 test clip of size and frames (25 fps)
// to input and describes it. A stereo clip is planned as a side-by-side
// VR180 source. A clip under two seconds has a keyframe every 12 frames, so
// a keyframe-only seek video still gets several; a longer one every 25.
func syntheticWorkload(ctx context.Context, ffmpegPath, input, size string, frames int, stereo bool) (graphWorkload, error) {
	gop := "25"
	if frames < 50 {
		gop = "12"
	}
	command := mediaexec.FFmpeg(ctx, ffmpegPath, "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"testsrc2=size="+size+":rate=25", "-frames:v", strconv.Itoa(frames), "-c:v", "libx264", "-profile:v", "high",
		"-pix_fmt", "yuv420p", "-g", gop, "-y", input)
	if output, err := combinedOutputKillable(ctx, command); err != nil {
		return graphWorkload{}, fmt.Errorf("%w: %w (%s)", errProbeSource, err, strings.TrimSpace(string(output)))
	}
	width, height, _ := strings.Cut(size, "x")
	w, _ := strconv.Atoi(width)
	h, _ := strconv.Atoi(height)
	durationMS := int64(frames) * 40
	work := graphWorkload{input: input, layout: videoLayout{codec: "h264", pixelFormat: "yuv420p", profile: "High",
		width: w, height: h}, durationMS: max(durationMS, 1_000), segments: []int64{0}, segmentMS: 40,
		tiles: []float64{0}, transcodeFrames: 1}
	if stereo {
		layout, err := stereopreview.Plan(stereopreview.Source{Width: int64(w), Height: int64(h),
			Projection: "equirectangular_180", StereoLayout: "side_by_side"}, stereopreview.MinEyeSize, 90)
		if err != nil {
			return graphWorkload{}, fmt.Errorf("%w: plan the stereo probe: %w", errProbeSource, err)
		}
		work.stereo = &layout
	}
	return work, nil
}

// runGraphOperation runs operation's graph once with generator, through the
// same builders the jobs use, and checks what it wrote (the smoke harness
// and the real-GPU tests; a probe runs the two apart, see runHardware).
func runGraphOperation(ctx context.Context, generator ffmpegGenerator, operation hwgraph.Operation,
	work graphWorkload, directory string) error {
	if err := runGraphCommands(ctx, generator, operation, work, directory); err != nil {
		return err
	}
	return validateGraphOutput(ctx, generator, operation, work, directory)
}

// graphOutputs names the files operation's graph writes in a directory.
const (
	graphPreviewOutput   = "preview.mp4"
	graphCoverOutput     = "cover.jpg"
	graphStereoOutput    = "stereo.mp4"
	graphSeekOutput      = "seek.mp4"
	graphTranscodeOutput = "transcode.mp4"
)

func graphTileOutput(index int) string { return fmt.Sprintf("tile-%04d.jpg", index) }

// coverProbeParams is the cover frame a graph run renders.
func coverProbeParams(work graphWorkload) GenerateThumbnailParams {
	return GenerateThumbnailParams{AssetType: "thumbnail", Width: 320, Height: 180, capabilityProbe: work.probe}
}

// runGraphCommands runs operation's FFmpeg commands with generator and
// nothing else: their output is checked by validateGraphOutput.
func runGraphCommands(ctx context.Context, generator ffmpegGenerator, operation hwgraph.Operation,
	work graphWorkload, directory string) error {
	output := func(name string) string { return filepath.Join(directory, name) }
	// A job's generator learns its source's layout before it builds a graph
	// (checkHardwareSource); a 10-bit surface is copied off as p010le only
	// when it does, so a run of the bare builders learns it here.
	if generator.hwaccel != "" && generator.source.Codec == "" && work.layout.codec != "" {
		generator = generator.withSourceLayout(work.layout)
	}
	switch operation {
	case hwgraph.PreviewSegments:
		return generator.generateSegmentedPreview(ctx, work.input, output(graphPreviewOutput), GenerateThumbnailParams{
			AssetType: string(storage.SeekAssetPreview), SegmentStarts: work.segments, SegmentMS: work.segmentMS,
			Width: 320, Height: 180})
	case hwgraph.SpriteTile:
		for index, timestamp := range work.tiles {
			result, err := generator.grabSpriteFrame(ctx, work.input, output(graphTileOutput(index)), timestamp,
				GenerateThumbnailParams{Width: 160, Height: 90})
			if err != nil {
				return fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(result)))
			}
		}
		return nil
	case hwgraph.CoverFrame:
		return generator.Generate(ctx, work.input, output(graphCoverOutput), coverProbeParams(work))
	case hwgraph.StereoEyeCrop:
		if work.stereo == nil {
			return nil
		}
		return generator.generateStereoPreview(ctx, work.input, output(graphStereoOutput), GenerateThumbnailParams{
			AssetType: string(storage.SeekAssetStereoPreview), SegmentStarts: work.segments, SegmentMS: work.segmentMS,
			Stereo: work.stereo})
	case hwgraph.SeekVideo:
		eye := ""
		if work.stereo != nil {
			eye = storage.SeekVideoEyeLeftHalf
		}
		return generator.generateSeekVideo(ctx, work.input, output(graphSeekOutput), GenerateThumbnailParams{
			AssetType: string(storage.SeekAssetVideo), Width: 160, Height: 160, DurationMS: work.durationMS,
			Eye: eye})
	case hwgraph.PHashFrame:
		if len(work.phashSamples) > 0 {
			return grabPHashSamples(ctx, generator, work)
		}
		return runPHashGraph(ctx, generator, work, directory)
	case hwgraph.PlaybackTranscode, hwgraph.PlaybackEncode:
		return runTranscodeGraph(ctx, generator, work, output(graphTranscodeOutput), operation)
	}
	return fmt.Errorf("unknown graph operation %q", operation)
}

// validateGraphOutput checks what operation's graph wrote: a decoded video
// or image of the recipe's codec, size and frames, never
// merely a non-empty file. It runs software tools only.
func validateGraphOutput(ctx context.Context, generator ffmpegGenerator, operation hwgraph.Operation,
	work graphWorkload, directory string) error {
	output := func(name string) string { return filepath.Join(directory, name) }
	probe := generator.probeTool()
	switch operation {
	case hwgraph.PreviewSegments:
		return requireVideo(ctx, probe, output(graphPreviewOutput), videoShape{maxWidth: 320, maxHeight: 180,
			minFrames: len(work.segments)})
	case hwgraph.SpriteTile:
		for index := range work.tiles {
			// A tile is padded to exactly its box (spriteFrameArgs).
			if err := requireVideo(ctx, probe, output(graphTileOutput(index)), videoShape{codec: "mjpeg",
				maxWidth: 160, maxHeight: 90, exact: true, minFrames: 1}); err != nil {
				return err
			}
		}
		return nil
	case hwgraph.CoverFrame:
		return validateThumbnail(output(graphCoverOutput), coverProbeParams(work))
	case hwgraph.StereoEyeCrop:
		if work.stereo == nil {
			return nil
		}
		width, height := work.stereo.FrameWidth(), work.stereo.FrameHeight()
		return requireVideo(ctx, probe, output(graphStereoOutput), videoShape{maxWidth: width, maxHeight: height,
			exact: true, minFrames: len(work.segments)})
	case hwgraph.SeekVideo:
		return requireVideo(ctx, probe, output(graphSeekOutput), videoShape{maxWidth: 160, maxHeight: 160, minFrames: 1})
	case hwgraph.PlaybackTranscode, hwgraph.PlaybackEncode:
		return requireVideo(ctx, probe, output(graphTranscodeOutput), videoShape{maxWidth: playbackProbeBoxW,
			maxHeight: playbackProbeBoxH, minFrames: 1})
	}
	return nil // a pHash run compares its frames itself
}

// videoShape is what a graph's video output must be: within maxWidth x
// maxHeight (exactly that with exact), with at least minFrames frames.
type videoShape struct {
	// codec is the stream's codec, h264 when empty.
	codec               string
	maxWidth, maxHeight int64
	exact               bool
	minFrames           int
}

// requireVideo checks that path is one H.264 video of shape, decoding it
// to count its frames: a preview, stereo preview or seek video graph passes
// only on output that a job's would match (one decoded frame per sampled
// segment, its recipe's size), never on any non-empty file.
func requireVideo(ctx context.Context, probePath, path string, shape videoShape) error {
	if err := requireOutput(path); err != nil {
		return err
	}
	output, err := mediaexec.FFprobe(ctx, probePath, "-v", "error", "-count_frames", "-select_streams", "v",
		"-show_entries", "stream=codec_type,codec_name,width,height,nb_read_frames", "-of", "json", path).Output()
	if err != nil {
		return fmt.Errorf("probe %s: %w", filepath.Base(path), err)
	}
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			CodecName string `json:"codec_name"`
			Width     int64  `json:"width"`
			Height    int64  `json:"height"`
			Frames    string `json:"nb_read_frames"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &probe); err != nil || len(probe.Streams) != 1 {
		return fmt.Errorf("%s is not one video stream", filepath.Base(path))
	}
	stream := probe.Streams[0]
	frames, _ := strconv.Atoi(stream.Frames)
	sized := stream.Width > 0 && stream.Height > 0 && stream.Width <= shape.maxWidth && stream.Height <= shape.maxHeight
	if shape.exact {
		sized = stream.Width == shape.maxWidth && stream.Height == shape.maxHeight
	}
	codec := shape.codec
	if codec == "" {
		codec = "h264"
	}
	if stream.CodecType != "video" || stream.CodecName != codec || !sized || frames < shape.minFrames {
		return fmt.Errorf("%s is %s %dx%d with %d frames; want %s within %dx%d with at least %d", filepath.Base(path),
			stream.CodecName, stream.Width, stream.Height, frames, codec, shape.maxWidth, shape.maxHeight, shape.minFrames)
	}
	return nil
}

func requireOutput(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s is empty", filepath.Base(path))
	}
	return nil
}

// runPHashGraph decodes the pHash sample on generator and in software and
// requires the same result: one frame's bytes for a probe, the whole Stash
// pHash value for the smoke harness. Software alone just computes it.
func runPHashGraph(ctx context.Context, generator ffmpegGenerator, work graphWorkload, directory string) error {
	software := ffmpegGenerator{path: generator.path, probePath: generator.probePath, normalPriority: true}
	if work.fullPHash {
		// The whole pHash as a job computes it (generateFingerprint): on a
		// VR-size source the GPU path also runs its software confirmation
		// pass, and the software path its one-thread damage check, so both
		// times are what a job really pays.
		source := stashPHashSource{layout: work.layout, duration: float64(work.durationMS) / 1000}
		path := filepath.Join(directory, "phash.json")
		if err := generator.generateFingerprint(ctx, work.input, path, GenerateThumbnailParams{
			AssetType: "perceptual_fingerprint", DurationMS: work.durationMS, stashSource: &source}); err != nil {
			return err
		}
		document, err := readFingerprintDocument(path)
		if err != nil || generator.hwaccel == "" {
			return err
		}
		reference := work.phashReference
		if reference == nil {
			value, err := software.sampleStashVideoPHash(ctx, work.input, source)
			if err != nil {
				return err
			}
			reference = &value
		}
		if value := fmt.Sprintf("%016x", *reference); document.StashVideo.Value != value {
			return fmt.Errorf("%w: pHash %s != software %s", errPixelParity, document.StashVideo.Value, value)
		}
		return nil
	}
	referenceFrame := work.phashFrameReference
	if referenceFrame == nil || generator.hwaccel == "" {
		reference, err := software.grabStashPHashFrame(ctx, work.input, 0, false, 0)
		if err != nil || generator.hwaccel == "" {
			return err
		}
		referenceFrame = reference.bmp
	}
	hardware, err := generator.forPHashSource(work.layout)
	if err != nil {
		return err
	}
	frame, err := hardware.grabStashPHashFrame(ctx, work.input, 0, false, 0)
	if err != nil {
		return err
	}
	if !bytes.Equal(frame.bmp, referenceFrame) {
		return fmt.Errorf("%w: the sampled frame's %d bytes differ", errPixelParity, len(frame.bmp))
	}
	return nil
}

// grabPHashSamples grabs a few pHash frames on generator the way a pHash
// job does, for a speed measurement; it compares nothing. Each frame costs
// what it costs a job: on the GPU path the GPU grab and the software
// confirmation grab (every hardware pHash is confirmed per source), on the
// software path the grab and, on a VR-size source (threadVarianceChecked),
// the one-thread damage-check grab.
func grabPHashSamples(ctx context.Context, generator ffmpegGenerator, work graphWorkload) error {
	configured, err := generator.forPHashSource(work.layout)
	if err != nil {
		return err
	}
	checked := threadVarianceChecked(work.layout)
	software := ffmpegGenerator{path: generator.path, probePath: generator.probePath}
	for _, seconds := range work.phashSamples {
		if _, err := configured.grabStashPHashFrame(ctx, work.input, seconds, false, 0); err != nil {
			return err
		}
		switch {
		case generator.hwaccel != "":
			_, err = software.grabStashPHashFrame(ctx, work.input, seconds, false, 0)
		case checked:
			_, err = software.grabStashPHashFrame(ctx, work.input, seconds, false, 1)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// playbackProbeBox is the box a playback probe or smoke transcode scales
// into.
const playbackProbeBoxW, playbackProbeBoxH = 1280, 720

// playbackProbeBitrate is the video target a playback probe or smoke
// transcode encodes at, with live playback's rate control
// (transcode.RateControlArgs): a mode is proven with the rate control a
// live package uses, as some drivers accept a mode with one rate control and
// refuse it with another.
const playbackProbeBitrate = 2_000_000

// transcodeGraphArgs is a playback transcode's video graph on generator's
// backend (hwgraph PlaybackTranscode, or PlaybackEncode with the decode on
// the CPU), as the live packager builds it: decode, scale on the GPU where
// the backend can, and the hardware encoder.
func transcodeGraphArgs(generator ffmpegGenerator, input, output string, work graphWorkload,
	operation hwgraph.Operation) ([]string, error) {
	graph := generator.graph(operation)
	if graph.Encode == hwgraph.GPU && !hwgraph.EncodeVerified(graph.Backend, generator.device) {
		// Playback and renditions never encode there.
		return nil, fmt.Errorf("%w: %s encode on device %q is not verified", errHardwareUnsupported, graph.Backend,
			generator.device)
	}
	arguments := []string{"-nostdin", "-v", "error"}
	arguments = append(arguments, graph.InputArgs()...)
	arguments = append(arguments, "-i", input, "-map", "0:v:0")
	filter := graph.TranscodeScale(playbackProbeBoxW, playbackProbeBoxH)
	if filter == "" {
		filter = fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2",
			playbackProbeBoxW, playbackProbeBoxH)
		suffix := graph.UploadFilters()
		if graph.Decode == hwgraph.GPU {
			suffix = transcode.HardwareFilterSuffix(string(graph.Backend))
		}
		if len(suffix) > 0 {
			filter += "," + strings.Join(suffix, ",")
		}
	}
	backend := string(graph.Backend)
	if graph.Encode != hwgraph.GPU {
		backend = "software"
	}
	mode := generator.encodeMode
	if graph.Encode != hwgraph.GPU {
		mode = ""
	}
	encoder, extra, err := transcode.VideoEncoder(backend, generator.device, true, mode)
	if err != nil {
		return nil, err
	}
	arguments = append(arguments, "-vf", filter, "-c:v", encoder)
	arguments = append(arguments, extra...)
	arguments = append(arguments, transcode.RateControlArgs(playbackProbeBitrate, true)...)
	if work.transcodeFrames > 0 {
		arguments = append(arguments, "-frames:v", strconv.Itoa(work.transcodeFrames))
	} else {
		arguments = append(arguments, "-t", strconv.FormatFloat(work.transcodeSeconds, 'f', 3, 64))
	}
	return append(arguments, "-an", "-f", "mp4", "-y", output), nil
}

func runTranscodeGraph(ctx context.Context, generator ffmpegGenerator, work graphWorkload, output string,
	operation hwgraph.Operation) error {
	arguments, err := transcodeGraphArgs(generator, work.input, output, work, operation)
	if err != nil {
		return err
	}
	result, err := combinedOutputKillable(ctx, mediaexec.FFmpeg(ctx, generator.path, arguments...))
	if err != nil && ctx.Err() == nil && encoderRefused(result) {
		return fmt.Errorf("%w: %s graph: %w (%s)", errEncoderOpen, operation, err, strings.TrimSpace(string(result)))
	}
	if err != nil {
		return fmt.Errorf("%s graph: %w (%s)", operation, err, strings.TrimSpace(string(result)))
	}
	return nil
}

// graphProbePassed reports whether operation's graph may run on capability's
// device (see the top of this file). A service without a prober trusts it.
func (service *Service) graphProbePassed(ctx context.Context, capability Capability, operation hwgraph.Operation,
	sync bool) bool {
	if service.graphs == nil {
		return true
	}
	_, digest := service.graphBuildDigest()
	backend := hwgraph.Backend(capability.Backend)
	// An encoder with several modes is not run before its probe has chosen
	// one: its defaults may be the mode that does not open on this device.
	// The CPU-decode fallback is never assumed.
	unknownPasses := operation != hwgraph.PlaybackEncode &&
		(operation != hwgraph.PlaybackTranscode || len(hwgraph.EncodeModes(backend)) <= 1)
	return service.graphs.passed(ctx, graphProbeKey(digest, capability, operation),
		service.probeGenerator(capability, operation), operation, sync, unknownPasses)
}

// probeGenerator is the generator that probes operation on capability's
// device. The CPU-decode playback graph encodes in the mode playback's
// transcode probe chose, as playback does (PlaybackEncodeMode).
func (service *Service) probeGenerator(capability Capability, operation hwgraph.Operation) ffmpegGenerator {
	generator := service.hardwareGenerator(backgroundCandidate{capability: capability,
		backend: hwgraph.Backend(capability.Backend)})
	if operation == hwgraph.PlaybackEncode {
		if result, known := service.graphProbeResult(capability, hwgraph.PlaybackTranscode); known && result.Passed {
			generator = generator.withEncodeMode(result.EncodeMode)
		}
	}
	return generator
}

// PlaybackEncodeMode is the encoder mode the playback transcode probe proved
// on executor's device (selector), for live playback and packaged
// renditions alike; "" (the encoder's defaults) when that device has no
// passed probe yet, or for software.
func (service *Service) PlaybackEncodeMode(executor, selector string) string {
	backend := hwgraph.ForHWAccel(executor)
	if service.graphs == nil || backend == hwgraph.Software {
		return ""
	}
	for _, capability := range service.sensedDevices(service.graphs.base) {
		if hwgraph.Backend(capability.Backend) != backend || capability.RuntimeSelector != selector {
			continue
		}
		if result, known := service.graphProbeResult(capability, hwgraph.PlaybackTranscode); known && result.Passed {
			return result.EncodeMode
		}
		return ""
	}
	return ""
}

// CPUDecodePlaybackReady reports whether executor's device (selector) passed
// its CPU-decode GPU-encode probe (hwgraph.PlaybackEncode) on this build, in
// the encoder mode playback uses now (PlaybackEncodeMode). Unprobed is not
// ready: this fallback is never assumed.
func (service *Service) CPUDecodePlaybackReady(executor, selector string) bool {
	backend := hwgraph.ForHWAccel(executor)
	if service.graphs == nil || backend == hwgraph.Software {
		return false
	}
	for _, capability := range service.sensedDevices(service.graphs.base) {
		if hwgraph.Backend(capability.Backend) != backend || capability.RuntimeSelector != selector {
			continue
		}
		result, known := service.graphProbeResult(capability, hwgraph.PlaybackEncode)
		// A pass counts only in the mode playback encodes in now.
		return known && result.Passed &&
			result.EncodeMode == encodeModeID(service.PlaybackEncodeMode(executor, selector))
	}
	return false
}

// backgroundMayUse reports whether capability's device may run operation's
// graph: playback's (either graph) always may; every other graph is
// background work (the cover frame included, see plannerDeviceRule), which a
// pin to software or to another device keeps off it.
func (service *Service) backgroundMayUse(capability Capability, operation hwgraph.Operation) bool {
	switch operation {
	case hwgraph.PlaybackTranscode, hwgraph.PlaybackEncode:
		// An encode on an unverified adapter (amf:1 and up) never runs, so its
		// graph is never probed either.
		return hwgraph.EncodeVerified(hwgraph.Backend(capability.Backend), capability.RuntimeSelector)
	case hwgraph.PHashFrame:
		return false // fingerprints always decode on the CPU
	}
	pin := service.config.BackgroundDevice
	return pin.Backend == "" ||
		(pin.Backend != hwgraph.Software && pin.Matches(hwgraph.Backend(capability.Backend), capability.RuntimeSelector))
}

// graphProbeFailed reports a remembered failure of operation's graph on
// capability's device still inside its retry window; it never probes.
func (service *Service) graphProbeFailed(capability Capability, operation hwgraph.Operation) bool {
	result, known := service.graphProbeResult(capability, operation)
	return known && !result.Passed && service.graphs.clock().Sub(result.At) < graphProbeRetryAfter
}

// graphProbeResult is the remembered probe of operation on capability's
// device, for the administrator's page.
func (service *Service) graphProbeResult(capability Capability, operation hwgraph.Operation) (GraphProbe, bool) {
	if service.graphs == nil {
		return GraphProbe{}, false
	}
	_, digest := service.graphBuildDigest()
	return service.graphs.cached(graphProbeKey(digest, capability, operation))
}

// graphBuildDigest is the planner's FFmpeg build and its digest.
func (service *Service) graphBuildDigest() (hwgraph.Build, string) {
	if source, ok := service.planner.(interface {
		GraphBuild() (hwgraph.Build, string)
	}); ok {
		return source.GraphBuild()
	}
	return hwgraph.AnyBuild, ""
}

// CloseGraphProbes waits for running probes and removes the probe clip.
func (service *Service) CloseGraphProbes() error {
	if service.graphs == nil {
		return nil
	}
	return service.graphs.close()
}

func (prober *graphProber) close() error {
	prober.cancel()
	prober.mu.Lock()
	prober.closed = true
	running := make([]chan struct{}, 0, len(prober.inflight))
	for _, done := range prober.inflight {
		running = append(running, done)
	}
	prober.mu.Unlock()
	for _, done := range running {
		select {
		case <-done:
		case <-time.After(graphProbeTimeout + 2*hardwarestall.KillGrace):
		}
	}
	prober.warming.Wait()
	prober.sourceSlot <- struct{}{}
	defer func() { <-prober.sourceSlot }()
	if prober.sourceDir == "" {
		return nil
	}
	err := os.RemoveAll(prober.sourceDir)
	prober.sourceDir = ""
	return err
}

// WarmGraphProbes probes, in the background, every graph on every allowed
// sensed device, so the first job and the first playback find their results.
// A graph the background pin keeps off the device (every one but playback's
// transcode, which playback uses whatever the pin) is not probed.
// When every graph probed on a device passed, the breaker hears it
// (DeviceProbesPassed): after a restart, the quarantine list can then say the
// GPU has recovered since its files were marked "GPU was failing". Nothing
// leaves the list on its own.
func (service *Service) WarmGraphProbes(ctx context.Context) {
	prober := service.graphs
	if prober == nil {
		return
	}
	prober.mu.Lock()
	if prober.closed {
		prober.mu.Unlock()
		return
	}
	prober.warming.Add(1)
	prober.mu.Unlock()
	go func() {
		defer prober.warming.Done()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(prober.base, cancel)
		defer stop()
		breaker := service.hardwareDecode.process()
		service.warnUnmatchedStableSelectors(service.sensedDevices(ctx))
		devices, order := service.devicesByKey(ctx)
		for _, key := range order {
			if service.hardwareDecode.open(key) {
				continue
			}
			generation := breaker.Generation(key)
			probed, failed := service.probeDevice(ctx, devices[key])
			if ctx.Err() != nil {
				return
			}
			if probed > 0 && failed == 0 {
				breaker.DeviceProbesPassed(key, generation)
			}
		}
	}()
}

// WaitGraphProbes waits for any running WarmGraphProbes pass to complete.
func (service *Service) WaitGraphProbes() {
	if service.graphs == nil {
		return
	}
	service.graphs.warming.Wait()
}

// warnUnmatchedStableSelectors logs each configured pci: or GPU- selector
// that names no sensed device: the GPU is missing, its backend failed to
// sense, or the container hides it.
func (service *Service) warnUnmatchedStableSelectors(sensed []Capability) {
	selectors := slices.Clone(service.config.HardwareDevices)
	if pin := service.config.BackgroundDevice; pin.Backend != "" {
		selectors = append(selectors, pin)
	}
	warned := map[string]bool{}
	for _, selector := range selectors {
		name := selector.String()
		if warned[name] || (!strings.HasPrefix(selector.Selector, "pci:") && !strings.HasPrefix(selector.Selector, "GPU-")) {
			continue
		}
		if !slices.ContainsFunc(sensed, func(capability Capability) bool {
			return selector.Matches(hwgraph.Backend(capability.Backend), capability.RuntimeSelector)
		}) {
			warned[name] = true
			slog.Warn("a configured stable GPU selector matches no sensed device: the GPU is missing, its backend "+
				"failed to sense, or the container hides it (pci: needs the render node under its host name, "+
				"GPU- every NVIDIA GPU in default order); use the runtime selector", "selector", name)
		}
	}
}

// devicesByKey groups the allowed sensed capabilities by device key (VAAPI
// and QSV on one node are one device), in sensed order.
func (service *Service) devicesByKey(ctx context.Context) (map[string][]Capability, []string) {
	devices := map[string][]Capability{}
	var order []string
	for _, capability := range service.sensedDevices(ctx) {
		backend := hwgraph.Backend(capability.Backend)
		if !hwgraph.Allowed(service.config.HardwareDevices, backend, capability.RuntimeSelector) {
			continue
		}
		key := hardwarestall.DeviceKey(capability.Backend, capability.RuntimeSelector)
		if _, known := devices[key]; !known {
			order = append(order, key)
		}
		devices[key] = append(devices[key], capability)
	}
	return devices, order
}

// probeDevice runs every graph each capability of one device may run, in
// hwgraph.Operations order (playback's transcode chooses its encoder mode
// before the CPU-decode graph uses it), and counts the graphs probed and
// those that did not pass. The CPU-decode graph is run but not counted: it
// says nothing of the device's health (probeChecksDevice).
func (service *Service) probeDevice(ctx context.Context, capabilities []Capability) (probed, failed int) {
	for _, capability := range capabilities {
		for _, operation := range hwgraph.Operations {
			if ctx.Err() != nil {
				return probed, failed
			}
			if !service.backgroundMayUse(capability, operation) {
				continue
			}
			passed := service.graphProbePassed(ctx, capability, operation, true)
			if !probeChecksDevice(operation) {
				continue
			}
			probed++
			if !passed {
				failed++
			}
		}
	}
	return probed, failed
}

// forget drops key's remembered probe, so the next one runs again.
func (prober *graphProber) forget(key string) {
	prober.mu.Lock()
	defer prober.mu.Unlock()
	delete(prober.results, key)
}

// stallGraphOperation is the graph a stalled operation ran
// (graphStallOperation's inverse).
func stallGraphOperation(operation string) (hwgraph.Operation, bool) {
	for _, graph := range hwgraph.Operations {
		if graphStallOperation(graph) == operation {
			return graph, true
		}
	}
	return "", false
}

// checkDeviceAfterFileStall runs, after a stall one file explained left its
// device running, that operation's capability probe on the
// device again, on its one-frame synthetic clip. A healthy GPU passes it, and
// only the file stays quarantined. A probe that produces nothing pauses the
// device itself (runHardware); one that fails where it passed before pauses
// it as TriggerProbeFailed. A probe whose own clip could not be made says
// nothing about the device. The rule names no vendor: every backend's device
// is probed by its own graph.
func (service *Service) checkDeviceAfterFileStall(stall hardwarestall.Stall) {
	operation, ok := stallGraphOperation(stall.Operation)
	if !ok {
		return
	}
	service.recheckDevice(stall.Device, stall.Backend, stall.Operation, "after a file stalled on the device",
		[]hwgraph.Operation{operation})
}

// checkDeviceRecovered runs, when a device with files kept off it as "GPU
// was failing" comes back from its cooldown, every graph that passed on it
// before again. It reports whether at least one ran and all passed: the
// device is then recovered, and the quarantine list says so; the files stay
// for an administrator. A graph that fails pauses the device again. When no
// graph has passed on the device in this process (its startup probes failed,
// or found it paused), there is nothing to run again: the device's full
// startup probe set runs instead, and it is recovered when every graph of it
// passes. The breaker took the device's pause count before
// this check, so a pause while it runs discards the result.
func (service *Service) checkDeviceRecovered(device string) bool {
	probed, failed := service.recheckDevice(device, "", "", "after its cooldown", hwgraph.Operations)
	if probed > 0 || failed || service.graphs == nil {
		return probed > 0 && !failed
	}
	devices, _ := service.devicesByKey(service.graphs.base)
	_, digest := service.graphBuildDigest()
	for _, capability := range devices[device] {
		for _, operation := range hwgraph.Operations {
			service.graphs.forget(graphProbeKey(digest, capability, operation)) // run again, not the cached failure
		}
	}
	probed, failures := service.probeDevice(service.graphs.base, devices[device])
	return probed > 0 && failures == 0
}

// recheckDevice probes operations again on device, run by backend when it
// is known. VAAPI and QSV on one render node share a device key, so every
// capability of the device is considered: the backend that ran when it is
// known, else each one until a graph that passed before has been checked
// again. It reports how many graphs it probed and whether
// one failed, which pauses the device as TriggerProbeFailed.
func (service *Service) recheckDevice(device, backend, stallOperation, why string,
	operations []hwgraph.Operation) (probed int, failed bool) {
	if service.graphs == nil {
		return 0, false
	}
	want := hwgraph.ForHWAccel(backend)
	_, digest := service.graphBuildDigest()
	for _, capability := range service.sensedDevices(service.graphs.base) {
		if hardwarestall.DeviceKey(capability.Backend, capability.RuntimeSelector) != device {
			continue
		}
		if backend != "" && hwgraph.ForHWAccel(capability.Backend) != want {
			continue
		}
		for _, operation := range operations {
			if !probeChecksDevice(operation) || !service.backgroundMayUse(capability, operation) {
				continue
			}
			key := graphProbeKey(digest, capability, operation)
			if !service.graphs.passedBefore(key) {
				// Never proven on this device: a failure now would say nothing
				// new. A graph that passed once is run again even when its last
				// recheck failed, so a device that failed it can recover.
				continue
			}
			service.graphs.forget(key)
			result, recorded := service.graphs.probe(service.graphs.base, key,
				service.probeGenerator(capability, operation), operation)
			if !recorded || result.Reason == "probe_source_unavailable" {
				// A known graph must pass before a recovery can be confirmed.
				failed = true
				continue
			}
			probed++
			if result.Passed {
				continue
			}
			if result.Reason != "probe_timeout" { // a timeout has paused it already
				service.hardwareDecode.trip(context.Background(), hardwarestall.Stall{Device: device,
					Backend: capability.Backend,
					Reason: "capability probe of " + string(operation) + " on " + capability.Backend + " failed (" +
						result.Reason + ") " + why,
					Trigger: hardwarestall.TriggerProbeFailed, Operation: stallOperation})
			}
			return probed, true
		}
	}
	return probed, false
}
