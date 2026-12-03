// Package hardwarestall is the process's one answer to "is this GPU wedged?".
//
// A GPU can wedge its video engine: a hardware decode or encode blocks in
// the driver with no CPU time and no output, for as long as anyone waits.
// An Intel iGPU can do it after i915 hangs and without any logged hang;
// pHash frame grabs and playback transcodes can sit there for many minutes.
// Nothing here reads a vendor's signals: callers judge a run only by its
// output (frames, segments) and report a run that stops producing it.
//
// Every user of a GPU shares one Breaker, keyed by device (a render node, a
// CUDA device, VideoToolbox; see DeviceKey). Generated assets
// (fingerprints, sprites, previews, thumbnails) and playback transcodes both
// report a hardware run of theirs that stalls, and both obey the result.
//
// A stall one source file explains quarantines that file (see
// Quarantine), not the device: the GPU keeps serving everything else. The
// device pauses only on evidence that the GPU itself is unhealthy:
//
//   - DeviceFileThreshold different files stalling on it within
//     DeviceFileWindow;
//   - a stall no single file explains (a capability probe on its synthetic
//     clip, a caller that does not know its source);
//   - a capability probe that now fails, run after a file's stall
//     (TriggerProbeFailed, see SetFileStallCheck);
//   - a killed FFmpeg that never exits, blocked in the driver
//     (TriggerProcessAbandoned).
//
// While a device is paused, for its cooldown, its work goes to another
// device or to software. A stall on one GPU never pauses another. Command
// bounds the wait for a killed process, which a process blocked in the
// kernel can outlive.
package hardwarestall

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/gpuid"
	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
)

// DefaultCooldown is how long a device stays paused after a stall. A GPU
// reset usually recovers within seconds, but a GPU that wedged once tends to
// wedge again soon, and each new stall costs a full stall timeout; half an
// hour keeps that to two stalls an hour at most.
const DefaultCooldown = 30 * time.Minute

// A device pauses when this many different files stall on it within
// DeviceFileWindow: one heavy file is the file's fault, but a GPU that
// stalls on file after file is the GPU's.
const (
	DeviceFileThreshold = 3
	DeviceFileWindow    = 10 * time.Minute
)

// Sources of a stall.
const (
	SourceGeneratedAssets = "generated_assets"
	SourcePlayback        = "playback"
)

// Playback stall stages.
const (
	StageFirstOutput = "first_output"
	StageMidStream   = "mid_stream"
)

// DeviceKey names the device a backend runs on, whichever vendor it is. A
// remote device keeps its remote selector unchanged so VAAPI and QSV on one
// remote node share a key and never collide with a local GPU. A local GPU with
// a stable identity (gpuid) is keyed by it, so VAAPI and QSV on one GPU share
// a key and a renumbered node keeps its history. Otherwise: the render node
// path, a family and index ("cuda:0", "d3d11va:1"), or the family alone for
// one implicit device (VideoToolbox, v4l2m2m).
func DeviceKey(backend, selector string) string {
	selector = strings.TrimSpace(selector)
	if _, _, ok := remotedevice.Split(selector); ok {
		return selector
	}
	family := deviceFamily(backend)
	if key, ok := gpuid.Default().Key(backend, selector); ok {
		return key
	}
	switch {
	case strings.HasPrefix(selector, "/"):
		return selector
	case selector == "":
		return family
	case family == "":
		return selector
	}
	return family + ":" + selector
}

// CanonicalDeviceKey re-keys a device key stored before stable keys.
func CanonicalDeviceKey(stored string) string {
	switch {
	case strings.HasPrefix(stored, "/dev/dri/"):
		return DeviceKey("vaapi", stored)
	case strings.HasPrefix(stored, "cuda:"):
		return DeviceKey("nvidia", strings.TrimPrefix(stored, "cuda:"))
	}
	return stored
}

// deviceFamily folds a backend and its FFmpeg hwaccel name to one name.
func deviceFamily(backend string) string {
	switch backend = strings.ToLower(strings.TrimSpace(backend)); backend {
	case "nvidia", "cuda", "nvenc":
		return "cuda"
	case "amf", "d3d11va":
		return "d3d11va"
	}
	return backend
}

