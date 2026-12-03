package playback

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Velvet-Project/velvet-server/internal/sourceroot"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/timedactions"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
)

const (
	defaultPlaybackConcurrency   = 2
	defaultPlaybackTimeout       = 45 * time.Minute
	defaultPlaybackQueueCapacity = 1000
	playbackCleanupInterval      = 15 * time.Minute
	// downloadPackagingTimeout bounds a device download's conversion, which
	// may take longer than a viewer's.
	downloadPackagingTimeout = 2 * time.Hour
)

var hlsMapURI = regexp.MustCompile(`URI="([^"]+)"`)

type DeliveryRepository interface {
	ClaimPlaybackSession(context.Context, string) (storage.PlaybackSessionWork, error)
	CompletePlaybackSession(context.Context, string, []storage.CreatePlaybackResourceParams) ([]storage.PlaybackResource, error)
	FailPlaybackSession(context.Context, string) error
	ResetPlaybackSession(context.Context, string) error
	RecoverPlaybackSessions(context.Context, string, int) ([]string, error)
	ListExpiredPlaybackSessions(context.Context) ([]string, error)
	DeleteExpiredPlaybackSession(context.Context, string) error
}

type timedActionDeliveryRepository interface {
	ListRenditionTimedActions(context.Context, string, string) ([]storage.TimedActionTrack, error)
	ResolveTimedActionContent(context.Context, string, string, string) (storage.TimedActionContent, error)
}

type DeliveryConfig struct {
	FFmpegPath, FFprobePath, PersistentRoot, RuntimeRoot string
	Concurrency                                          int
	Timeout                                              time.Duration
	CapabilityResults                                    CapabilityResultRecorder
	// Startup receives per-session pipeline and first-publication marks.
	Startup *StartupTracker
	// HardwareStall is the process's stall breaker, shared with generated
	// assets: a hardware run that stalls trips it, and while it is open
	// delivery transcodes in software (see hardware_stall.go).
	HardwareStall *hardwarestall.Breaker
	// FirstOutputDeadline bounds a hardware run before its first segment;
	// zero is config.DefaultPlaybackFirstOutputDeadline.
	FirstOutputDeadline time.Duration
	// StallWindow bounds a hardware run without a new segment while a viewer
	// waits at its live edge; zero is config.DefaultPlaybackStallWindow.
	StallWindow time.Duration
	// Demand tells which viewers wait at the live edge. Without it a
	// published hardware run is never counted as stalled.
	Demand *DemandTracker
	// SoftwareVRMaxWidth, SoftwarePreset and SoftwareThreads shape a
	// software transcode so it keeps up (see software_frame.go); zero values
	// are config.DefaultPlaybackSoftwareVRMaxWidth,
	// config.DefaultPlaybackSoftwarePreset and every CPU the server may use.
	SoftwareVRMaxWidth int
	SoftwarePreset     string
	SoftwareThreads    int
	// Streaming, when set, counts every running encode as a stream, so
	// background work that backs off for viewers (the pHash backfill) also
	// backs off while a viewer waits for its package.
	Streaming *StreamingMonitor
	// GraphBuild is what this host's FFmpeg offers, so a hardware transcode
	// whose GPU scaler is missing scales on the CPU (hwgraph); nil is an
	// unknown build, every scaler assumed and the probe trusted to say.
	GraphBuild func() hwgraph.Build
	// EncodeMode is the encoder mode (hwgraph.EncodeModes) the capability
	// probe proved for a hardware executor's device; nil, or "" from it, is
	// the encoder's defaults.
	EncodeMode func(executor, device string) string
	// VOD lists an eligible transcode's whole duration up front and encodes
	// segments on demand (vod.go).
	VOD bool
	// CPUDecodeReady reports whether a device passed its CPU-decode GPU-encode
	// probe; nil means never.
	CPUDecodeReady func(executor, selector string) bool
	// Remote, when set, runs playback transcodes targeted at a remote worker
	// (or software video transcodes when remote software encoding is enabled).
	Remote RemoteRunner
}

type CapabilityResultRecorder interface {
	RecordGeneratedAssetCapabilityResult(string, bool)
}

type DeliveryService struct {
	repository DeliveryRepository
	config     DeliveryConfig
	ctx        context.Context
	cancel     context.CancelFunc
	queue      chan string
	waiters    sync.WaitGroup
	mu         sync.Mutex
	closed     bool
	active     map[string]context.CancelFunc
	flights    map[string]*packageFlight
	encoders   chan struct{}
	// paths is each file's working fallback per device (workingPaths).
	paths     *workingPaths
	pathsOnce sync.Once
	// downloadEncoders bounds the encoder slots device downloads may hold,
	// so viewers always keep one.
	downloadEncoders chan struct{}
	subscribers      chan struct{}
	closeErr         error
	// startCommand starts a playback FFmpeg; nil is hardwarestall.Start.
	// Tests replace it to stand for a process that never exits.
	startCommand func(*exec.Cmd) (*hardwarestall.Command, error)
	// vodSessions maps a viewer's session ID to its on-demand runner.
	vodSessions sync.Map
}

func NewDeliveryService(repository DeliveryRepository, config DeliveryConfig) (*DeliveryService, error) {
	if repository == nil || strings.TrimSpace(config.FFmpegPath) == "" ||
		strings.TrimSpace(config.PersistentRoot) == "" {
		return nil, errors.New("playback delivery configuration is incomplete")
	}
	if config.RuntimeRoot == "" {
		config.RuntimeRoot = os.TempDir()
	}
	if err := os.MkdirAll(config.RuntimeRoot, 0o750); err != nil {
		return nil, fmt.Errorf("create playback runtime root: %w", err)
	}
	if config.FFprobePath == "" {
		config.FFprobePath = "ffprobe"
	}
	if config.Concurrency == 0 {
		config.Concurrency = defaultPlaybackConcurrency
	}
	if config.Timeout == 0 {
		config.Timeout = defaultPlaybackTimeout
	}
	if config.Concurrency < 1 || config.Concurrency > 8 || config.Timeout < time.Minute || config.Timeout > 2*time.Hour {
		return nil, errors.New("playback delivery bounds are invalid")
	}
	ctx, cancel := context.WithCancel(context.Background())
	service := &DeliveryService{repository: repository, config: config, ctx: ctx, cancel: cancel,
		queue: make(chan string, defaultPlaybackQueueCapacity), active: map[string]context.CancelFunc{},
		flights: map[string]*packageFlight{}, encoders: make(chan struct{}, config.Concurrency),
		downloadEncoders: make(chan struct{}, max(1, config.Concurrency/2)),
		subscribers:      make(chan struct{}, defaultPlaybackQueueCapacity)}
	for range config.Concurrency {
		service.waiters.Add(1)
		go service.worker()
	}
	service.waiters.Add(1)
	go service.cleanupExpired()
	return service, nil
}

func (service *DeliveryService) Start(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return storage.ErrPlaybackSessionInvalid
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.closed {
		return ErrDeliveryUnavailable
	}
	if _, exists := service.active[sessionID]; exists {
		return nil
	}
	if len(service.active) >= defaultPlaybackQueueCapacity {
		return ErrDeliveryUnavailable
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case service.queue <- sessionID:
		service.active[sessionID] = nil
		return nil
	default:
		return ErrDeliveryUnavailable
	}
}

func (service *DeliveryService) Close() error {
	service.mu.Lock()
	if service.closed {
		service.mu.Unlock()
		return nil
	}
	service.closed = true
	service.cancel()
	service.mu.Unlock()
	service.waiters.Wait()
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.closeErr
}

func (service *DeliveryService) Recover(ctx context.Context) error {
	if err := service.removeExpired(ctx); err != nil {
		return err
	}
	after := ""
	for {
		ids, err := service.repository.RecoverPlaybackSessions(ctx, after, 500)
		if err != nil {
			return fmt.Errorf("recover playback sessions: %w", err)
		}
		for _, id := range ids {
			if err := service.enqueueRecovery(ctx, id); err != nil {
				return fmt.Errorf("restart playback session: %w", err)
			}
			after = id
		}
		if len(ids) < 500 {
			break
		}
	}
	return nil
}

func (service *DeliveryService) enqueueRecovery(ctx context.Context, sessionID string) error {
	service.mu.Lock()
	if service.closed {
		service.mu.Unlock()
		return ErrDeliveryUnavailable
	}
	if _, exists := service.active[sessionID]; exists {
		service.mu.Unlock()
		return nil
	}
	service.active[sessionID] = nil
	service.mu.Unlock()
	select {
	case service.queue <- sessionID:
		return nil
	case <-ctx.Done():
		service.mu.Lock()
		delete(service.active, sessionID)
		service.mu.Unlock()
		return ctx.Err()
	}
}

