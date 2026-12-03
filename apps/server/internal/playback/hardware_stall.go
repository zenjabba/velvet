package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/config"
	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscode"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
)

// A wedged GPU (see hardwarestall) never fails a playback transcode: the
// encoder blocks in the kernel and writes nothing, so a viewer polling the
// master manifest gets 425 "preparing" until it gives up. Every playback
// FFmpeg therefore runs under superviseFFmpeg, which bounds a hardware run:
//
//   - First output. A hardware run that has not published its first media
//     segment within DeliveryConfig.FirstOutputDeadline of FFmpeg's start, or
//     of its last produced segment while a first publication is held,
//     is killed. Nothing has been published, so invokeFFmpeg clears the stage
//     and the same session starts again in software; the client keeps
//     polling and gets 200 once software publishes.
//   - The kill is bounded. A process blocked in the kernel can outlive
//     SIGKILL; after hardwarestall.KillGrace twice over it is abandoned (and
//     listed in the operator status) and the fallback goes ahead.
//   - Progress. After its first segment, a hardware run that writes no new
//     segment for DeliveryConfig.StallWindow while a viewer waits at its live
//     edge (DemandTracker) is killed too. A viewer that seeked back, a run
//     ahead of its viewer, or a viewer that went silent (a player that stops
//     requesting when paused) is never counted. A viewer paused at the live
//     edge whose player keeps reloading the playlist does count as waiting:
//     the server cannot tell it from a stalled player, and a healthy encode
//     clears it by publishing the next segment, so only a stalled one ends
//     with a restart at the same position. Published
//     segments cannot be taken back, and a software encode cannot join them
//     seamlessly (a new init segment, restarted fMP4 fragment numbers, copied
//     audio preroll across the join, a different frame size), so the session
//     ends with ErrRestartRequired: the client gets 409
//     playback_restart_required and starts a new session at its position.
//
// Either way the stall is reported to the process's breaker with the
// session's blob: a stall the file explains puts the file on the
// GPU quarantine list, so its next sessions and background decodes use
// software while the GPU keeps serving everything else; device evidence (a
// killed FFmpeg that never exits, the third file within the window) pauses
// the run's device, so new sessions and background decodes use another GPU
// or software for its cooldown. The hardware capability is recorded as
// failed. A software fallback that fails itself ends the session the same
// way.

// ErrRestartRequired ends a playback session the client must replace with a
// new one at its current position (RestartRequiredCode): its hardware run
// failed after publishing, or the software fallback for it failed. The new
// session plans around the paused device.
var ErrRestartRequired = errors.New("playback must restart in a new session")

// RestartRequiredCode is the client-visible failure code of a session ended
// with ErrRestartRequired.
const RestartRequiredCode = "playback_restart_required"

// hardwareStallError is the outcome of a hardware playback run killed as
// stalled, or as one that printed a GPU decode error.
type hardwareStallError struct {
	stage string
	after time.Duration
	// abandoned is set when the killed process did not exit.
	abandoned bool
	// decodeError, when set, is the GPU decode error the run printed
	// (hardwarestall.ClassifyDecodeError): a GPU reset that
	// failed the decode instead of stalling it. It is hang evidence like a
	// stall, and the breaker records it as TriggerHardwareDecodeError.
	decodeError *hardwarestall.DecodeError
}

func (stall *hardwareStallError) Error() string {
	if stall.decodeError != nil {
		return "hardware playback transcode printed a GPU decode error: " + stall.decodeError.Line
	}
	switch stall.stage {
	case hardwarestall.StageFirstOutput:
		return fmt.Sprintf("hardware playback transcode wrote no segment within %s", stall.after.Round(time.Millisecond))
	default:
		return fmt.Sprintf("hardware playback transcode wrote no new segment for %s while a viewer waited",
			stall.after.Round(time.Millisecond))
	}
}

func (service *DeliveryService) firstOutputDeadline() time.Duration {
	if service.config.FirstOutputDeadline > 0 {
		return service.config.FirstOutputDeadline
	}
	return config.DefaultPlaybackFirstOutputDeadline
}

func (service *DeliveryService) stallWindow() time.Duration {
	if service.config.StallWindow > 0 {
		return service.config.StallWindow
	}
	return config.DefaultPlaybackStallWindow
}

// ffmpegWatch describes one supervised FFmpeg run.
type ffmpegWatch struct {
	// hardware arms the stall checks.
	hardware   bool
	outputRoot string
	publisher  *packagePublisher
	session    storage.PlaybackSession
	// base is the index of an on-demand run's first segment, so counts are
	// sequence numbers as viewers request them; vod stops the run for a
	// restart.
	base int
	vod  *vodRunner
	// remote, when set, runs FFmpeg on a remote transcode worker instead of
	// spawning a local process.
	remote *remoteRun
}