// What tripped a device (Stall.Trigger). The vocabulary is vendor-neutral:
// each judges a run only by its output.
const (
	// TriggerStallTimeout is a GPU run that produced no output for the
	// stall timeout while it ran.
	TriggerStallTimeout = "stall_timeout"
	// TriggerJobDeadline is a GPU run with no fixed stall bound (an
	// accurate-seek pHash grab) killed when its job's deadline ended.
	TriggerJobDeadline = "job_deadline"
	// TriggerProbeTimeout is a capability probe of the device that produced
	// no output within its own deadline.
	TriggerProbeTimeout = "probe_timeout"
	// TriggerPlaybackFirstOutput is a playback transcode that wrote no first
	// segment by its deadline.
	TriggerPlaybackFirstOutput = "playback_first_output"
	// TriggerPlaybackMidStream is a playback transcode that stopped writing
	// segments while a viewer waited at the live edge.
	TriggerPlaybackMidStream = "playback_mid_stream"
	// TriggerProbeFailed is a capability probe of the device, run after a
	// file stalled on it, that failed on its one-frame synthetic clip.
	TriggerProbeFailed = "probe_failed"
	// TriggerProcessAbandoned is a stalled GPU run whose FFmpeg did not exit
	// after it was killed: it is blocked in the driver.
	TriggerProcessAbandoned = "process_abandoned"
	// TriggerHardwareDecodeError is a GPU decode that printed a strong error
	// a GPU reset leaves behind ("Failed to sync surface", a QSV device lost,
	// failed or hung; see ClassifyDecodeError) instead of stalling.
	// It counts like a stall: the file's fault until
	// DeviceFileThreshold files show it on one device. A weak error (a
	// picture the GPU failed, such as "hardware accelerator failed to decode
	// picture") never records one: it only sends the operation to software.
	TriggerHardwareDecodeError = "hardware_decode_error"
)

// fileAttributable reports whether a stall of this trigger can be one
// file's fault. A probe runs a synthetic clip, and an FFmpeg the kernel
// will not release is the driver's.
func fileAttributable(trigger string) bool {
	switch trigger {
	case TriggerProbeTimeout, TriggerProbeFailed, TriggerProcessAbandoned:
		return false
	}
	return true
}

// Operations that run on a GPU (Stall.Operation).
const (
	OperationFingerprint       = "fingerprint"
	OperationSprite            = "sprite"
	OperationPreview           = "preview"
	OperationStereoPreview     = "stereo_preview"
	OperationThumbnail         = "thumbnail"
	OperationSeekVideo         = "seek_video"
	OperationPlaybackTranscode = "playback_transcode"
)

// Media is what is known of the source a stalled run decoded; a zero field
// is unknown. It never names the file.
type Media struct {
	Codec         string
	Width, Height int64
	// BitDepth is the decoded sample depth (8, 10, 12).
	BitDepth int
	// VR is set when the source is known to be a VR (stereo or spherical)
	// video.
	VR bool
}

// Stall describes one hardware run killed as stalled.
type Stall struct {
	At time.Time
	// Device is the DeviceKey the run used; it is the breaker's key.
	Device string
	// Backend is the backend that ran (vaapi, qsv, nvidia, ...). VAAPI and
	// QSV on one render node share a Device, so this says which of them to
	// check again after the stall; empty when unknown.
	Backend string
	Source  string
	Reason  string
	// Trigger says what tripped the device (Trigger* constants), Operation
	// which work was running (Operation* constants), Media what it decoded,
	// and Timeout how long the run went without output before it was
	// judged stalled. Each is empty or zero when unknown.
	Trigger   string
	Operation string
	Media     Media
	Timeout   time.Duration
	// SessionID, SceneID and Stage are set for playback stalls.
	SessionID, SceneID, Stage string
	// File is the source file the run decoded, when the caller knows it: a
	// stall it explains quarantines the file instead of pausing the device.
	File File
	// DistinctFiles, set on the cause of a device paused because
	// DeviceFileThreshold files stalled on it within DeviceFileWindow, is how
	// many did.
	DistinctFiles int
}

// DeviceState is one paused device.
type DeviceState struct {
	Device               string
	TrippedAt, OpenUntil time.Time
	// Cause is the stall that paused the device.
	Cause Stall
}