func (service *DeliveryService) Cancel(sessionID string) {
	service.mu.Lock()
	cancel := service.active[sessionID]
	service.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (service *DeliveryService) worker() {
	defer service.waiters.Done()
	for {
		select {
		case <-service.ctx.Done():
			return
		default:
		}
		select {
		case sessionID := <-service.queue:
			// Subscribers wait independently of the bounded encoder slots. Otherwise
			// a second viewer could queue behind the entire first movie's encode.
			select {
			case service.subscribers <- struct{}{}:
			case <-service.ctx.Done():
				return
			}
			service.waiters.Add(1)
			go func() {
				defer service.waiters.Done()
				defer func() { <-service.subscribers }()
				service.run(sessionID)
			}()
		case <-service.ctx.Done():
			return
		}
	}
}

func (service *DeliveryService) run(sessionID string) {
	defer func() {
		service.mu.Lock()
		delete(service.active, sessionID)
		service.mu.Unlock()
	}()
	// packageSession sets the deadline once it knows the session's purpose.
	ctx, cancel := context.WithCancel(service.ctx)
	defer cancel()
	service.mu.Lock()
	if _, active := service.active[sessionID]; active {
		service.active[sessionID] = cancel
	}
	service.mu.Unlock()
	if err := service.packageSession(ctx, sessionID); err != nil {
		failureCtx, failureCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer failureCancel()
		if errors.Is(err, context.Canceled) {
			if service.ctx.Err() == nil {
				return
			}
			if resetErr := service.repository.ResetPlaybackSession(failureCtx, sessionID); resetErr != nil {
				service.recordCloseError(fmt.Errorf("reset interrupted playback session: %w", resetErr))
			}
			return
		}
		slog.Warn("playback packaging failed", "restart_required", errors.Is(err, ErrRestartRequired),
			"timed_out", errors.Is(err, context.DeadlineExceeded))
		if failureErr := service.failSession(failureCtx, sessionID, err); failureErr != nil &&
			!errors.Is(failureErr, storage.ErrPlaybackSessionInvalid) &&
			!errors.Is(failureErr, storage.ErrPlaybackSessionNotFound) {
			service.recordCloseError(fmt.Errorf("persist failed playback session: %w", failureErr))
		}
	}
}

// restartRecorder is the store that can end a session with a client-visible
// failure code.
type restartRecorder interface {
	FailPlaybackSessionWithCode(context.Context, string, string) error
}

// failSession ends a session whose packaging failed. One the client must
// replace (ErrRestartRequired) keeps RestartRequiredCode, so its manifest
// and resources answer 409 playback_restart_required.
func (service *DeliveryService) failSession(ctx context.Context, sessionID string, cause error) error {
	if recorder, ok := service.repository.(restartRecorder); ok && errors.Is(cause, ErrRestartRequired) {
		return recorder.FailPlaybackSessionWithCode(ctx, sessionID, RestartRequiredCode)
	}
	return service.repository.FailPlaybackSession(ctx, sessionID)
}

func (service *DeliveryService) cleanupExpired() {
	defer service.waiters.Done()
	ticker := time.NewTicker(playbackCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(service.ctx, 30*time.Second)
			if err := service.removeExpired(ctx); err != nil && !errors.Is(err, context.Canceled) {
				service.recordCloseError(err)
			}
			cancel()
		case <-service.ctx.Done():
			return
		}
	}
}

func (service *DeliveryService) recordCloseError(err error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.closeErr = errors.Join(service.closeErr, err)
}

func (service *DeliveryService) removeExpired(ctx context.Context) error {
	service.prunePackageCache()
	expired, err := service.repository.ListExpiredPlaybackSessions(ctx)
	if err != nil {
		return fmt.Errorf("purge expired playback sessions: %w", err)
	}
	for _, id := range expired {
		if err := os.RemoveAll(filepath.Join(service.config.PersistentRoot, "playback", id)); err != nil {
			return fmt.Errorf("remove expired playback package: %w", err)
		}
		if err := service.repository.DeleteExpiredPlaybackSession(ctx, id); err != nil {
			return fmt.Errorf("delete expired playback session: %w", err)
		}
	}
	return nil
}

func (service *DeliveryService) packageSession(ctx context.Context, sessionID string) error {
	// A lease its plan took on a cached package ends with the session's
	// delivery, however that ends (claim, staging, lock, a joined flight).
	defer releaseSessionLeases(sessionID)
	started := time.Now()
	claimCtx, cancelClaim := context.WithTimeout(ctx, service.config.Timeout)
	work, err := service.repository.ClaimPlaybackSession(claimCtx, sessionID)
	cancelClaim()
	if err != nil {
		return fmt.Errorf("claim playback session: %w", err)
	}
	ctx, cancel := context.WithDeadline(ctx, started.Add(service.packagingTimeout(work.Session)))
	defer cancel()
	if _, progressive := service.repository.(progressiveDeliveryRepository); progressive {
		return service.followPackage(ctx, work)
	}
	return service.packageWork(ctx, work, nil)
}

// packagingTimeout bounds one session's packaging.
func (service *DeliveryService) packagingTimeout(session storage.PlaybackSession) time.Duration {
	if session.Purpose == storage.PlaybackPurposeDownload {
		return max(service.config.Timeout, downloadPackagingTimeout)
	}
	return service.config.Timeout
}