// stallWatch decides, once a tick, whether a hardware run has stalled.
type stallWatch struct {
	ffmpegWatch
	firstOutput, window time.Duration
	demand              *DemandTracker
	started             time.Time
	// segments is the most the playlist has listed, and progressAt when it
	// last grew.
	segments   int
	progressAt time.Time
}

// viewerWaiting reports whether a viewer waits at the run's live edge now,
// and since when. Without a publisher nothing reaches a viewer before the
// run ends, so the run always has one waiting.
func (watch *stallWatch) viewerWaiting(now time.Time) (time.Time, bool) {
	if watch.publisher == nil {
		return watch.progressAt, true
	}
	ids := []string{watch.publisher.session.ID}
	if watch.publisher.broadcast != nil {
		ids = watch.publisher.broadcast.sessionIDs()
	}
	return watch.demand.waitingAt(ids, watch.segments, now, watch.window)
}

// firstSegment reports whether the run has output its first segment: the
// publisher published one, or without a publisher the playlist lists one.
func (watch *stallWatch) firstSegment() bool {
	if watch.publisher != nil {
		return watch.publisher.started
	}
	return countHLSSegments(filepath.Join(watch.outputRoot, "media.m3u8")) > 0
}

func (watch *stallWatch) check(now time.Time) *hardwareStallError {
	if !watch.hardware {
		return nil
	}
	if count := watch.base + countHLSSegments(filepath.Join(watch.outputRoot, "media.m3u8")); count > watch.segments {
		watch.segments, watch.progressAt = count, now
	}
	if !watch.firstSegment() {
		// Nothing is published yet, but a held first publication (one
		// heavy segment waiting for the next) still produces. The deadline
		// runs from the later of this attempt's start and its last produced
		// segment; progress from before this attempt never counts.
		since := watch.started
		if watch.publisher != nil {
			if progress := watch.publisher.producerSnapshot(); progress.segments > 0 && progress.last.After(since) {
				since = progress.last
			}
		}
		if elapsed := now.Sub(since); elapsed >= watch.firstOutput {
			return &hardwareStallError{stage: hardwarestall.StageFirstOutput, after: elapsed}
		}
		return nil
	}
	since, waiting := watch.viewerWaiting(now)
	if !waiting {
		return nil
	}
	if watch.progressAt.After(since) {
		since = watch.progressAt
	}
	window := watch.window
	if watch.segments-watch.base == 1 {
		// A player requesting the first segment may still be starting up.
		// The init and first media segment are already public, so a stall
		// here still ends the session through the published-stream path.
		window = min(window, watch.firstOutput)
	}
	if waited := now.Sub(since); waited >= window {
		return &hardwareStallError{stage: hardwarestall.StageMidStream, after: waited}
	}
	return nil
}

// countHLSSegments counts the complete segments a playlist lists; FFmpeg's
// temp_file flag renames a segment into place before listing it.
func countHLSSegments(path string) int {
	body, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return bytes.Count(body, []byte("#EXTINF:"))
}