// State is the breaker as the operator sees it.
type State struct {
	// Open are the paused devices, by device key.
	Open []DeviceState
	// LastStall is the most recent stall that paused a device; it is kept
	// after the cooldown ends. LastPlaybackStall is the most recent playback
	// stall, whether or not it paused its device. Both are nil until one
	// happens in this process.
	LastStall, LastPlaybackStall *Stall
}

// Breaker sends a device's work to software (or another device) for a
// cooldown after a stall on it. Its zero value uses DefaultCooldown and is
// ready to use; a nil Breaker is never open and ignores trips.
type Breaker struct {
	cooldown time.Duration

	mu           sync.Mutex
	now          func() time.Time
	devices      map[string]*DeviceState
	unavailable  map[string]time.Time
	last         *Stall
	lastPlayback *Stall

	// outagePersistence is attached once, before any breaker users start.
	outagePersistence *deviceOutagePersistence
	// recoveryRetry is the next check for an unproven device whose cooldown
	// already ended and whose last check could not confirm recovery.
	recoveryRetry map[string]time.Time

	// quarantine is the GPU quarantine list (in memory when not set).
	quarantine *Quarantine
	// slots are the per-device decode class limits (DecodeSlots), created on
	// first use.
	slots *DecodeSlots
	// fileStalls are, per device, the latest stall of each file within
	// DeviceFileWindow.
	fileStalls map[string]map[string]time.Time
	// fileStallCheck, when set, is told of each file's stall that left its
	// device running, so the device can be checked (SetFileStallCheck).
	fileStallCheck func(Stall)
	// recoveryCheck, when set, probes a device that has not been proven
	// healthy since it was paused (SetRecoveryCheck).
	recoveryCheck func(device string) bool
	// generations count each device's pauses. recovered is, per device, the
	// pause count its probes last all passed at, the device not paused: it is
	// recovered while no pause has come since (DeviceRecovered). A check that
	// started before a pause and passed after it says nothing.
	generations map[string]uint64
	recovered   map[string]uint64
	// checks are the device checks running in their own goroutines.
	checks sync.WaitGroup
}

// SetRecoveryCheck sets check, which runs in its own goroutine when an
// unproven device's cooldown ends. It reports whether the probes passed
// again (DeviceRecovered). Files on the quarantine list stay there for
// an administrator.
func (breaker *Breaker) SetRecoveryCheck(check func(device string) bool) {
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	breaker.recoveryCheck = check
}

// Wait waits for the device checks running and the quarantine's writes.
func (breaker *Breaker) Wait() {
	if breaker == nil {
		return
	}
	breaker.checks.Wait()
	breaker.Quarantine().Wait()
}

// Shutdown waits for the running device checks and flushes pending outage
// and quarantine writes.
func (breaker *Breaker) Shutdown() {
	if breaker == nil {
		return
	}
	breaker.checks.Wait()
	breaker.stopDeviceOutageWrites()
	breaker.Quarantine().Shutdown()
}

// SetQuarantine sets the GPU quarantine list stalls are recorded in.
func (breaker *Breaker) SetQuarantine(quarantine *Quarantine) {
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	breaker.quarantine = quarantine
}