func (service *DeliveryService) packageWork(ctx context.Context, work storage.PlaybackSessionWork, flight *packageFlight) error {
	sessionID := work.Session.ID
	stageRoot, err := os.MkdirTemp(service.config.RuntimeRoot, "velvet-playback-")
	if err != nil {
		return fmt.Errorf("create playback staging directory: %w", err)
	}
	defer os.RemoveAll(stageRoot)
	defer forgetStage(stageRoot)
	key := playbackPackageKey(work)
	if key != "" {
		unlock, err := lockPackage(ctx, filepath.Join(service.config.PersistentRoot, "playback-packages", key))
		if err != nil {
			return err
		}
		defer unlock()
	}
	publisher := newPackagePublisher(service, work, stageRoot)
	if publisher != nil {
		publisher.broadcast = flight
	}
	cachedRoot := service.cachedPackageRoot(key)
	cached := cachedRoot != ""
	if cached && publisher != nil {
		publisher.raw = cachedRoot
		publisher.checksums = cachedChecksums(cachedRoot)
	} else if cached {
		cached = service.loadCachedPackage(ctx, key, stageRoot)
	}
	var packageErr error
	softwareFallback := false
	if cached {
		service.config.Startup.PipelineStarted(sessionID, "cached")
	} else {
		// The encoder slot is held for the encode only. It is released before
		// the package is cached: a software fallback caches under the
		// software key, whose lock a software session may hold while it waits
		// for this very slot (lock order: package lock, then slot).
		releaseSlot := func() {}
		if work.Session.Purpose == storage.PlaybackPurposeDownload && service.downloadEncoders != nil {
			select {
			case service.downloadEncoders <- struct{}{}:
				var once sync.Once
				releaseDownload := func() { once.Do(func() { <-service.downloadEncoders }) }
				defer releaseDownload()
				releaseSlot = releaseDownload
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if service.encoders != nil {
			select {
			case service.encoders <- struct{}{}:
				var once sync.Once
				releaseDownload := releaseSlot
				releaseSlot = func() { once.Do(func() { <-service.encoders }); releaseDownload() }
				defer releaseSlot()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		defer service.config.Streaming.Begin()()
		pipelineMode := "copy"
		if playbackStreamPlan(work.Session).Video.Action == transcode.ActionTranscode {
			pipelineMode = "transcode"
		}
		service.config.Startup.PipelineStarted(sessionID, pipelineMode)
		// A runner wakes its waiters when this delivery ends, however it ends.
		defer func() {
			if publisher != nil && publisher.vod != nil {
				publisher.vod.close()
			}
		}()
		for _, location := range work.Locations {
			publisher.resetUnpublished()
			if err := clearPlaybackStage(stageRoot); err != nil {
				return err
			}
			input, err := securePlaybackInput(location)
			if err != nil {
				packageErr = err
				continue
			}
			if publisher != nil {
				publisher.input = input
				publisher.sourceInfo, err = os.Stat(input)
				if err != nil {
					packageErr = err
					continue
				}
				if publisher.vod != nil {
					publisher.vod.close()
				}
				publisher.vod = nil
				if flight != nil && service.vodEligible(work.Session, input) {
					publisher.vod = newVODRunner(stageRoot, work.Session)
				}
			}
			fellBack, err := service.invokeFFmpeg(ctx, input, stageRoot, work.Session, publisher)
			softwareFallback = fellBack
			// A late software fallback packaged the capped software plan; the
			// package is validated against that plan.
			packaged := work.Session
			if fellBack {
				packaged = softwareFallbackSession(work.Session)
			}
			if publisher != nil && publisher.vod != nil {
				// An on-demand package covers the title from 0.
				packaged.StartPositionMS = 0
			}
			if err != nil {
				if publisher != nil && publisher.started {
					return err
				}
				packageErr = err
				continue
			}
			if err := service.validateHLSPackage(ctx, stageRoot, packaged, 0); err != nil {
				if publisher != nil && publisher.started {
					return err
				}
				packageErr = err
				continue
			}
			// Progressive delivery extracted captions before publication. Never rewrite
			// those bytes: published immutable resources may share their inode.
			if publisher == nil {
				if err := service.extractCaption(ctx, input, stageRoot, work.Session); err != nil {
					packageErr = err
					continue
				}
			}
			if work.SourceSHA256 != "" {
				digest, digestErr := fileSHA256(ctx, input)
				if digestErr != nil || digest != work.SourceSHA256 {
					packageErr = errors.New("playback source changed while packaging")
					if publisher != nil && publisher.started {
						return packageErr
					}
					continue
				}
			}
			packageErr = nil
			break
		}
		if packageErr != nil {
			return fmt.Errorf("package playback replicas: %w", packageErr)
		}
		releaseSlot()
		var known map[string]string
		if publisher != nil {
			known = publisher.checksums
		}
		// An on-demand package from a later start covers the title from 0,
		// which its start's key does not describe: it is not cached.
		cacheKey := key
		if publisher != nil && publisher.vod != nil && work.Session.StartPositionMS > 0 {
			cacheKey = ""
		}
		if err := service.cacheProducedPackage(ctx, work, cacheKey, softwareFallback, stageRoot, known); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("completed HLS package could not be cached", "error", err)
		}
	}
	if publisher != nil {
		return publisher.publish(ctx, true)
	}
	stageChapters(stageRoot, service.sessionChapters(ctx, work.Session))
	resources, err := rewritePlaybackSnapshot(ctx, sessionID, stageRoot, expectedBandwidth(work.Session),
		make(map[string]namedPlaybackResource), cachedChecksums(cachedRoot), nil, playbackStreamPlan(work.Session).ExpectedDurationMS,
		work.Session.StartPositionMS)
	if err != nil {
		return err
	}
	timedResources, err := service.materializeTimedActionResources(ctx, stageRoot, work.Session)
	if err != nil {
		return err
	}
	resources = append(resources, timedResources...)
	storageRoot, err := publishPlaybackPackage(ctx, service.config.PersistentRoot, sessionID, stageRoot)
	if err != nil {
		return err
	}
	for index := range resources {
		resources[index].StorageKey = filepath.ToSlash(filepath.Join("playback", sessionID,
			filepath.Base(resources[index].StorageKey)))
	}
	if _, err := service.repository.CompletePlaybackSession(ctx, sessionID, resources); err != nil {
		_ = os.RemoveAll(storageRoot)
		return fmt.Errorf("publish playback session catalog: %w", err)
	}
	service.config.Startup.FirstSegmentPublished(sessionID)
	return nil
}

func (service *DeliveryService) materializeTimedActionResources(ctx context.Context, root string,
	session storage.PlaybackSession) ([]storage.CreatePlaybackResourceParams, error) {
	repository, ok := service.repository.(timedActionDeliveryRepository)
	if !ok {
		return []storage.CreatePlaybackResourceParams{}, nil
	}
	tracks, err := repository.ListRenditionTimedActions(ctx, session.LibraryID, session.RenditionID)
	if err != nil {
		return nil, fmt.Errorf("list playback timed actions: %w", err)
	}
	resources := make([]storage.CreatePlaybackResourceParams, 0, len(tracks))
	for sequence, track := range tracks {
		if !track.Enabled || track.ParseStatus != "playable" {
			continue
		}
		content, err := repository.ResolveTimedActionContent(ctx, session.LibraryID, session.RenditionID, track.AssetID)
		if err != nil {
			return nil, fmt.Errorf("resolve playback timed action: %w", err)
		}
		input, err := secureTimedActionInput(content.SourceRoot, content.RelativePath)
		if err != nil {
			return nil, err
		}
		sourceDigest, err := fileSHA256(ctx, input)
		if err != nil || sourceDigest != track.ChecksumSHA256 {
			return nil, errors.New("timed-action source bytes did not match the catalog")
		}
		resourceID, err := opaquePlaybackID()
		if err != nil {
			return nil, err
		}
		storageKey := resourceID + ".funscript"
		destination := filepath.Join(root, storageKey)
		durationMS := playbackStreamPlan(session).ExpectedDurationMS
		if err := normalizeTimedActionFile(ctx, input, destination, durationMS); err != nil {
			return nil, fmt.Errorf("stage timed-action resource: %w", err)
		}
		info, err := os.Stat(destination)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return nil, errors.New("staged timed-action resource is invalid")
		}
		digest, err := fileSHA256(ctx, destination)
		if err != nil {
			return nil, fmt.Errorf("hash timed-action playback resource: %w", err)
		}
		metadata, err := json.Marshal(map[string]any{"assetId": track.AssetID, "axis": track.Axis,
			"variant": track.Variant, "label": track.Label, "isDefault": track.IsDefault,
			"bindingOffsetMs": track.BindingOffsetMS, "parserVersion": track.ParserVersion,
			"detectedVersion": track.DetectedVersion})
		if err != nil {
			return nil, fmt.Errorf("encode timed-action resource metadata: %w", err)
		}
		resources = append(resources, storage.CreatePlaybackResourceParams{ID: resourceID, Kind: "timed_action",
			SequenceNumber: sequence, StorageKey: storageKey, ContentType: "application/prs.funscript+json",
			SizeBytes: info.Size(), ChecksumSHA256: digest, MetadataJSON: string(metadata)})
	}
	return resources, nil
}

func normalizeTimedActionFile(ctx context.Context, source, destination string, durationMS int64) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	parsed, err := timedactions.Parse(&contextReader{ctx: ctx, reader: input},
		timedactions.Limits{MaxBytes: 8 << 20, MaxActions: 200_000}, durationMS)
	if err != nil {
		return fmt.Errorf("validate timed-action playback timeline: %w", err)
	}
	payload, err := timedactions.CanonicalJSON(parsed)
	if err != nil {
		return fmt.Errorf("encode timed-action playback resource: %w", err)
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	if _, err = output.Write(payload); err == nil {
		err = output.Sync()
	}
	if closeErr := output.Close(); err == nil {
		err = closeErr
	}
	return err
}

func secureTimedActionInput(sourceRoot, relativePath string) (string, error) {
	return securePlaybackInput(storage.PlaybackLocation{SourceRoot: sourceRoot, RelativePath: relativePath})
}

func copyBoundedFile(ctx context.Context, source, destination string, maximum int64) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil || info.Size() <= 0 || info.Size() > maximum {
		return errors.New("source exceeds its supported bounds")
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(output, &contextReader{ctx: ctx, reader: io.LimitReader(input, maximum+1)})
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written != info.Size() || written > maximum {
		return errors.New("source changed or exceeded its supported bounds")
	}
	return nil
}

func (service *DeliveryService) extractCaption(ctx context.Context, input, outputRoot string,
	session storage.PlaybackSession) error {
	plan := playbackStreamPlan(session)
	if plan.Subtitle.Action == transcode.ActionOmit {
		return nil
	}
	captionPath := filepath.Join(outputRoot, "captions.vtt")
	codec := "webvtt"
	if plan.Subtitle.Action == transcode.ActionCopy && plan.Subtitle.SourceCodec == "webvtt" {
		codec = "copy"
	}
	command := mediaexec.FFmpeg(ctx, service.config.FFmpegPath, "-hide_banner", "-loglevel", "error", "-nostdin",
		"-y", "-i", input, "-map", "0:s:0", "-c:s", codec, captionPath)
	if err := command.Run(); err != nil {
		_ = os.Remove(captionPath)
		return fmt.Errorf("extract selected caption track: %w", err)
	}
	info, err := os.Stat(captionPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 16<<20 {
		_ = os.Remove(captionPath)
		return errors.New("selected caption track produced an invalid resource")
	}
	return nil
}

func clearPlaybackStage(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("list playback staging directory: %w", err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return fmt.Errorf("reset playback staging directory: %w", err)
		}
	}
	return nil
}

// hardwareTranscode reports whether session converts its video on a GPU.
func hardwareTranscode(session storage.PlaybackSession) bool {
	return playbackStreamPlan(session).Video.Action == transcode.ActionTranscode && session.Executor != "" &&
		session.Executor != "software"
}

// hardwareRefused reports whether session's GPU must not start an encode of
// it now: its device is paused, or its file went on the GPU quarantine list
// after the session chose the GPU.
func (service *DeliveryService) hardwareRefused(session storage.PlaybackSession) bool {
	return service.config.HardwareStall.Open(hardwarestall.DeviceKey(session.Executor, session.ExecutorDevice)) ||
		service.config.HardwareStall.FileExcluded(session.BlobID)
}

// acquireDecodeSlot takes session's device slot for its source's decode
// class (hardwarestall.DecodeSlots) for its hardware run.
// Playback never waits behind generated work: generated decodes holding the
// slot are stopped (software redoes them) and only their exit is waited for,
// at most twice hardwarestall.KillGrace. It fails with
// hardwarestall.ErrDecodeSlotBusy when other playback holds every slot. A
// decode no class bounds on its device holds nothing.
func (service *DeliveryService) acquireDecodeSlot(ctx context.Context, session storage.PlaybackSession) (func(), error) {
	media := hardwarestall.Media{Codec: playbackStreamPlan(session).Video.SourceCodec,
		Width: session.RenditionWidth, Height: session.RenditionHeight}
	return service.config.HardwareStall.DecodeSlots().AcquireInteractive(ctx,
		hardwarestall.DeviceKey(session.Executor, session.ExecutorDevice), hardwarestall.DecodeClass(media),
		2*hardwarestall.KillGrace)
}

// invokeFFmpeg packages session into outputRoot. softwareFallback reports
// that a hardware session was packaged in software instead (its device was
// paused, or its run failed before publishing anything), so the package
// belongs to the software executor.
func (service *DeliveryService) invokeFFmpeg(ctx context.Context, input, outputRoot string,
	session storage.PlaybackSession, publishers ...*packagePublisher) (softwareFallback bool, err error) {
	var publisher *packagePublisher
	if len(publishers) > 0 {
		publisher = publishers[0]
	}
	hardware := hardwareTranscode(session)
	inSoftware := func(cause fallbackCause) (bool, error) {
		slog.Info("playback transcodes in software", "executor", session.Executor, "cause", cause.String())
		fallback := service.beginSoftwareFallback(session, publisher)
		if err := service.invokeFFmpegExecutor(ctx, input, outputRoot, fallback, "software", decodeOnDevice, publishers...); err != nil {
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			// A new session can still be planned: on another GPU, or in software.
			return true, fmt.Errorf("%w: software in place of a paused GPU failed: %w", ErrRestartRequired, err)
		}
		if cause.remembered() {
			service.workingPaths().remember(session, decodeInSoftware)
		}
		return true, nil
	}
	// onCPUDecode runs the session's GPU encoder with the CPU decoding. If it
	// fails before publishing, software follows.
	onCPUDecode := func(cause fallbackCause) (bool, error) {
		slog.Info("playback decodes on the CPU and encodes on the GPU", "executor", session.Executor, "cause", cause.String())
		err := service.invokeFFmpegExecutor(ctx, input, outputRoot, session, session.Executor, decodeOnCPU, publishers...)
		if err == nil {
			err = service.validateHLSPackage(ctx, outputRoot, session, 0)
		}
		if err == nil {
			if cause.remembered() {
				service.workingPaths().remember(session, decodeOnCPU)
			}
			return false, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// Trip only on device evidence: the CPU decoder is the likely cause
		// of a plain stall.
		var stall *hardwareStallError
		if errors.As(err, &stall) && (stall.abandoned || stall.decodeError != nil) {
			service.tripHardwareStall(session, stall)
		}
		if publisher != nil && publisher.started {
			return false, fmt.Errorf("%w: %w", ErrRestartRequired, err)
		}
		if err := clearPlaybackStage(outputRoot); err != nil {
			return false, err
		}
		return inSoftware(cause)
	}
	// Not "fallback": that name is the software session further down.
	fallBackFrom := func(cause fallbackCause) (bool, error) {
		if cpuDecodeFirst(cause, service.cpuDecodeReady(session)) {
			return onCPUDecode(cause)
		}
		return inSoftware(cause)
	}
	refusedCause := func() fallbackCause {
		if service.config.HardwareStall.Open(hardwarestall.DeviceKey(session.Executor, session.ExecutorDevice)) {
			return causeDevicePaused
		}
		return causeFileQuarantined
	}
	if hardware && service.hardwareRefused(session) {
		// The session chose the GPU before a stall opened the breaker, or
		// before its file went on the GPU quarantine list.
		slog.Info("hardware stall breaker open or file quarantined; playback falls back from GPU decode",
			"executor", session.Executor)
		return fallBackFrom(refusedCause())
	}
	if !hardware {
		return false, service.invokeFFmpegExecutor(ctx, input, outputRoot, session, "software", decodeOnDevice, publishers...)
	}
	// Known before any GPU decode: a recent session of the file on this device
	// found its working path, or the GPU's decoder is not trusted with it.
	if site, ok := service.workingPaths().lookup(session); ok {
		if site == decodeInSoftware {
			return inSoftware(causeRemembered)
		}
		if site == decodeOnCPU && service.cpuDecodeReady(session) {
			return onCPUDecode(causeRemembered)
		}
	}
	if playbackStreamPlan(session).GPUDecodeUnsupported && service.cpuDecodeReady(session) {
		return onCPUDecode(causeSourceUnsupported)
	}
	releaseSlot, slotErr := service.acquireDecodeSlot(ctx, session)
	if slotErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// Other playback holds the device's every slot for this source's
		// decode class: no GPU decode, as on a paused device.
		slog.Info("the GPU already plays as many sources of this kind as it safely can; playback falls back from GPU decode",
			"executor", session.Executor)
		return fallBackFrom(causeDecodeSlotBusy)
	}
	// Released however the hardware run ends, a panic included; release is
	// idempotent.
	defer releaseSlot()
	if service.hardwareRefused(session) {
		// A generated decode stopped for this session may have left the
		// device paused (an FFmpeg the driver held).
		releaseSlot()
		slog.Info("hardware stall breaker open or file quarantined; playback falls back from GPU decode",
			"executor", session.Executor)
		return fallBackFrom(refusedCause())
	}
	hardwareErr := service.invokeFFmpegExecutor(ctx, input, outputRoot, session, session.Executor, decodeOnDevice, publishers...)
	// The software fallback below needs no GPU slot.
	releaseSlot()
	if hardwareErr == nil {
		validated := session
		if publisher != nil && publisher.vod != nil {
			validated.StartPositionMS = 0
		}
		hardwareErr = service.validateHLSPackage(ctx, outputRoot, validated, 0)
	}
	if hardwareErr == nil {
		if service.config.CapabilityResults != nil && session.CapabilityKey != "" {
			service.config.CapabilityResults.RecordGeneratedAssetCapabilityResult(session.CapabilityKey, true)
		}
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var stall *hardwareStallError
	if errors.As(hardwareErr, &stall) {
		service.tripHardwareStall(session, stall)
	}
	if service.config.CapabilityResults != nil && session.CapabilityKey != "" {
		service.config.CapabilityResults.RecordGeneratedAssetCapabilityResult(session.CapabilityKey, false)
	}
	if publisher != nil && publisher.started {
		// Viewers already have hardware segments, and a software encode
		// cannot join them seamlessly (a new init, restarted fragment
		// numbers, a different frame). The session ends with
		// playback_restart_required; the client starts a new one at its
		// position, which the paused device sends to another GPU or software.
		slog.Info("playback must restart after a hardware failure in a published stream",
			"executor", session.Executor, "stalled", stall != nil)
		return false, fmt.Errorf("%w: %w", ErrRestartRequired, hardwareErr)
	}
	cause := causeOutputFailed
	switch {
	case service.config.HardwareStall.Open(hardwarestall.DeviceKey(session.Executor, session.ExecutorDevice)):
		cause = causeDevicePaused
	case stall != nil && stall.decodeError != nil:
		cause = causeDecodeError
	case stall != nil:
		cause = causeStalled
	}
	if err := clearPlaybackStage(outputRoot); err != nil {
		return false, err
	}
	if cpuDecodeFirst(cause, service.cpuDecodeReady(session)) {
		return onCPUDecode(cause)
	}
	fallback := service.beginSoftwareFallback(session, publisher)
	if err := service.invokeFFmpegExecutor(ctx, input, outputRoot, fallback, "software", decodeOnDevice, publishers...); err != nil {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		// The client can still start again: in software, or on another GPU.
		return true, fmt.Errorf("%w: software fallback failed: %w", ErrRestartRequired, err)
	}
	if cause.remembered() {
		service.workingPaths().remember(session, decodeInSoftware)
	}
	return true, nil
}

func validateHLSStreamGraph(payload []byte, plan transcode.Plan, viewMode, stereoLayout string,
	probeDuration time.Duration) error {
	var probe struct {
		Streams []struct {
			CodecType     string `json:"codec_type"`
			CodecName     string `json:"codec_name"`
			PixelFormat   string `json:"pix_fmt"`
			Channels      int64  `json:"channels"`
			ColorTransfer string `json:"color_transfer"`
			Bitrate       string `json:"bit_rate"`
			Width         int64  `json:"width"`
			Height        int64  `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
			Bitrate  string `json:"bit_rate"`
		} `json:"format"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return fmt.Errorf("decode HLS stream graph: %w", err)
	}
	videoSeen, audioSeen := false, false
	for _, stream := range probe.Streams {
		switch stream.CodecType {
		case "video":
			videoSeen = playbackCodecMatches(stream.CodecName, plan.Video.OutputCodec) && stream.Width > 0 &&
				stream.Height > 0 && (plan.ExpectedWidth == 0 || stream.Width <= plan.ExpectedWidth) &&
				(plan.ExpectedHeight == 0 || stream.Height <= plan.ExpectedHeight)
			if viewMode == string(ViewModeDerived2D) &&
				(stream.Width != plan.ExpectedWidth || stream.Height != plan.ExpectedHeight) {
				return errors.New("derived 2D HLS does not match the computed eye geometry")
			}
			if plan.ToneMapHDR && (strings.EqualFold(stream.ColorTransfer, "smpte2084") ||
				strings.EqualFold(stream.ColorTransfer, "arib-std-b67") || strings.Contains(stream.PixelFormat, "10")) {
				return errors.New("HLS output retained HDR transfer after tone mapping")
			}
		case "audio":
			audioSeen = playbackCodecMatches(stream.CodecName, plan.Audio.OutputCodec) &&
				(plan.ExpectedAudioChannels == 0 || stream.Channels == plan.ExpectedAudioChannels)
		}
	}
	duration, durationErr := strconv.ParseFloat(probe.Format.Duration, 64)
	expectedDuration := float64(plan.ExpectedDurationMS) / 1000
	durationOK := durationErr == nil && !math.IsNaN(duration) && !math.IsInf(duration, 0) && duration > 0
	if durationOK {
		if probeDuration > 0 {
			// A copied init segment can report the source duration while the
			// playlist window is only the first fragment.
			durationOK = hlsDurationWithin(duration, probeDuration.Seconds()) ||
				hlsDurationWithin(duration, expectedDuration)
		} else if expectedDuration > 0 {
			durationOK = hlsDurationWithin(duration, expectedDuration)
		}
	}
	if !durationOK || !videoSeen ||
		(plan.Audio.Action != transcode.ActionOmit && !audioSeen) || (plan.Audio.Action == transcode.ActionOmit && audioSeen) {
		return errors.New("HLS output does not match the requested stream graph")
	}
	bitrate, _ := strconv.ParseInt(probe.Format.Bitrate, 10, 64)
	// The first fragment includes a keyframe, so its bitrate is not the stream average.
	if probeDuration == 0 && plan.ExpectedBitrate > 0 && bitrate > plan.ExpectedBitrate*125/100 {
		return errors.New("HLS output exceeds the requested bitrate envelope")
	}
	return nil
}

func hlsDurationWithin(observed, expected float64) bool {
	return expected > 0 && observed >= expected-1 && observed <= expected+2
}

func playbackCodecMatches(observed, planned string) bool {
	observed, planned = strings.ToLower(strings.TrimSpace(observed)), strings.ToLower(strings.TrimSpace(planned))
	return observed == planned || planned == "h264" && observed == "avc1" || planned == "aac" && observed == "aac"
}

func (service *DeliveryService) validateHLSPackage(ctx context.Context, root string, session storage.PlaybackSession,
	probeDuration time.Duration) error {
	manifest, err := os.ReadFile(filepath.Join(root, "media.m3u8"))
	if err != nil || !strings.HasPrefix(string(manifest), "#EXTM3U") || !strings.Contains(string(manifest), "#EXT-X-MAP") {
		return errors.New("live transcode probe did not produce a valid HLS manifest")
	}
	initInfo, initErr := os.Stat(filepath.Join(root, "init.mp4"))
	segments, segmentErr := filepath.Glob(filepath.Join(root, "segment-*.m4s"))
	if initErr != nil || !initInfo.Mode().IsRegular() || initInfo.Size() == 0 || segmentErr != nil || len(segments) == 0 {
		return errors.New("live transcode probe did not produce a complete HLS package")
	}
	command := mediaexec.FFprobe(ctx, service.config.FFprobePath, "-v", "error", "-show_entries",
		"stream=codec_type,codec_name,width,height,pix_fmt,color_transfer,channels,bit_rate:format=duration,bit_rate", "-of", "json",
		filepath.Join(root, "media.m3u8"))
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("probe HLS stream graph: %w", err)
	}
	plan := playbackStreamPlan(session)
	if session.StartPositionMS > 0 && plan.ExpectedDurationMS > session.StartPositionMS {
		plan.ExpectedDurationMS -= session.StartPositionMS
	}
	if err := service.validateDeliveredMedia(ctx, root, session, probeDuration); err != nil {
		return err
	}
	return validateHLSStreamGraph(output, plan, session.ViewMode, session.StereoLayout, probeDuration)
}

// invokeFFmpegExecutor packages session with executor into outputRoot.
func (service *DeliveryService) invokeFFmpegExecutor(ctx context.Context, input, outputRoot string,
	session storage.PlaybackSession, executor string, decode decodeSite, publishers ...*packagePublisher) error {
	return service.invokeFFmpegExecutorWithRemote(ctx, input, outputRoot, session, executor, decode, true, publishers...)
}

func (service *DeliveryService) invokeFFmpegExecutorWithRemote(ctx context.Context, input, outputRoot string,
	session storage.PlaybackSession, executor string, decode decodeSite, allowRemote bool,
	publishers ...*packagePublisher) error {
	plan := playbackStreamPlan(session)
	noteStageExecutor(outputRoot, executor)
	videoTranscode := plan.Video.Action == transcode.ActionTranscode
	softwareTranscode := executor == "software" && videoTranscode

	deviceSelector := session.ExecutorDevice
	modeSelector := session.ExecutorDevice
	ffmpegInput := input
	var remote *remoteRun
	softwareThreads := service.softwareThreads()

	if videoTranscode && executor != "software" {
		if workerName, localSelector, isRemote := remotedevice.Split(session.ExecutorDevice); isRemote {
			if service.config.Remote == nil {
				return errors.New("remote transcode pool is not configured")
			}
			deviceSelector = localSelector
			ffmpegInput = mediaexec.RemoteSourceInput
			remote = &remoteRun{worker: workerName, executor: executor, source: input}
		}
	} else if softwareTranscode && allowRemote && service.config.Remote != nil {
		if workerName, workerThreads, ok := service.config.Remote.SoftwareWorker(); ok {
			if workerThreads > 0 {
				softwareThreads = workerThreads
			}
			ffmpegInput = mediaexec.RemoteSourceInput
			remote = &remoteRun{worker: workerName, executor: "software", source: input}
		}
	}

	var decodeThreads, encodeThreads int
	if softwareTranscode {
		plan.ExpectedWidth, plan.ExpectedHeight, _ = softwareVRFrame(session, plan, service.softwareVRMaxWidth())
		decodeThreads, encodeThreads = splitSoftwareThreads(softwareThreads)
	}
	// Keep decoder surfaces on their device through scaling and encoding on
	// every backend with a GPU scaler in this FFmpeg build (hwgraph
	// PlaybackTranscode: scale_cuda, scale_vaapi, vpp_qsv, scale_vt). CPU eye
	// conversion and tone mapping still require the software filter path,
	// with the decode still on the GPU.
	// A CPU-decoded graph is not Resident, so gpuScale is false for it.
	cpuDecode := decode == decodeOnCPU && executor != "software" && videoTranscode
	derived := session.ViewMode == string(ViewModeDerived2D) && videoTranscode
	var view transcode.Derived2DView
	if derived {
		var err error
		if view, err = derived2DView(session, plan); err != nil {
			return err
		}
	}
	graph := service.playbackGraph(executor, deviceSelector, plan.Video.SourceCodec, decode,
		view.SourceWidth(), view.SourceHeight())
	gpuScale := graph.Resident() && videoTranscode &&
		!derived && !plan.ToneMapHDR &&
		plan.ExpectedWidth > 0 && plan.ExpectedHeight > 0
	// A derived 2D view crops (and shrinks) its region on the GPU, so only
	// that region is copied off for the CPU projection.
	viewCrop := ""
	if derived && !plan.ToneMapHDR && plan.ExpectedWidth > 0 && plan.ExpectedHeight > 0 {
		viewCrop = graph.EyeCrop(view.Region, view.ScaledWidth, view.ScaledHeight)
	}
	gpuFrames := gpuScale || executor == "vaapi"
	arguments := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	if videoTranscode {
		if cpuDecode {
			arguments = append(arguments, "-threads", strconv.Itoa(service.softwareThreads()))
			arguments = append(arguments, graph.EncodeDeviceArgs()...)
		} else {
			decodeArgs, err := transcode.HardwareDecodeArgsFor(executor, deviceSelector, plan.Video.SourceCodec)
			if err != nil {
				return err
			}
			arguments = append(arguments, decodeArgs...)
			if gpuScale || viewCrop != "" {
				arguments = append(arguments, graph.KeepOnDevice()...)
			}
			if !gpuScale {
				arguments = append(arguments, graph.ReuploadDeviceArgs()...)
			}
		}
	}
	if softwareTranscode {
		arguments = append(arguments, "-threads", strconv.Itoa(decodeThreads))
	}
	var vod *vodRunner
	if len(publishers) > 0 && publishers[0] != nil {
		vod = publishers[0].vod
	}
	// build completes the arguments for a run; an on-demand run starts at
	// segment vodStart (see vod.go).
	build := func(vodStart int) ([]string, error) {
		arguments := slices.Clone(arguments)
		startMS := session.StartPositionMS
		if vod != nil {
			startMS = int64(vodStart) * segmentMS
		}
		startAt := startMS > 0 && (plan.Video.Action == transcode.ActionTranscode || copiesVideo(plan))
		if startAt && copiesVideo(plan) {
			// Copied video starts on the planned keyframe (copy_start.go).
			arguments = append(arguments, "-ss", copySeekSeconds(startMS))
		} else if startAt {
			// A frame-accurate input seek (the video is decoded anyway); -copyts
			// below keeps the source timestamps, so segments carry scene time.
			arguments = append(arguments, "-ss", startSeconds(startMS))
		}
		arguments = append(arguments, "-i", ffmpegInput, "-map", "0:v:0")
		if plan.Audio.Action != transcode.ActionOmit {
			arguments = append(arguments, "-map", "0:a:0")
		}
		if plan.Video.Action == transcode.ActionCopy {
			arguments = append(arguments, "-c:v", "copy")
			if startAt {
				// Scene time, as a package from 0 has it.
				arguments = append(arguments, "-copyts", "-start_at_zero")
			}
		} else {
			filters := make([]string, 0, 2)
			filters = append(filters, deliveryLimitFilters(plan, executor, gpuFrames)...)
			if viewCrop != "" {
				filters = append(filters, viewCrop)
				if project := view.Project(view.ScaledWidth, view.ScaledHeight); project != "" {
					filters = append(filters, project)
				}
			} else if derived {
				filter, err := view.CPUFilter()
				if err != nil {
					return nil, err
				}
				filters = append(filters, filter)
			}
			if plan.ToneMapHDR {
				filters = append(filters, transcode.HDRToneMapFilter())
			}
			if gpuScale {
				filters = append(filters, graph.TranscodeScale(plan.ExpectedWidth, plan.ExpectedHeight))
			} else {
				if session.ViewMode == string(ViewModeDerived2D) && plan.ExpectedWidth > 0 && plan.ExpectedHeight > 0 {
					// A derived 2D view is validated at exactly its planned size
					// (validateHLSStreamGraph). The eye geometry already is that size
					// unless a software fallback capped the plan, which scales both
					// sides by one factor; scale to it exactly.
					filters = append(filters, fmt.Sprintf("scale=%d:%d", plan.ExpectedWidth, plan.ExpectedHeight))
				} else if plan.ExpectedWidth > 0 && plan.ExpectedHeight > 0 {
					filters = append(filters, fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2",
						plan.ExpectedWidth, plan.ExpectedHeight))
				}
				if cpuDecode {
					filters = append(filters, graph.UploadFilters()...)
				} else {
					filters = append(filters, transcode.HardwareFilterSuffix(executor)...)
				}
			}
			if len(filters) > 0 {
				arguments = append(arguments, "-vf", strings.Join(filters, ","))
			}
			videoEncoder, extraEncoderArguments, err := transcode.VideoEncoder(executor, deviceSelector, true,
				service.encodeMode(executor, modeSelector))
			if err != nil {
				return nil, err
			}
			if softwareTranscode {
				extraEncoderArguments = service.softwareEncoderArguments(extraEncoderArguments, encodeThreads)
			}
			arguments = append(arguments, "-c:v", videoEncoder)
			arguments = append(arguments, extraEncoderArguments...)
			arguments = append(arguments, deliveryLevelArguments(plan, executor, gpuFrames)...)
			// Keyframes every 2 s. The expression's t counts from the first output
			// frame even with -copyts, so a start on the 2 s grid keeps the grid
			// of a package from the beginning.
			keyframes := "expr:gte(t,n_forced*2)"
			if vod != nil {
				// Every run keeps scene time from the same origin, without the
				// shift that would differ between a run from 0 and one later.
				arguments = append(arguments, "-copyts", "-start_at_zero", "-avoid_negative_ts", "disabled")
				// No cut after the last listed segment: it holds the tail.
				keyframes = fmt.Sprintf("expr:gte(t,n_forced*2)*lt(n_forced,%d)", len(vod.layout)-vodStart)
			} else if startAt {
				arguments = append(arguments, "-copyts")
			}
			arguments = append(arguments, "-force_key_frames", keyframes)
			arguments = append(arguments, transcode.RateControlArgs(plan.ExpectedBitrate, true)...)
		}
		switch plan.Audio.Action {
		case transcode.ActionCopy:
			arguments = append(arguments, "-c:a", "copy")
			if startAt && copiesVideo(plan) {
				// The seek lands audio before the keyframe, and hls.js takes its
				// time base from the earliest track: drop audio before the start.
				arguments = append(arguments, "-copypriorss:a", "0")
			}
		case transcode.ActionTranscode:
			arguments = append(arguments, audioTranscodeArguments(plan)...)
		case transcode.ActionOmit:
			arguments = append(arguments, "-an")
		}
		arguments = append(arguments, "-f", "hls", "-hls_time", "2", "-hls_playlist_type", "event",
			"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments+temp_file")
		if vod != nil {
			arguments = append(arguments, "-start_number", strconv.Itoa(vodStart))
		}
		if startAt || vod != nil {
			// Without frag_discont the fragments' decode times (tfdt) start at 0 and
			// only an edit list carries the start. hls.js ignores the edit list: it
			// would place video correctly from the playlist but offset every WebVTT
			// cue by the start. With it, tfdt is scene time like the playlist.
			arguments = append(arguments, "-hls_segment_options", "movflags=+frag_discont")
		}
		return append(arguments, "-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "segment-%06d.m4s",
			"media.m3u8"), nil
	}
	watch := ffmpegWatch{hardware: executor != "software" && videoTranscode,
		outputRoot: outputRoot, session: session, remote: remote}
	if len(publishers) > 0 && publishers[0] != nil {
		watch.publisher = publishers[0]
		watch.publisher.resetUnpublished()
		if err := service.extractCaption(ctx, input, outputRoot, session); err != nil {
			return err
		}
	}
	var runErr error
	if vod != nil {
		runErr = service.runVOD(ctx, watch, build)
	} else {
		arguments, err := build(0)
		if err != nil {
			return err
		}
		runErr = service.superviseFFmpeg(ctx, arguments, watch)
		// A worker that exits 0 with a package that fails validation is a
		// failed remote run: while nothing is published, it is retried locally
		// below. (An on-demand run's package is validated as it publishes.)
		if runErr == nil && softwareTranscode && remote != nil &&
			(watch.publisher == nil || !watch.publisher.started) {
			runErr = service.validateHLSPackage(ctx, outputRoot, session, 0)
		}
	}
	if runErr != nil && softwareTranscode && remote != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if watch.publisher != nil && watch.publisher.started {
			return fmt.Errorf("%w: %w", ErrRestartRequired, runErr)
		}
		slog.Warn("remote software playback transcode failed before publication; retrying locally",
			"worker", remote.worker, "session_id", session.ID, "error", runErr)
		if err := clearPlaybackStage(outputRoot); err != nil {
			return err
		}
		return service.invokeFFmpegExecutorWithRemote(ctx, input, outputRoot, session, "software", decodeOnDevice, false, publishers...)
	}
	return runErr
}

// encodeMode is the proven encoder mode of executor's device, "" (the
// encoder's defaults) for software or when nothing was proven.
func (service *DeliveryService) encodeMode(executor, device string) string {
	if executor == "software" || service.config.EncodeMode == nil {
		return ""
	}
	return service.config.EncodeMode(executor, device)
}

// playbackGraph is a live transcode's graph on executor's device, from the
// backend graph table (hwgraph PlaybackTranscode) and this host's build.
func (service *DeliveryService) playbackGraph(executor, device, sourceCodec string, decode decodeSite,
	sourceWidth, sourceHeight int64) hwgraph.Graph {
	build := hwgraph.AnyBuild
	if service.config.GraphBuild != nil {
		build = service.config.GraphBuild()
	}
	operation := hwgraph.PlaybackTranscode
	if decode == decodeOnCPU {
		operation = hwgraph.PlaybackEncode
	}
	return hwgraph.Plan(hwgraph.ForHWAccel(executor), device, operation, build,
		hwgraph.Source{Codec: strings.ToLower(strings.TrimSpace(sourceCodec)), Width: sourceWidth, Height: sourceHeight})
}

func playbackStreamPlan(session storage.PlaybackSession) transcode.Plan {
	var plan transcode.Plan
	if json.Unmarshal([]byte(session.StreamPlanJSON), &plan) == nil && plan.Video.Action != "" {
		return plan
	}
	action := transcode.ActionCopy
	if session.Intent == string(IntentTranscode) {
		action = transcode.ActionTranscode
	}
	return transcode.Plan{Intent: transcode.Intent(session.Intent),
		Video:    transcode.Stream{Action: action, OutputCodec: "h264"},
		Audio:    transcode.Stream{Action: action, OutputCodec: "aac"},
		Subtitle: transcode.Stream{Action: transcode.ActionTranscode, OutputCodec: "webvtt"}}
}

// derived2DView is session's derived 2D conversion at plan's size.
func derived2DView(session storage.PlaybackSession, plan transcode.Plan) (transcode.Derived2DView, error) {
	size := transcode.Derived2DSize{SourceWidth: plan.SourceWidth, SourceHeight: plan.SourceHeight,
		Width: plan.ExpectedWidth, Height: plan.ExpectedHeight}
	if size.SourceWidth < 1 || size.SourceHeight < 1 {
		size.SourceWidth, size.SourceHeight = session.RenditionWidth, session.RenditionHeight
	}
	return transcode.PlanDerived2DView(transcode.Presentation{
		Projection: session.Projection, StereoLayout: session.StereoLayout,
		HorizontalFOV: session.HorizontalFOV, VerticalFOV: session.VerticalFOV, EyeRegion: plan.EyeRegion,
	}, size)
}

func securePlaybackInput(location storage.PlaybackLocation) (string, error) {
	root, err := sourceroot.Resolve(location.SourceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve playback source root: %w", err)
	}
	path, err := sourceroot.Path(root, location.RelativePath)
	if err != nil {
		return "", fmt.Errorf("build playback source path: %w", err)
	}
	candidate, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve playback source: %w", err)
	}
	relative, err := filepath.Rel(root, candidate)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("playback source escaped its configured root")
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("playback source is unavailable")
	}
	return candidate, nil
}