// superviseFFmpeg runs FFmpeg with arguments in watch.outputRoot. Every
// 250 ms it publishes the growing package, when there is a publisher, and
// checks a hardware run for a stall. A stalled or canceled run is killed
// and waited for at most twice hardwarestall.KillGrace.
func (service *DeliveryService) superviseFFmpeg(ctx context.Context, arguments []string, watch ffmpegWatch) error {
	commandCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	output := &boundedCommandOutput{}
	var stdout, stderr io.Writer = output, output
	var decodeErrors *hardwarestall.DecodeErrorWatch
	if watch.hardware {
		// A GPU decode error stops the run at the next tick
		// rather than leaving it to limp on. Only stderr carries FFmpeg's
		// diagnostics, and a watch reads one stream, so the two pipes'
		// partial lines never interleave in it.
		decodeErrors = hardwarestall.NewDecodeErrorWatch(output, nil)
		stderr = decodeErrors
	}
	var process *hardwarestall.Command
	var err error
	if watch.remote != nil {
		if service.config.Remote == nil {
			return errors.New("start remote FFmpeg HLS packaging: remote transcode pool is not configured")
		}
		slog.Info("running remote playback transcode", "worker", watch.remote.worker,
			"executor", watch.remote.executor, "session_id", watch.session.ID)
		process, err = service.config.Remote.Start(commandCtx, remotetranscode.Job{
			Worker:    watch.remote.worker,
			Arguments: arguments,
			Source:    watch.remote.source,
			Dir:       watch.outputRoot,
			Outputs:   playbackRemoteOutputs,
			Stdout:    stdout,
			Stderr:    stderr,
		})
	} else {
		// With remote workers configured, say where a software transcode ran.
		if service.config.Remote != nil && !watch.hardware &&
			playbackStreamPlan(watch.session).Video.Action == transcode.ActionTranscode {
			slog.Info("running local playback transcode", "executor", "software", "session_id", watch.session.ID)
		}
		command := mediaexec.FFmpeg(commandCtx, service.config.FFmpegPath, arguments...)
		command.Dir = watch.outputRoot
		command.Stdout, command.Stderr = stdout, stderr
		start := service.startCommand
		if start == nil {
			start = func(command *exec.Cmd) (*hardwarestall.Command, error) { return hardwarestall.Start(command, nil) }
		}
		process, err = start(command)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("start FFmpeg HLS packaging: %w", err)
	}
	stop := func(cause error) error {
		cancel(cause)
		err, _ := process.Wait(commandCtx)
		return err
	}
	watcher := &stallWatch{ffmpegWatch: watch, firstOutput: service.firstOutputDeadline(), window: service.stallWindow(),
		demand: service.config.Demand, started: time.Now()}
	watcher.progressAt, watcher.segments = watcher.started, watch.base
	// decodeFailed is the run's GPU decode error as a stall, or nil.
	decodeFailed := func(now time.Time) *hardwareStallError {
		if decodeErrors == nil {
			return nil
		}
		found, ok := decodeErrors.Found()
		if !ok {
			return nil
		}
		stage := hardwarestall.StageFirstOutput
		if watcher.firstSegment() {
			stage = hardwarestall.StageMidStream
		}
		return &hardwareStallError{stage: stage, after: now.Sub(watcher.started), decodeError: &found}
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-process.Exited():
			if stall := decodeFailed(time.Now()); stall != nil && ctx.Err() == nil {
				if err := stop(stall); errors.Is(err, hardwarestall.ErrAbandoned) {
					stall.abandoned = true
				}
				return stall
			}
			if err, _ := process.Wait(commandCtx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("ffmpeg HLS packaging failed: %w (%s)", err, output.String())
			}
			return nil
		case <-ctx.Done():
			_ = stop(ctx.Err())
			return ctx.Err()
		case <-ticker.C:
			if watch.publisher != nil {
				if err := watch.publisher.publish(ctx, false); err != nil {
					_ = stop(err)
					return err
				}
			}
			if watch.vod != nil && watch.vod.shouldStop() {
				_ = stop(errVODRestart)
				return errVODRestart
			}
			if stall := decodeFailed(time.Now()); stall != nil {
				if err := stop(stall); errors.Is(err, hardwarestall.ErrAbandoned) {
					stall.abandoned = true
				}
				return stall
			}
			if stall := watcher.check(time.Now()); stall != nil {
				if err := stop(stall); errors.Is(err, hardwarestall.ErrAbandoned) {
					stall.abandoned = true
				}
				return stall
			}
		}
	}
}

// executorRecorder is the store that can correct a session's executor.
type executorRecorder interface {
	SetPlaybackSessionExecutor(context.Context, string, string) error
}

// softwarePlanRecorder is the store that can record a late fallback's
// software plan on its session.
type softwarePlanRecorder interface {
	SetPlaybackSessionSoftwarePlan(ctx context.Context, sessionID, streamPlanJSON string) error
}

// softwareFallbackSession is session as a late software fallback packages it:
// the software executor, and the plan capped as
// the planner caps a quarantined file's conversion (quarantinedSoftwareLevel)
// so software can keep up, whatever the GPU plan was (flat 4K60 at level 5.2
// included). It is deterministic, so delivery, validation and the package
// cache all derive the same session from the stored one.
func softwareFallbackSession(session storage.PlaybackSession) storage.PlaybackSession {
	fallback := session
	fallback.Executor, fallback.ExecutorDevice, fallback.CapabilityKey = "software", "", ""
	plan := playbackStreamPlan(session)
	if plan.Video.Action != transcode.ActionTranscode {
		return fallback
	}
	capped := plan
	transcode.FitH264Level(&capped, quarantinedSoftwareLevel, capped.ExpectedFrameRate)
	if capped.ExpectedWidth == plan.ExpectedWidth && capped.ExpectedHeight == plan.ExpectedHeight &&
		capped.OutputLevel == plan.OutputLevel && capped.ExpectedBitrate == plan.ExpectedBitrate {
		return fallback
	}
	if encoded, err := json.Marshal(capped); err == nil {
		fallback.StreamPlanJSON = string(encoded)
	}
	return fallback
}