// Quarantine is the breaker's GPU quarantine list.
func (breaker *Breaker) Quarantine() *Quarantine {
	if breaker == nil {
		return nil
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	return breaker.quarantineLocked()
}

func (breaker *Breaker) quarantineLocked() *Quarantine {
	if breaker.quarantine == nil {
		breaker.quarantine = &Quarantine{}
	}
	return breaker.quarantine
}

// FileExcluded reports whether file must not decode on any GPU: it is on the
// quarantine list.
func (breaker *Breaker) FileExcluded(blob string) bool {
	return breaker.Quarantine().Excluded(blob)
}

// SetFileStallCheck sets check, which runs in its own goroutine after each
// file's stall that left its device running: a capability probe of the
// device that fails then trips it with TriggerProbeFailed.
func (breaker *Breaker) SetFileStallCheck(check func(Stall)) {
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	breaker.fileStallCheck = check
}

// New returns a breaker with the given cooldown; zero or less is
// DefaultCooldown.
func New(cooldown time.Duration) *Breaker {
	return &Breaker{cooldown: cooldown}
}

// SetClock replaces the breaker's clock, for tests.
func (breaker *Breaker) SetClock(now func() time.Time) {
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	breaker.now = now
}

func (breaker *Breaker) clock() time.Time {
	if breaker.now != nil {
		return breaker.now()
	}
	return time.Now()
}

func (breaker *Breaker) cooldownDuration() time.Duration {
	if breaker.cooldown > 0 {
		return breaker.cooldown
	}
	return DefaultCooldown
}

// Open reports whether work on device must avoid it now. The first call
// after its cooldown closes it, logging that the device is tried again.
func (breaker *Breaker) Open(device string) bool {
	if breaker == nil {
		return false
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	return breaker.openLocked(device)
}

func (breaker *Breaker) openLocked(device string) bool {
	state := breaker.devices[device]
	if state != nil {
		if breaker.clock().Before(state.OpenUntil) {
			return true
		}
		slog.Warn("hardware decoding resumed after its stall cooldown", "device", device,
			"tripped_at", state.TrippedAt.UTC().Format(time.RFC3339))
		delete(breaker.devices, device)
	} else if retryAt, retry := breaker.recoveryRetry[device]; !retry || breaker.clock().Before(retryAt) {
		return false
	}
	if breaker.recoveryCheck != nil {
		delete(breaker.recoveryRetry, device)
		check, generation := breaker.recoveryCheck, breaker.generations[device]
		breaker.checks.Add(1)
		go breaker.recover(device, check, generation)
	}
	return false
}

// recover checks device after its cooldown. An inconclusive check that
// did not pause the device is retried at the same cadence.
func (breaker *Breaker) recover(device string, check func(string) bool, generation uint64) {
	defer breaker.checks.Done()
	if check(device) {
		if breaker.DeviceProbesPassed(device, generation) {
			slog.Info("a GPU that was failing passed its probes again; the files kept off it wait for an administrator",
				"device", device)
		}
		return
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	if breaker.generations[device] == generation && breaker.devices[device] == nil && !breaker.unavailable[device].IsZero() {
		breaker.retryRecoveryLocked(device, breaker.clock().Add(breaker.cooldownDuration()))
	}
}

func (breaker *Breaker) retryRecoveryLocked(device string, at time.Time) {
	if breaker.recoveryRetry == nil {
		breaker.recoveryRetry = make(map[string]time.Time)
	}
	breaker.recoveryRetry[device] = at
}

// Generation is device's pause count, for a caller that probes it and then
// reports the result (DeviceProbesPassed).
func (breaker *Breaker) Generation(device string) uint64 {
	if breaker == nil {
		return 0
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	return breaker.generations[device]
}

// DeviceProbesPassed reports that every graph probed on device passed, in
// probes that started at generation (the startup probes, or the check after a
// cooldown). The device is recovered from then until it pauses again, unless
// it paused since generation or is paused now. It reports whether the device
// is recovered by this report. Nothing leaves the quarantine list.
func (breaker *Breaker) DeviceProbesPassed(device string, generation uint64) bool {
	if breaker == nil {
		return false
	}
	breaker.mu.Lock()
	state := breaker.devices[device]
	if breaker.generations[device] != generation || (state != nil && breaker.clock().Before(state.OpenUntil)) {
		breaker.mu.Unlock()
		return false
	}
	if breaker.recovered == nil {
		breaker.recovered = make(map[string]uint64)
	}
	breaker.recovered[device] = generation
	_, ended := breaker.unavailable[device]
	delete(breaker.unavailable, device)
	delete(breaker.devices, device)
	delete(breaker.recoveryRetry, device)
	breaker.mu.Unlock()
	if ended {
		breaker.persistDeviceOutages()
	}
	return true
}

// DeviceRecovered reports whether device passed its probes after its latest
// pause, and is not paused now: a file kept off it as "GPU was failing" is
// then likely safe to allow on the GPU again.
func (breaker *Breaker) DeviceRecovered(device string) bool {
	if breaker == nil || device == "" {
		return false
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	generation, passed := breaker.recovered[device]
	return passed && generation == breaker.generations[device] && !breaker.openLocked(device)
}

// Trip reports a stalled hardware run and reports whether this call paused
// its device. A stall stall.File explains quarantines that file and leaves
// the device running, unless it is the DeviceFileThreshold-th different file
// within DeviceFileWindow; any other stall pauses the device. Runs already
// on the device when it pauses stall on the same wedged GPU, so they neither
// log again, nor extend the cooldown, nor quarantine their files; a
// playback stall is still remembered as the last one.
func (breaker *Breaker) Trip(stall Stall) bool {
	if breaker == nil {
		return false
	}
	breaker.mu.Lock()
	now := breaker.clock()
	if stall.At.IsZero() {
		stall.At = now
	}
	if stall.Source == SourcePlayback {
		recorded := stall
		breaker.lastPlayback = &recorded
	}
	if breaker.openLocked(stall.Device) {
		breaker.mu.Unlock()
		return false
	}
	quarantine := breaker.quarantineLocked()
	// The breaker decides under its lock; the file's own changes are written
	// after it, under the file's lock, so a slow store never holds the
	// breaker. The mirror keeps the file off the GPU
	// at once.
	var fileStall *FileStall
	if stall.File.BlobID != "" && fileAttributable(stall.Trigger) {
		fileStall = &FileStall{BlobID: stall.File.BlobID, SourceClass: SourceClass(stall.Media),
			Media: stall.Media, Operation: stall.Operation, Device: stall.Device, Trigger: stall.Trigger,
			Source: stall.Source, At: stall.At}
		quarantine.observe(stall.File.BlobID)
		files := breaker.countFileStallLocked(stall, now)
		if files < DeviceFileThreshold {
			check := breaker.fileStallCheck
			if check != nil {
				breaker.checks.Add(1)
			}
			breaker.mu.Unlock()
			quarantine.record(*fileStall)
			if check != nil {
				go func() {
					defer breaker.checks.Done()
					check(stall)
				}()
			}
			return false
		}
		stall.DistinctFiles = files
	}
	_, alreadyOut := breaker.unavailable[stall.Device]
	failing := breaker.pauseLocked(stall, now)
	breaker.mu.Unlock()
	if fileStall != nil {
		quarantine.record(*fileStall)
	}
	if len(failing) > 0 {
		quarantine.markFailing(stall.Device, failing)
	}
	if !alreadyOut {
		breaker.persistDeviceOutages()
	}
	return true
}

// countFileStallLocked remembers stall's file on its device and returns how
// many different files stalled on that device within DeviceFileWindow.
func (breaker *Breaker) countFileStallLocked(stall Stall, now time.Time) int {
	if breaker.fileStalls == nil {
		breaker.fileStalls = make(map[string]map[string]time.Time)
	}
	files := breaker.fileStalls[stall.Device]
	if files == nil {
		files = make(map[string]time.Time)
		breaker.fileStalls[stall.Device] = files
	}
	files[stall.File.BlobID] = now
	for blob, at := range files {
		if now.Sub(at) >= DeviceFileWindow {
			delete(files, blob)
		}
	}
	return len(files)
}

// pauseLocked pauses stall.Device for the cooldown, with stall as its cause,
// and returns the files that stalled on it within the window, for the caller
// to mark "GPU was failing" once the breaker's lock is released.
func (breaker *Breaker) pauseLocked(stall Stall, now time.Time) []string {
	cooldown := breaker.cooldownDuration()
	delete(breaker.recoveryRetry, stall.Device)
	if breaker.devices == nil {
		breaker.devices = make(map[string]*DeviceState)
	}
	if breaker.unavailable == nil {
		breaker.unavailable = make(map[string]time.Time)
	}
	if breaker.unavailable[stall.Device].IsZero() {
		breaker.unavailable[stall.Device] = now
	}
	state := &DeviceState{Device: stall.Device, TrippedAt: now, OpenUntil: now.Add(cooldown), Cause: stall}
	breaker.devices[stall.Device] = state
	if breaker.generations == nil {
		breaker.generations = make(map[string]uint64)
	}
	breaker.generations[stall.Device]++
	// The files that stalled on the device within the window before this
	// pause were probably the failing GPU's victims: they are marked so, for
	// an administrator. A stall older than the window is
	// not one of them, even when no later file stall pruned it (review round
	// 2). The window starts again when the device is tried again.
	blobs := make([]string, 0, len(breaker.fileStalls[stall.Device]))
	for blob, at := range breaker.fileStalls[stall.Device] {
		if now.Sub(at) < DeviceFileWindow {
			blobs = append(blobs, blob)
		}
	}
	slices.Sort(blobs)
	delete(breaker.fileStalls, stall.Device)
	recorded := stall
	breaker.last = &recorded
	attributes := []any{"source", stall.Source, "reason", stall.Reason,
		"software_until", state.OpenUntil.UTC().Format(time.RFC3339)}
	if stall.Trigger != "" {
		attributes = append(attributes, "trigger", stall.Trigger)
	}
	if stall.Operation != "" {
		attributes = append(attributes, "operation", stall.Operation)
	}
	if stall.DistinctFiles > 0 {
		attributes = append(attributes, "distinct_files", stall.DistinctFiles,
			"window", DeviceFileWindow.String())
	}
	if stall.Source == SourcePlayback {
		attributes = append(attributes, "stage", stall.Stage)
	} else {
		attributes = append(attributes, "device", stall.Device)
	}
	slog.Warn("hardware decode stalled; decoding in software until the cooldown ends", attributes...)
	return blobs
}

// DeviceOutage measures from the first trip until recovery is proven.
// Checking after a cooldown also lets the breaker schedule its next probe.
func (breaker *Breaker) DeviceOutage(device string) (time.Duration, bool) {
	if breaker == nil {
		return 0, false
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	breaker.openLocked(device)
	since, stalled := breaker.unavailable[device]
	if !stalled {
		return 0, false
	}
	return breaker.clock().Sub(since), true
}

// State is the breaker's current state; paused devices are sorted by key.
func (breaker *Breaker) State() State {
	if breaker == nil {
		return State{}
	}
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	var state State
	devices := make([]string, 0, len(breaker.devices))
	for device := range breaker.devices {
		devices = append(devices, device)
	}
	slices.Sort(devices)
	for _, device := range devices {
		if breaker.openLocked(device) {
			state.Open = append(state.Open, *breaker.devices[device])
		}
	}
	for device := range breaker.recoveryRetry {
		breaker.openLocked(device)
	}
	if breaker.last != nil {
		last := *breaker.last
		state.LastStall = &last
	}
	if breaker.lastPlayback != nil {
		last := *breaker.lastPlayback
		state.LastPlaybackStall = &last
	}
	return state
}

// Status is the operator-facing line: which devices are paused, the last
// playback stall, and which killed FFmpeg processes are still running, or
// "" when there is nothing to say.
func (breaker *Breaker) Status() string {
	var parts []string
	state := breaker.State()
	for _, device := range state.Open {
		parts = append(parts, fmt.Sprintf("Hardware decoding paused on %s: a GPU run stalled at %s and was killed; "+
			"fingerprints, sprites, previews, thumbnails and playback transcodes on it use the next healthy GPU, else software, until %s.",
			device.Device, device.TrippedAt.UTC().Format(time.RFC3339), device.OpenUntil.UTC().Format(time.RFC3339)))
	}
	if stall := state.LastPlaybackStall; stall != nil {
		parts = append(parts, fmt.Sprintf("Last playback stall: session %s, scene %s, %s on %s, at %s; playback moved to the next healthy GPU, else software.",
			stall.SessionID, stall.SceneID, strings.ReplaceAll(stall.Stage, "_", " "), stall.Device,
			stall.At.UTC().Format(time.RFC3339)))
	}
	counts := breaker.Quarantine().Counts()
	if counts.NotLoaded {
		parts = append(parts, "The GPU quarantine list has not loaded yet: every file decodes in software until it loads.")
	}
	if counts.Files > 0 {
		parts = append(parts, fmt.Sprintf("%d files are kept off every GPU after a stall or a GPU error on them (%d awaiting review); "+
			"they decode in software.", counts.Files, counts.AwaitingReview))
	}
	if abandoned := AbandonedStatus(); abandoned != "" {
		parts = append(parts, abandoned)
	}
	return strings.Join(parts, " ")
}