func rewritePlaybackPackage(ctx context.Context, sessionID, root string, bitrate int64) ([]storage.CreatePlaybackResourceParams, error) {
	return rewritePlaybackSnapshot(ctx, sessionID, root, bitrate, make(map[string]namedPlaybackResource), make(map[string]string), nil, 0, 0)
}

type namedPlaybackResource struct {
	id, kind, oldName, newName, contentType string
	sequence                                int
}

func hlsSegmentDuration(line string) (float64, error) {
	value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
	duration, err := strconv.ParseFloat(value, 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return 0, errors.New("generated HLS segment duration is invalid")
	}
	return duration, nil
}

// rewritePlaybackSnapshot publishes the package in root; expected is the
// output's expected average bitrate (expectedBandwidth), zero unknown.
func rewritePlaybackSnapshot(ctx context.Context, sessionID, root string, expected int64,
	names map[string]namedPlaybackResource, checksums map[string]string, iframes *iframeIndex,
	durationMS, startMS int64) ([]storage.CreatePlaybackResourceParams, error) {
	named := func(kind string, sequence int, name string) (namedPlaybackResource, error) {
		if known, ok := names[name]; ok {
			return known, nil
		}
		resource, err := playbackNamedResource(kind, sequence, name)
		if err == nil {
			names[name] = resource
		}
		return resource, err
	}
	playlistPath := filepath.Join(root, "media.m3u8")
	// What the produced segments measure; unmeasurable media keeps the
	// expected rate.
	measured, _ := measureHLSSegments(root)
	file, err := os.Open(playlistPath)
	if err != nil {
		return nil, fmt.Errorf("open generated media manifest: %w", err)
	}
	defer file.Close()
	type namedResource = namedPlaybackResource
	resourcesByName := map[string]namedResource{}
	lines := []string{}
	// Stage names by line, for the I-frame playlist.
	initLines, segmentLines := map[int]string{}, map[int]string{}
	sequence, inits := 0, 0
	totalDuration := 0.0
	// A session that starts later covers 0 to its start with gap segments
	// before its first real one, so the playlist stays on scene time.
	gapsPending := startMS > 0
	scanner := bufio.NewScanner(io.LimitReader(file, 8<<20))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "#EXTM3U" {
			lines = append(lines, line, startTag(startMS))
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") && gapsPending {
			lines = append(lines, gapSegments(sessionID, startMS)...)
			gapsPending = false
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			duration, err := hlsSegmentDuration(line)
			if err != nil {
				return nil, err
			}
			totalDuration += duration
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			match := hlsMapURI.FindStringSubmatch(line)
			if len(match) != 2 {
				return nil, errors.New("generated HLS map is invalid")
			}
			// A playlist can name more than one map (after a
			// discontinuity): each init keeps its own sequence number.
			resource, err := named("init", inits, match[1])
			if err != nil {
				return nil, err
			}
			inits++
			resourcesByName[match[1]] = resource
			initLines[len(lines)] = match[1]
			line = hlsMapURI.ReplaceAllString(line, `URI="/api/v1/playback-sessions/`+sessionID+`/resources/`+resource.id+`"`)
		} else if line != "" && !strings.HasPrefix(line, "#") {
			sequence++
			resource, err := named("segment", sequence, line)
			if err != nil {
				return nil, err
			}
			resourcesByName[line] = resource
			segmentLines[len(lines)] = line
			line = "/api/v1/playback-sessions/" + sessionID + "/resources/" + resource.id
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read generated media manifest: %w", err)
	}
	if sequence == 0 {
		return nil, errors.New("generated media manifest has no segments")
	}
	// Built before the renames below, from the stage names. A failure only
	// omits it: the master never lists a playlist that is not published.
	iframeVariant, iframeErr := buildIFramePlaylist(root, lines, initLines, segmentLines, iframes)
	codecs, width, height := streamAttributes(root, initLines, iframes)
	if err := os.Remove(playlistPath); err != nil {
		return nil, fmt.Errorf("remove internal media manifest: %w", err)
	}
	rate := masterBandwidth(expected, measured, slices.Contains(lines, "#EXT-X-ENDLIST"))
	return finishPlaybackSnapshot(ctx, sessionID, root, rate, named, lines, resourcesByName, iframeVariant, iframeErr,
		codecs, width, height, checksums, totalDuration, durationMS)
}