// beginSoftwareFallback switches session to its software fallback: the
// publisher, and every viewer following a shared encode (now and later),
// validate and publish against the capped plan, and each of their session
// rows records the software executor and, when it changed, that plan. It
// returns the session to package.
func (service *DeliveryService) beginSoftwareFallback(session storage.PlaybackSession,
	publisher *packagePublisher) storage.PlaybackSession {
	fallback := softwareFallbackSession(session)
	sessions := []storage.PlaybackSession{session}
	if publisher != nil {
		publisher.session = fallback
		if publisher.broadcast != nil {
			for _, follower := range publisher.broadcast.markSoftware() {
				if follower.ID != session.ID {
					sessions = append(sessions, follower)
				}
			}
		}
	}
	service.recordSoftwareSessions(sessions...)
	return fallback
}

// recordSoftwareSessions records on each session's row that a software
// fallback packages it: the capped plan (softwareFallbackSession) when it
// differs and the store can record it, else the software executor alone.
func (service *DeliveryService) recordSoftwareSessions(sessions ...storage.PlaybackSession) {
	recorder, canRecordPlan := service.repository.(softwarePlanRecorder)
	var labels []string
	for _, session := range sessions {
		fallback := softwareFallbackSession(session)
		if !canRecordPlan || fallback.StreamPlanJSON == session.StreamPlanJSON {
			labels = append(labels, session.ID)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := recorder.SetPlaybackSessionSoftwarePlan(ctx, session.ID, fallback.StreamPlanJSON)
		cancel()
		if err != nil && !errors.Is(err, storage.ErrPlaybackSessionInvalid) {
			slog.Warn("playback session software plan could not be recorded")
		}
	}
	service.labelSoftware(labels...)
}

// labelSoftware sets the executor of the given sessions to software.
func (service *DeliveryService) labelSoftware(ids ...string) {
	recorder, ok := service.repository.(executorRecorder)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := recorder.SetPlaybackSessionExecutor(ctx, id, "software"); err != nil &&
			!errors.Is(err, storage.ErrPlaybackSessionInvalid) {
			slog.Warn("playback session executor could not be recorded")
		}
	}
}

// tripHardwareStall reports a playback stall to the process's breaker.
func (service *DeliveryService) tripHardwareStall(session storage.PlaybackSession, stall *hardwareStallError) {
	device := hardwarestall.DeviceKey(session.Executor, session.ExecutorDevice)
	trigger := hardwarestall.TriggerPlaybackMidStream
	if stall.stage == hardwarestall.StageFirstOutput {
		trigger = hardwarestall.TriggerPlaybackFirstOutput
	}
	if stall.decodeError != nil {
		trigger = hardwarestall.TriggerHardwareDecodeError
		if !stall.decodeError.Strong() && !stall.abandoned {
			// A weak error (a picture the GPU failed, which a damaged file
			// explains too) only sends playback to software, as it does
			// every generated decode: nothing is quarantined
			// and the device counts nothing. A killed FFmpeg that never
			// exited still pauses the device below.
			slog.Warn("a playback hardware transcode failed a picture; it falls back to software and blames nothing",
				"stage", stall.stage, "executor", session.Executor, "signature", stall.decodeError.Signature,
				"tier", string(stall.decodeError.Tier), "line", stall.decodeError.Line)
			return
		}
	}
	if stall.abandoned {
		// The killed FFmpeg is blocked in the driver: the GPU, not the file.
		trigger = hardwarestall.TriggerProcessAbandoned
	}
	vr := (session.Projection != "" && session.Projection != "rectilinear") ||
		(session.StereoLayout != "" && session.StereoLayout != "mono")
	media := hardwarestall.Media{Codec: playbackStreamPlan(session).Video.SourceCodec,
		Width: session.RenditionWidth, Height: session.RenditionHeight, VR: vr}
	service.config.HardwareStall.Trip(hardwarestall.Stall{Source: hardwarestall.SourcePlayback, Device: device,
		Backend: string(hwgraph.ForHWAccel(session.Executor)), Reason: stall.Error(), Trigger: trigger, Operation: hardwarestall.OperationPlaybackTranscode,
		Media: media, Timeout: stall.after, File: hardwarestall.File{BlobID: session.BlobID},
		SessionID: session.ID, SceneID: session.SceneID, Stage: stall.stage})
	if stall.decodeError != nil {
		slog.Warn("a playback hardware transcode reported a GPU error", "stage", stall.stage,
			"executor", session.Executor, "signature", stall.decodeError.Signature,
			"tier", string(stall.decodeError.Tier), "line", stall.decodeError.Line,
			"abandoned_process", stall.abandoned)
		return
	}
	slog.Info("playback hardware transcode stalled", "stage", stall.stage, "executor", session.Executor,
		"stall_ms", stall.after.Milliseconds(), "abandoned_process", stall.abandoned)
}