// finishPlaybackSnapshot renames a snapshot's init and segments to their
// opaque names and writes its media playlist (lines), I-frame playlist,
// captions, chapters and master. codecs, width and height are the stream
// line's (from streamAttributes); the I-frame line is written only if it fits.
func finishPlaybackSnapshot(ctx context.Context, sessionID, root string, rate bandwidth,
	named func(string, int, string) (namedPlaybackResource, error), lines []string,
	resourcesByName map[string]namedPlaybackResource, iframeVariant iframeVariant, iframeErr error,
	codecs string, width, height int,
	checksums map[string]string, totalDuration float64, durationMS int64) ([]storage.CreatePlaybackResourceParams, error) {
	type namedResource = namedPlaybackResource
	if iframeErr == nil && !iframeFits(iframeVariant, codecs, width, height) {
		iframeErr = errors.New("stream variant lacks the I-frame variant's codecs")
	}
	for oldName, resource := range resourcesByName {
		if filepath.Base(oldName) != oldName {
			return nil, errors.New("generated media manifest contains an unsafe resource path")
		}
		if err := os.Rename(filepath.Join(root, oldName), filepath.Join(root, resource.newName)); err != nil {
			return nil, fmt.Errorf("rename opaque playback resource: %w", err)
		}
	}
	media, err := named("media", 0, "media.m3u8")
	if err != nil {
		return nil, err
	}
	mediaBody := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, media.newName), []byte(mediaBody), 0o640); err != nil {
		return nil, fmt.Errorf("write opaque media manifest: %w", err)
	}
	master, err := named("master", 0, "master.m3u8")
	if err != nil {
		return nil, err
	}
	all := []namedResource{master, media}
	iframeLine := ""
	if iframeErr == nil {
		iframe, err := named("iframe_manifest", 0, "iframes.m3u8")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(root, iframe.newName), []byte(iframeVariant.body), 0o640); err != nil {
			return nil, fmt.Errorf("write opaque I-frame manifest: %w", err)
		}
		iframeLine = iframeStreamInf(iframeVariant, "/api/v1/playback-sessions/"+sessionID+"/resources/"+iframe.id)
		all = append(all, iframe)
	}
	captioned := false
	masterPrefix := "#EXTM3U\n#EXT-X-VERSION:7\n"
	// Listed only when staged, valid and published with this master.
	if stagedChapters(root) {
		chapters, err := named("chapters", 0, chaptersStageName)
		if err != nil {
			return nil, err
		}
		if os.Rename(filepath.Join(root, chaptersStageName), filepath.Join(root, chapters.newName)) == nil {
			masterPrefix += chaptersSessionData("/api/v1/playback-sessions/" + sessionID + "/resources/" + chapters.id)
			all = append(all, chapters)
		}
	}
	captionPath := filepath.Join(root, "captions.vtt")
	// A full caption track must not inherit the first video snapshot's duration.
	if duration := float64(durationMS) / 1000; duration > totalDuration {
		totalDuration = duration
	}
	if captionInfo, captionErr := os.Stat(captionPath); captionErr == nil && captionInfo.Mode().IsRegular() &&
		captionInfo.Size() > 0 && captionInfo.Size() <= 16<<20 {
		captionBytes, err := os.ReadFile(captionPath)
		if err != nil || !strings.HasPrefix(string(captionBytes), "WEBVTT") ||
			strings.Contains(strings.ToLower(string(captionBytes)), "url(") {
			return nil, errors.New("generated caption resource is invalid")
		}
		caption, err := named("caption", 1, "captions.vtt")
		if err != nil {
			return nil, err
		}
		if err := os.Rename(captionPath, filepath.Join(root, caption.newName)); err != nil {
			return nil, fmt.Errorf("rename opaque caption resource: %w", err)
		}
		captionManifest, err := named("caption_manifest", 0, "captions.m3u8")
		if err != nil {
			return nil, err
		}
		if totalDuration <= 0 {
			totalDuration = 1
		}
		captionManifestBody := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n"+
			"#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:%.3f,\n/api/v1/playback-sessions/%s/resources/%s\n#EXT-X-ENDLIST\n",
			int64(totalDuration)+1, totalDuration, sessionID, caption.id)
		if err := os.WriteFile(filepath.Join(root, captionManifest.newName), []byte(captionManifestBody), 0o640); err != nil {
			return nil, fmt.Errorf("write opaque caption manifest: %w", err)
		}
		masterPrefix += "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"Captions\",DEFAULT=YES,AUTOSELECT=YES," +
			"URI=\"/api/v1/playback-sessions/" + sessionID + "/resources/" + captionManifest.id + "\"\n"
		all = append(all, captionManifest, caption)
		captioned = true
	}
	masterBody := masterPrefix + streamInf(rate.peak, rate.average, codecs, width, height, captioned) +
		"/api/v1/playback-sessions/" + sessionID + "/resources/" + media.id + "\n" + iframeLine
	if err := os.WriteFile(filepath.Join(root, master.newName), []byte(masterBody), 0o640); err != nil {
		return nil, fmt.Errorf("write opaque master manifest: %w", err)
	}
	for _, resource := range resourcesByName {
		all = append(all, resource)
	}
	sort.Slice(all, func(left, right int) bool {
		if all[left].kind != all[right].kind {
			return all[left].kind < all[right].kind
		}
		return all[left].sequence < all[right].sequence
	})
	result := make([]storage.CreatePlaybackResourceParams, 0, len(all))
	for _, resource := range all {
		resourcePath := filepath.Join(root, resource.newName)
		info, err := os.Stat(resourcePath)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return nil, errors.New("generated playback resource is invalid")
		}
		immutable := resource.kind == "init" || resource.kind == "segment" || resource.kind == "caption"
		checksum := ""
		if immutable {
			checksum = checksums[resource.oldName]
		}
		if checksum == "" {
			checksum, err = fileSHA256(ctx, resourcePath)
			if err != nil {
				return nil, err
			}
			if immutable {
				checksums[resource.oldName] = checksum
			}
		}
		result = append(result, storage.CreatePlaybackResourceParams{ID: resource.id, Kind: resource.kind,
			SequenceNumber: resource.sequence, StorageKey: resource.newName, ContentType: resource.contentType,
			SizeBytes: info.Size(), ChecksumSHA256: checksum})
	}
	return result, nil
}

func playbackNamedResource(kind string, sequence int, oldName string) (struct {
	id, kind, oldName, newName, contentType string
	sequence                                int
}, error) {
	id, err := opaquePlaybackID()
	if err != nil {
		return struct {
			id, kind, oldName, newName, contentType string
			sequence                                int
		}{}, err
	}
	extension, contentType := ".m4s", "video/iso.segment"
	if kind == "init" {
		extension = ".mp4"
		contentType = "video/mp4"
	} else if kind == "master" || kind == "media" || kind == "caption_manifest" || kind == "iframe_manifest" {
		extension = ".m3u8"
		contentType = "application/vnd.apple.mpegurl"
	} else if kind == "caption" {
		extension = ".vtt"
		contentType = "text/vtt; charset=utf-8"
	} else if kind == "chapters" {
		extension = ".json"
		contentType = "application/json"
	}
	return struct {
		id, kind, oldName, newName, contentType string
		sequence                                int
	}{id: id, kind: kind, oldName: oldName, newName: id + extension, contentType: contentType,
		sequence: sequence}, nil
}

func opaquePlaybackID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("create opaque playback identifier: %w", err)
	}
	return hex.EncodeToString(value), nil
}

func fileSHA256(ctx context.Context, name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", fmt.Errorf("open playback resource for checksum: %w", err)
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, &contextReader{ctx: ctx, reader: file}); err != nil {
		return "", fmt.Errorf("checksum playback resource: %w", err)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func publishPlaybackPackage(ctx context.Context, persistentRoot, sessionID, stageRoot string) (string, error) {
	playbackRoot := filepath.Join(persistentRoot, "playback")
	if err := os.MkdirAll(playbackRoot, 0o750); err != nil {
		return "", fmt.Errorf("create playback storage root: %w", err)
	}
	partial, err := os.MkdirTemp(playbackRoot, sessionID+".partial-")
	if err != nil {
		return "", fmt.Errorf("create playback publication directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(partial)
		}
	}()
	entries, err := os.ReadDir(stageRoot)
	if err != nil {
		return "", fmt.Errorf("list staged playback resources: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return "", errors.New("nested playback staging directories are unsupported")
		}
		source, err := os.Open(filepath.Join(stageRoot, entry.Name()))
		if err != nil {
			return "", fmt.Errorf("open staged playback resource: %w", err)
		}
		destination, err := os.OpenFile(filepath.Join(partial, entry.Name()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if err != nil {
			_ = source.Close()
			return "", fmt.Errorf("create published playback resource: %w", err)
		}
		_, copyErr := io.Copy(destination, &contextReader{ctx: ctx, reader: source})
		syncErr := destination.Sync()
		closeErr := destination.Close()
		_ = source.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil {
			return "", errors.New("publish playback resource bytes")
		}
	}
	destination := filepath.Join(playbackRoot, sessionID)
	if err := os.RemoveAll(destination); err != nil {
		return "", fmt.Errorf("replace interrupted playback package: %w", err)
	}
	if err := os.Rename(partial, destination); err != nil {
		return "", fmt.Errorf("activate playback package: %w", err)
	}
	cleanup = false
	return destination, nil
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

// audioTranscodeArguments encode a plan's converted audio as AAC. An offset
// session's plan (see offset_audio.go) gives an explicit bitrate and
// layout: a height layout folds into its bed with a verified matrix, any
// other is converted with aformat.
func audioTranscodeArguments(plan transcode.Plan) []string {
	// One -b:a path (deliveryAudioArguments: the conversion's AAC
	// bitrate), then the layout chain.
	arguments := append([]string{"-c:a", "aac"}, deliveryAudioArguments(plan)...)
	if filter := heightFoldFilter(plan.AudioSourceLayout); filter != "" {
		arguments = append(arguments, "-af", filter)
	} else if plan.AudioChannelLayout != "" {
		arguments = append(arguments, "-af", "aformat=channel_layouts="+plan.AudioChannelLayout)
	}
	return arguments
}
