package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/assetstore"
	"github.com/Velvet-Project/velvet-server/internal/assisted"
	"github.com/Velvet-Project/velvet-server/internal/buildinfo"
	"github.com/Velvet-Project/velvet-server/internal/catalogread"
	"github.com/Velvet-Project/velvet-server/internal/config"
	"github.com/Velvet-Project/velvet-server/internal/dedupe"
	"github.com/Velvet-Project/velvet-server/internal/demo"
	"github.com/Velvet-Project/velvet-server/internal/devicecredential"
	"github.com/Velvet-Project/velvet-server/internal/extensionbroker"
	"github.com/Velvet-Project/velvet-server/internal/extensionevidence"
	"github.com/Velvet-Project/velvet-server/internal/extensionjobs"
	"github.com/Velvet-Project/velvet-server/internal/extensionrelationships"
	"github.com/Velvet-Project/velvet-server/internal/extensions"
	"github.com/Velvet-Project/velvet-server/internal/extensionvector"
	"github.com/Velvet-Project/velvet-server/internal/faceinference"
	"github.com/Velvet-Project/velvet-server/internal/filelifecycle"
	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/httpapi"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/inspector"
	"github.com/Velvet-Project/velvet-server/internal/jobs"
	"github.com/Velvet-Project/velvet-server/internal/localmetadata"
	"github.com/Velvet-Project/velvet-server/internal/mediaruntime"
	"github.com/Velvet-Project/velvet-server/internal/metadata"
	"github.com/Velvet-Project/velvet-server/internal/offlineauthorization"
	"github.com/Velvet-Project/velvet-server/internal/playback"
	"github.com/Velvet-Project/velvet-server/internal/pluginsetup"
	"github.com/Velvet-Project/velvet-server/internal/pluginsign"
	"github.com/Velvet-Project/velvet-server/internal/pluginsources"
	"github.com/Velvet-Project/velvet-server/internal/problemreports"
	"github.com/Velvet-Project/velvet-server/internal/processing"
	"github.com/Velvet-Project/velvet-server/internal/recommendations"
	"github.com/Velvet-Project/velvet-server/internal/releases"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscode"
	"github.com/Velvet-Project/velvet-server/internal/scanner"
	"github.com/Velvet-Project/velvet-server/internal/stashimport"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/subtitles"
	"github.com/Velvet-Project/velvet-server/internal/userdata"
)

type Application struct {
	database        *storage.Database
	handler         *httpapi.Handler
	extensions      *extensions.Registry
	extensionBroker *extensionbroker.Service
	// featuredRefresh queues a library's featured categories (the job service's).
	featuredRefresh func(context.Context, string) (bool, error)
	// lifetimes holds every started component; Close stops them in reverse.
	lifetimes *lifetimes
	// managedAssets stores generated files; retention removes a deleted clip
	// thumbnail's file there.
	managedAssets *assetstore.Store
}

func New(ctx context.Context, configuration config.Config, info buildinfo.Info) (*Application, error) {
	return NewWithOptions(ctx, configuration, info, Options{})
}

type Options struct {
	IdentityResolver            httpapi.IdentityResolver
	ExtensionCredentialBindings []extensionbroker.EnvironmentCredentialBinding
}

func NewWithOptions(ctx context.Context, configuration config.Config, info buildinfo.Info,
	options Options) (*Application, error) {
	return newApplication(ctx, configuration, info, options, &lifetimes{})
}

// newApplication is the startup module. Every long-lived component is started
// through life, which registers its stop in the same step; a failed startup
// stops every started component in reverse, and Close does the same later.
func newApplication(ctx context.Context, configuration config.Config, info buildinfo.Info,
	options Options, life *lifetimes) (*Application, error) {
	application, err := startApplication(ctx, configuration, info, options, life)
	if err != nil {
		if unwindErr := life.stop(); unwindErr != nil {
			return nil, errors.Join(err, fmt.Errorf("unwind failed startup: %w", unwindErr))
		}
		return nil, err
	}
	return application, nil
}

func startApplication(ctx context.Context, configuration config.Config, info buildinfo.Info,
	options Options, life *lifetimes) (*Application, error) {
	selfPorts, err := listenPorts(configuration.HTTPAddress)
	if err != nil {
		return nil, err
	}
	deployment, err := resolveDeploymentInfo(ctx, configuration)
	if err != nil {
		return nil, err
	}
	// The registry itself holds nothing open; its delivery loop is started
	// and owned near the end of startup.
	var extensionRegistry *extensions.Registry
	if configuration.ExtensionRoot != "" {
		extensionRegistry, err = extensions.NewRegistry(configuration.ExtensionRoot)
		if err != nil {
			return nil, fmt.Errorf("initialize extension registry: %w", err)
		}
	}
	// The user-data catalog forwards Home Rails and account collections to the
	// plugin through the registry. It exists before storage opens because the
	// legacy handoff may export during migration.
	var userDataBackend userDataProvider
	var userDataCatalog *userdata.Catalog
	// The legacy handoff has its own catalog: a restore's pending clear
	// generation advance does not gate it, and is held while the handoff has
	// rows, so it imports against the generations as they were.
	var userDataHandoffBackend userDataProvider
	var userDataHandoffCatalog *userdata.Catalog
	if extensionRegistry != nil {
		userDataCatalog = userdata.New(extensionRegistry.UserDataHost())
		userDataBackend = userDataCatalog
		userDataHandoffCatalog = userdata.New(extensionRegistry.UserDataHandoffHost())
		userDataHandoffBackend = handoffImporter{Catalog: userDataHandoffCatalog, Registry: extensionRegistry}
		extensionRegistry.SetUserDataSettlementHold(func(context.Context) bool { return true })
	}
	database, err := start(life, "storage", func() (*storage.Database, error) {
		database, err := storage.Open(ctx, storage.Config{
			DSN: configuration.DatabaseDSN,
			UserDataExporter: func(ctx context.Context, handoff storage.UserDataHandoff) error {
				return exportUserData(ctx, userDataHandoffBackend, configuration, handoff)
			},
		})
		if err != nil {
			return nil, fmt.Errorf("initialize storage: %w", err)
		}
		return database, nil
	}, (*storage.Database).Close)
	if err != nil {
		return nil, err
	}
	userData, err := start(life, "user data handoff", func() (*userDataHandoff, error) {
		userData := newUserDataHandoff(database, userDataBackend)
		userData.importer = userDataHandoffBackend
		if extensionRegistry != nil {
			extensionRegistry.SetUserDataReadyHook(func() { userData.Signal() })
			// A restore's advance waits until the legacy rows are handed off.
			extensionRegistry.SetUserDataSettlementHold(func(ctx context.Context) bool {
				pending, err := database.LegacyUserDataPending(ctx)
				return err != nil || pending
			})
			// A restore refused while the handoff is pending says whether
			// the handoff has stopped and needs the administrator.
			extensionRegistry.SetUserDataHandoffStopped(userData.Stopped)
		}
		if err := userData.start(ctx); err != nil {
			return nil, fmt.Errorf("reconcile legacy user data: %w", err)
		}
		return userData, nil
	}, func(userData *userDataHandoff) error {
		userData.Close()
		return nil
	})
	if err != nil {
		return nil, err
	}
	serverDigest := sha256.Sum256([]byte("velvet-server"))
	if _, err := database.RecordAuthorizationAuditEvent(ctx, storage.RecordAuthorizationAuditEventParams{
		ActorKind: "system", ActorSubjectDigest: hex.EncodeToString(serverDigest[:]),
		ActorRole: "system", Action: "startup.migrations_checked", Outcome: "completed", RequestID: "startup",
	}); err != nil {
		return nil, fmt.Errorf("record migration audit: %w", err)
	}
	metadataVault, err := metadata.NewCredentialVault(database, configuration.MetadataCredentialKey)
	if err != nil {
		return nil, fmt.Errorf("initialize metadata credential vault: %w", err)
	}
	if len(configuration.MetadataCredentialKey) == 32 {
		upgraded, upgradeErr := database.UpgradeMetadataProviderCredentials(ctx, metadataVault.ReencryptLegacyCredential)
		if upgradeErr != nil {
			return nil, fmt.Errorf("upgrade metadata provider credentials: %w", upgradeErr)
		}
		slog.Info("upgraded metadata provider credentials", "count", upgraded)
	}
	credentialBindings := append([]extensionbroker.EnvironmentCredentialBinding(nil), configuration.ExtensionCredentialBindings...)
	credentialBindings = append(credentialBindings, options.ExtensionCredentialBindings...)
	credentialStore, err := extensionbroker.NewEnvironmentCredentialStore(credentialBindings)
	if err != nil {
		return nil, fmt.Errorf("initialize extension credential store: %w", err)
	}
	extensionBroker, err := start(life, "extension HTTP broker", func() (*extensionbroker.Service, error) {
		broker, err := extensionbroker.New(extensionbroker.Config{Credentials: credentialStore, Audit: database,
			MaxConcurrentRequests: 8, SelfPorts: selfPorts})
		if err != nil {
			return nil, fmt.Errorf("initialize extension broker: %w", err)
		}
		return broker, nil
	}, func(broker *extensionbroker.Service) error {
		broker.CloseIdleConnections()
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := database.FailInterruptedScans(ctx); err != nil {
		return nil, fmt.Errorf("recover interrupted scans: %w", err)
	}
	if err := database.ResetInterruptedInspections(ctx); err != nil {
		return nil, fmt.Errorf("recover interrupted media inspections: %w", err)
	}
	if err := absolutizeSourceLocators(ctx, database, configuration.LegacySourceBase, slog.Default()); err != nil {
		return nil, err
	}
	if err := database.RecoverInterruptedInstallationOperations(ctx); err != nil {
		return nil, fmt.Errorf("recover interrupted backup operations: %w", err)
	}
	var oidcVerifier httpapi.OIDCAccessTokenVerifier
	if configuration.OIDCIssuer != "" {
		additional := make([]httpapi.OIDCProviderConfig, 0, len(configuration.OIDCAdditionalClients))
		for _, client := range configuration.OIDCAdditionalClients {
			additional = append(additional, httpapi.OIDCProviderConfig{Issuer: client.Issuer, ClientID: client.ClientID})
		}
		oidcVerifier, err = httpapi.NewOIDCAccessTokenVerifier(ctx, configuration.OIDCIssuer, configuration.OIDCClientID, additional...)
		if err != nil {
			return nil, fmt.Errorf("initialize OIDC verification: %w", err)
		}
	}

	managedAssets, err := assetstore.New(ctx, configuration.GeneratedAssetRoot, configuration.AssetStorage)
	if err != nil {
		return nil, fmt.Errorf("initialize managed asset storage: %w", err)
	}
	inspectionService, err := start(life, "media inspector", func() (*inspector.Service, error) {
		return inspector.New(database, inspector.Config{
			AssetStore: managedAssets, RuntimeRoot: configuration.RuntimeRoot,
			Path: configuration.FFprobePath, Concurrency: configuration.FFprobeConcurrency,
			Timeout: configuration.FFprobeTimeout,
		}), nil
	}, (*inspector.Service).Close)
	if err != nil {
		return nil, err
	}
	scanService, err := start(life, "scanner", func() (*scanner.Service, error) {
		scanService := scanner.NewWithOptions(database, scanner.Options{CompatibilityMD5: configuration.MediaMD5Enabled,
			PathMappings: configuration.WebhookPathMappings})
		scanService.SetInspectionNotifier(inspectionService)
		return scanService, nil
	}, (*scanner.Service).Close)
	if err != nil {
		return nil, err
	}
	if extensionRegistry != nil {
		extensionRegistry.SetHTTPBroker(extensionBroker)
	}
	pluginFetcher, err := start(life, "plugin fetcher", func() (*pluginsources.HTTPSFetcher, error) {
		return pluginsources.NewHTTPSFetcher(configuration.PluginSources), nil
	}, func(fetcher *pluginsources.HTTPSFetcher) error {
		fetcher.Close()
		return nil
	})
	if err != nil {
		return nil, err
	}
	var pluginInstaller pluginsources.Installer
	if extensionRegistry != nil {
		pluginInstaller = extensionRegistry
	}
	pluginSignatures, err := pluginsign.NewPublicGood(pluginsign.OfficialIdentities)
	if err != nil {
		return nil, fmt.Errorf("plugin signature verifier: %w", err)
	}
	pluginCatalog := pluginsources.NewCatalog(pluginsources.CatalogConfig{
		Policy: configuration.PluginSources, ServerVersion: info.Version,
		Sources: database, Fetcher: pluginFetcher, Installer: pluginInstaller, Signatures: pluginSignatures,
	})
	metadataConfig := metadata.Config{Secrets: metadataVault,
		AssetStore: managedAssets,
		ImageRoot:  configuration.MetadataImageRoot, RuntimeRoot: configuration.RuntimeRoot,
		ImageImportsEnabled: configuration.MetadataImageImports}
	if configuration.RedisURL != "" {
		cache, err := metadata.OpenRedisCache(configuration.RedisURL)
		if err != nil {
			return nil, fmt.Errorf("connect metadata cache: %w", err)
		}
		metadataConfig.ResponseCache = cache
	}
	if extensionRegistry != nil {
		metadataConfig.Plugins = extensionRegistry
	}
	metadataService := metadata.New(database, metadataConfig)
	if err := life.run("provider image pulls", func() { metadataService.StartImagePulls(configuration.ImagePullWorkers) },
		metadataService.StopImagePulls); err != nil {
		return nil, err
	}
	metadataSetupService := metadata.NewProviderSetupService(database, metadataVault, nil)
	if extensionRegistry != nil {
		metadataSetupService.SetPlugins(extensionRegistry)
	}
	dedupeService := dedupe.NewService(database)
	assistedService := assisted.NewStorageService(database)
	// One stall breaker for the process: a wedged GPU stalls background
	// decodes and playback transcodes alike, and each obeys the other's trip.
	hardwareStall := hardwarestall.New(0)
	if err := hardwareStall.RestoreDeviceOutages(ctx, database); err != nil {
		return nil, err
	}
	// The GPU quarantine list: a stall one file explains keeps
	// that file off every GPU, persisted so it survives restarts. A list
	// that cannot be read fails closed: the server starts, every
	// file decodes in software, and the load is retried in the background
	// until it succeeds (Start logs each failure).
	gpuQuarantine := hardwarestall.NewQuarantine(database)
	_ = gpuQuarantine.Start(ctx)
	hardwareStall.SetQuarantine(gpuQuarantine)
	// Registered before the job service, generated assets and playback, the
	// producers of stalls, so it stops after them and before storage closes:
	// it waits for the breaker's device checks, then
	// drains the list's writer.
	if err := life.run("GPU quarantine writes", func() {}, func() error { hardwareStall.Shutdown(); return nil }); err != nil {
		return nil, err
	}
	jobService, err := start(life, "job service", func() (*jobs.Service, error) {
		jobService, err := jobs.New(database)
		if err != nil {
			return nil, fmt.Errorf("initialize job service: %w", err)
		}
		return jobService, nil
	}, (*jobs.Service).Close)
	if err != nil {
		return nil, err
	}
	control := processing.New(database)
	scanService.SetProcessingController(control)
	jobService.SetProcessingController(control)
	jobService.SetFingerprintWorkers(configuration.FingerprintWorkers, configuration.SoftwareFingerprintWorkers)
	jobService.SetGeneratedAssetWorkers(configuration.GeneratedAssetWorkers)
	jobService.SetSpriteWorkers(configuration.SpriteWorkers)
	jobService.SetStereoPreviews(jobs.StereoPreviewSettings{EyeSize: int64(configuration.StereoPreviewEyeSize),
		CropDegrees: int64(configuration.StereoPreviewCropDegrees), Backlog: configuration.StereoPreviewBacklog})
	jobService.SetStereoPreviewWorkers(configuration.StereoPreviewWorkers)
	jobService.SetSeekVideoWorkers(configuration.SeekVideoWorkers)
	// Media responses mark playback, so the pHash backfill backs off while
	// anyone streams.
	streaming := playback.NewStreamingMonitor(playback.DefaultStreamingWindow)
	jobService.SetPHashBackfill(configuration.PHashBackfillWorkers, configuration.PHashBackfillStreamingWorkers,
		streaming.Streaming)
	database.SetPHashBackfillDiscoveryInterval(configuration.PHashBackfillDiscoveryInterval)
	if configuration.VRTagNames != nil {
		database.SetVRTagNames(configuration.VRTagNames)
	}
	jobService.SetMetadataWorkers(configuration.MetadataWorkers)
	jobService.SetPeopleMetadataWorkers(configuration.PeopleMetadataWorkers)
	inspectionService.SetInspectedNotifier(jobService.InspectionStored)
	// Older inspections lack the nominal frame rate; a low-priority pass probes
	// them again for it.
	jobService.SetNominalFrameRateProber(inspectionService)
	jobService.SetPathScanRunner(scanService)
	jobService.SetScanActivity(scanService.Hashing)
	jobService.SetBackgroundAdmission(jobs.ResourceAdmission(
		float64(configuration.BackgroundStallPercent), float64(configuration.BackgroundMemoryPercent), jobService.SetResourceReadings), 2*time.Second)
	jobService.SetMetadataProviderRunner(metadataService)
	// A scene's image pull that completes or is removed may release its
	// frame-cover gate.
	metadataService.SetScenePullDone(jobService.WakeSceneCover)
	// graphBuild is what this host's FFmpeg offers, for playback's graphs.
	var graphBuild func() hwgraph.Build
	// encodeMode is each device's proven hardware encoder mode, for
	// playback's encodes (hwgraph.EncodeModes).
	var encodeMode func(executor, device string) string
	// cpuDecodeReady reports each device's proven CPU-decode GPU-encode
	// graph, for playback's fallback.
	var cpuDecodeReady func(executor, selector string) bool
	// setAssetRemote gives generated assets the remote workers, once their
	// pool exists.
	var setAssetRemote func(generatedassets.RemoteGenerator)
	if configuration.FFmpegPath != "" && configuration.GeneratedAssetRoot != "" && configuration.GeneratedAssetTimeout > 0 {
		generatedAssetService := generatedassets.New(database, generatedassets.Config{FFmpegPath: configuration.FFmpegPath,
			BackgroundBudget: generatedassets.NewBackgroundBudget(control.BackgroundCPUPercent),
			AssetStore:       managedAssets,
			FFprobePath:      configuration.FFprobePath, PersistentRoot: configuration.GeneratedAssetRoot,
			RuntimeRoot: configuration.RuntimeRoot, Timeout: configuration.GeneratedAssetTimeout,
			FingerprintTimeout:         configuration.GeneratedFingerprintTimeout,
			SeekTimeout:                configuration.GeneratedSeekTimeout,
			TranscodeTimeout:           configuration.GeneratedTranscodeTimeout,
			HardwareDecodeStallTimeout: configuration.HardwareDecodeStallTimeout,
			FingerprintSlowSeekBudget:  configuration.FingerprintSlowSeekBudget,
			FingerprintNormalPriority:  configuration.FingerprintNormalPriority,
			HardwareStall:              hardwareStall,
			HardwareDevices:            configuration.HardwareDevices,
			BackgroundDevice:           configuration.BackgroundHardwareDevice})
		jobService.SetGeneratedAssetRunner(generatedAssetService)
		// Prove every graph on every device once, in the background, so the
		// first job and the first playback find their probe results.
		probeCtx, cancelProbes := context.WithCancel(context.Background())
		if err := life.run("hardware graph probes", func() { generatedAssetService.WarmGraphProbes(probeCtx) },
			func() error { cancelProbes(); return generatedAssetService.CloseGraphProbes() }); err != nil {
			cancelProbes()
			return nil, err
		}
		graphBuild = generatedAssetService.GraphBuild
		encodeMode = generatedAssetService.PlaybackEncodeMode
		cpuDecodeReady = generatedAssetService.CPUDecodePlaybackReady
		setAssetRemote = generatedAssetService.SetRemote
	}
	// Which FFmpeg is in use: the packaged one or one the operator supplied. Identified
	// once (it hashes both binaries), logged once at start, and reported on the admin media-devices
	// page. An operator-supplied FFmpeg is accepted; the log says so.
	// Identification is bounded and runs in the background; the device page reports "identifying"
	// until it finishes and never waits on it.
	pinned := buildinfo.PinnedMediaBinaries(goruntime.GOARCH)
	mediaRuntime := mediaruntime.NewIdentifier(configuration.FFmpegPath, configuration.FFprobePath,
		mediaruntime.Pinned{FFmpegSHA256: pinned.FFmpegSHA256, FFprobeSHA256: pinned.FFprobeSHA256,
			ParityVerified: pinned.ParityVerified})
	if configuration.FFmpegPath != "" {
		go func() { slog.Info(mediaRuntime.Run(context.Background()).Summary()) }()
	}
	var remotePool *remotetranscode.Pool
	var remoteRunner playback.RemoteRunner
	var playbackCapabilities playback.CapabilitySource = jobService
	if configuration.RemoteTranscode.Enabled() {
		sourceRegistry := remotetranscode.NewSourceRegistry()
		workerKeys := make(map[string][]byte, len(configuration.RemoteTranscode.Workers))
		for _, worker := range configuration.RemoteTranscode.Workers {
			workerKeys[worker.Name] = worker.Key
		}
		sourceAuth := remotetranscode.NewAuthenticator(workerKeys)
		if _, err = start(life, "remote transcode source server", func() (*remotetranscode.SourceServer, error) {
			return remotetranscode.StartSourceServer(
				configuration.RemoteTranscode.SourceAddr,
				configuration.RemoteTranscode.SourceTLSCertFile,
				configuration.RemoteTranscode.SourceTLSKeyFile,
				sourceRegistry,
				sourceAuth,
			)
		}, (*remotetranscode.SourceServer).Close); err != nil {
			return nil, fmt.Errorf("initialize remote transcode source server: %w", err)
		}
		remotePool, err = start(life, "remote transcode pool", func() (*remotetranscode.Pool, error) {
			pool, err := remotetranscode.NewPool(configuration.RemoteTranscode, sourceRegistry,
				mediaRuntime.Current, graphBuild)
			if err != nil {
				return nil, fmt.Errorf("initialize remote transcode pool: %w", err)
			}
			pool.StartPolling(context.Background())
			return pool, nil
		}, (*remotetranscode.Pool).Close)
		if err != nil {
			return nil, err
		}
		remoteRunner = remotePool
		if setAssetRemote != nil {
			// Thumbnails, hover previews and scrubbers try the workers first.
			setAssetRemote(remotePool)
		}
		playbackCapabilities = remotePlaybackCapabilities{local: jobService, pool: remotePool}
		localEncodeMode := encodeMode
		encodeMode = func(executor, device string) string {
			if mode, remote := remotePool.EncodeMode(executor, device); remote {
				return mode
			}
			if localEncodeMode != nil {
				return localEncodeMode(executor, device)
			}
			return ""
		}
		localCPUDecodeReady := cpuDecodeReady
		cpuDecodeReady = func(executor, selector string) bool {
			if ready, remote := remotePool.CPUDecodeReady(executor, selector); remote {
				return ready
			}
			if localCPUDecodeReady != nil {
				return localCPUDecodeReady(executor, selector)
			}
			return false
		}
	}
	playbackPlanner := playback.New(database, playbackCapabilities)
	playbackStartup := playback.NewStartupTracker()
	playbackPlanner.SetStartupTracker(playbackStartup)
	if configuration.FFprobePath != "" {
		playbackPlanner.SetDolbyVisionProbe(database, playback.FFprobeDolbyVision(configuration.FFprobePath))
	}
	playbackPlanner.SetHardwareStallBreaker(hardwareStall)
	playbackPlanner.SetCPUDecodeReady(cpuDecodeReady)
	// Segment requests tell the delivery watchdog which viewers wait at the
	// live edge, so a paused viewer never counts as a stall.
	playbackDemand := playback.NewDemandTracker()
	var playbackDelivery *playback.DeliveryService
	if configuration.FFmpegPath != "" && configuration.GeneratedAssetRoot != "" {
		playbackDelivery, err = start(life, "playback delivery", func() (*playback.DeliveryService, error) {
			delivery, err := playback.NewDeliveryService(database, playback.DeliveryConfig{
				FFmpegPath: configuration.FFmpegPath, FFprobePath: configuration.FFprobePath, PersistentRoot: configuration.GeneratedAssetRoot,
				RuntimeRoot: configuration.PlaybackRuntimeRoot, CapabilityResults: jobService, Startup: playbackStartup,
				HardwareStall:       hardwareStall,
				GraphBuild:          graphBuild,
				EncodeMode:          encodeMode,
				CPUDecodeReady:      cpuDecodeReady,
				Remote:              remoteRunner,
				FirstOutputDeadline: configuration.PlaybackFirstOutputDeadline,
				StallWindow:         configuration.PlaybackStallWindow,
				Demand:              playbackDemand,
				SoftwareVRMaxWidth:  configuration.PlaybackSoftwareVRMaxWidth,
				SoftwarePreset:      configuration.PlaybackSoftwarePreset,
				SoftwareThreads:     configuration.PlaybackSoftwareThreads,
				Streaming:           streaming,
				VOD:                 configuration.PlaybackVOD,
			})
			if err != nil {
				return nil, fmt.Errorf("initialize playback delivery: %w", err)
			}
			return delivery, nil
		}, (*playback.DeliveryService).Close)
		if err != nil {
			return nil, err
		}
		playbackPlanner.SetDelivery(playbackDelivery)
		playbackPlanner.SetVOD(configuration.PlaybackVOD)
	}
	identityResolver := options.IdentityResolver
	if identityResolver == nil {
		identityResolver = httpapi.NewBearerIdentityResolver(oidcVerifier,
			configuration.BootstrapDeviceToken, configuration.BootstrapDeviceScopes...)
		identityResolver.(*httpapi.BearerIdentityResolver).AddDeviceToken(httpapi.ProtocolServiceSubject,
			configuration.ProtocolServiceToken, "catalog:read", "media:download")
		identityResolver.(*httpapi.BearerIdentityResolver).AddDeviceToken("automation-service",
			configuration.AutomationDeviceToken, "scan:trigger")
	}
	var deviceCredentials *devicecredential.Service
	var logoutTokens httpapi.OIDCLogoutTokenVerifier
	if len(configuration.DeviceCredentialKey) != 0 {
		revalidation := time.Duration(configuration.DeviceOwnerRevalidationDays) * 24 * time.Hour
		deviceCredentials, err = devicecredential.New(database, configuration.DeviceCredentialKey, deployment.Mode, revalidation)
		if err != nil {
			return nil, fmt.Errorf("initialize device credentials: %w", err)
		}
		if configuration.OIDCIssuer != "" {
			// Back-channel logout tokens are addressed to the Web client.
			audience := configuration.OIDCLogoutClientID
			if audience == "" {
				audience = configuration.OIDCClientID
			}
			logoutTokens, err = httpapi.NewOIDCLogoutTokenVerifier(ctx, configuration.OIDCIssuer, audience)
			if err != nil {
				return nil, fmt.Errorf("initialize OIDC logout verification: %w", err)
			}
		}
	}
	fileLifecycleService, err := filelifecycle.New(database, filelifecycle.Config{WritableRoots: configuration.WritableMediaRoots})
	if err != nil {
		return nil, fmt.Errorf("initialize physical file lifecycle: %w", err)
	}
	if extensionRegistry != nil {
		var brokers extensionCapabilityBrokers
		hostDatabase := extensions.DatabaseCapabilities{Driver: configuration.DatabaseDriver}
		if configuration.FaceInferenceModelRoot != "" {
			brokers.faceModels, err = faceinference.NewModelDataEraser(configuration.FaceInferenceModelRoot)
			if err != nil {
				return nil, fmt.Errorf("initialize face model lifecycle: %w", err)
			}
		}
		jobService.SetExtensionTaskRunner(extensionjobs.Runner{Registry: extensionRegistry})
		if brokers.jobs, err = extensionjobs.NewBroker(jobService); err != nil {
			return nil, fmt.Errorf("initialize extension job broker: %w", err)
		}
		if brokers.relationships, err = extensionrelationships.NewBroker(database); err != nil {
			return nil, fmt.Errorf("initialize extension relationship broker: %w", err)
		}
		if brokers.evidence, err = extensionevidence.NewBroker(database); err != nil {
			return nil, fmt.Errorf("initialize extension metadata evidence broker: %w", err)
		}
		vectorStore, err := start(life, "extension vector store", func() (extensionVectorStore, error) {
			return openExtensionVectorStore(ctx, configuration)
		}, func(store extensionVectorStore) error {
			if store == nil {
				return nil
			}
			return store.Close()
		})
		if err != nil {
			return nil, err
		}
		if vectorStore != nil {
			if brokers.vector, err = extensionvector.NewBroker(vectorStore); err != nil {
				return nil, fmt.Errorf("initialize extension vector capability: %w", err)
			}
			if configuration.DatabaseDriver == "postgres" {
				hostDatabase.Features = []string{"pgvector"}
			} else {
				hostDatabase.Features = []string{"sqlite-vec"}
			}
		}
		if configuration.FaceInferenceSocket != "" {
			faceService, faceErr := faceinference.New(database, faceinference.Config{SocketPath: configuration.FaceInferenceSocket,
				Timeout: configuration.FaceInferenceTimeout, ModelRoot: configuration.FaceInferenceModelRoot})
			if faceErr == nil {
				faceErr = faceService.Probe(ctx)
			}
			if faceErr != nil {
				return nil, fmt.Errorf("initialize face inference broker: %w", faceErr)
			}
			brokers.face = faceService
		}
		capabilityMux, muxErr := newExtensionCapabilityMux(brokers)
		if muxErr != nil {
			return nil, muxErr
		}
		extensionRegistry.SetCapabilityMux(capabilityMux)
		extensionRegistry.SetCapabilityAuditRecorder(database)
		userDataCatalog.SetAuditRecorder(database)
		userDataHandoffCatalog.SetAuditRecorder(database)
		extensionRegistry.SetHostDatabase(hostDatabase)
	}
	inspectionCapabilities := inspectionService.Capabilities()
	var offlineSigner *offlineauthorization.Signer
	if configuration.GeneratedAssetRoot != "" {
		offlineSigner, err = offlineauthorization.Open(filepath.Join(configuration.GeneratedAssetRoot, ".authorization", deployment.Mode, "offline-p256.pem"))
		if err != nil {
			// Download authorization is optional. A protected or unavailable key
			// store must deny new offline grants without taking the catalog down.
			slog.Warn("offline authorization unavailable", "reason", "signing_key_unavailable")
			offlineSigner = nil
		}
	}
	deps := httpapi.Dependencies{
		OfflineAuthorization: offlineSigner,
		OfflineGrants:        database,
		DeviceDownloads:      database,
		BuildInfo:            info, Readiness: []httpapi.ReadinessCheck{database.Ready}, Deployment: deployment,
		Identity: identityResolver,
		Authentication: httpapi.AuthenticationCapabilities{
			OIDCIssuer:     configuration.OIDCIssuer,
			OIDCConfigured: oidcVerifier != nil, DeviceTokenConfigured: configuration.BootstrapDeviceToken != "" ||
				configuration.ProtocolServiceToken != "" || configuration.AutomationDeviceToken != "",
		},
		Audit: database, ClientPolicies: database,
		Libraries: database, AccountScope: database, LibrarySources: database, LibraryScans: scanService,
		SourceBrowseRoots: configuration.SourceBrowseRoots,
		MediaRuntime:      mediaRuntime.Current,
		MediaInspection: httpapi.MediaInspectionCapabilities{
			Configured: inspectionCapabilities.Configured, Available: inspectionCapabilities.Available,
			Provider: "ffprobe", MaxConcurrency: inspectionCapabilities.MaxConcurrency,
			TimeoutSeconds:               int64(inspectionCapabilities.Timeout / time.Second),
			HardwareAccelerationRequired: inspectionCapabilities.HardwareAccelerationRequired,
		},
		InspectionNotifier:   inspectionService.Notify,
		LibrarySourceRemoved: inspector.ForgetSourceRoot,
		ComponentHealth: httpapi.ComponentHealthChecks{
			Database: httpapi.ComponentHealthProbe{Configured: true, Check: database.Ready},
			Catalog:  httpapi.ComponentHealthProbe{Configured: true, Check: database.CatalogReady},
			Scanner:  httpapi.ComponentHealthProbe{Configured: true, Check: scanService.Ready},
			MediaRuntime: httpapi.ComponentHealthProbe{Configured: inspectionCapabilities.Configured,
				Check: inspectionService.Ready},
			Accelerators:     httpapi.ComponentHealthProbe{},
			StashAdapter:     httpapi.ComponentHealthProbe{Disabled: true},
			OutboundMetadata: httpapi.ComponentHealthProbe{Disabled: true},
		},
		FileLifecycle:   fileLifecycleService,
		Recommendations: recommendations.New(database),
		Scenes:          database, Catalog: catalogread.New(database), TimedActions: database, Discovery: database,
		Entities: database, ImageGalleries: database, Artwork: database,
		StashImports:       stashimport.NewService(database),
		GeneratedAssetRoot: configuration.GeneratedAssetRoot, ManagedAssets: managedAssets,
		Subtitles: subtitles.New(database, managedAssets),

		Metadata: database, MetadataSetup: metadataSetupService,
		MatchReview:     metadata.NewMatchReview(database, metadataService),
		MatchEvidence:   metadata.NewMatchEvidence(database),
		StudioRefreshes: metadata.NewStudioRefreshes(database, jobService),
		Dedupe:          database, DedupeDiscovery: dedupeService,
		LibraryRefreshes: metadata.NewLibraryRefreshes(database),
		Jobs:             jobService, JobRecords: database, Assisted: assistedService,
		PlaybackPlanner: playbackPlanner, PlaybackSessions: database, PlaybackStartup: playbackStartup,
		PlaybackDemand:             playbackDemand,
		HardwareStall:              hardwareStall,
		GPUQuarantine:              database,
		MetadataInterest:           database,
		ScrubberPriority:           database,
		DeviceCredentials:          deviceCredentials,
		OIDCLogoutTokens:           logoutTokens,
		ExternalPlayback:           httpapi.ExternalPlaybackOptions{PublicOrigin: configuration.ExternalPlaybackPublicOrigin},
		PerformanceJourneys:        database,
		DisablePerformanceJourneys: !configuration.PerformanceJourneys,
		PProf:                      configuration.PProf,
		PersonalizationPIN:         configuration.PersonalizationPIN,
		WebGatewayPeers:            configuration.WebGatewayPeers,
		PluginCatalog:              pluginCatalog, ExtensionProposals: database,
		ExtensionExportRoot: filepath.Join(configuration.BackupRoot, "extension-exports"),
		// Opt-in problem reports and the recent-error ring
		// their server snapshot reads, in memory only.
		ProblemReports: database,
		ServerErrors:   problemreports.NewErrorRing(),
	}
	if extensionRegistry != nil {
		deps.Extensions = extensionRegistry
		deps.LocalMetadata = localmetadata.New(database, extensionRegistry, jobService, configuration.GeneratedAssetRoot)
		deps.HomeRails = userData
		releaseService, startErr := start(life, "release following", func() (*releases.Service, error) {
			// The JavDB source stays behind the registry; follow state and the
			// schedule are the catalog's release-following resource, outside the
			// legacy Home Rails handoff gate.
			service := releases.New(extensionRegistry, userDataCatalog, filepath.Join(configuration.ExtensionRoot, ".release-source-cooldown.json"))
			service.Start(ctx)
			return service, nil
		}, (*releases.Service).Close)
		if startErr != nil {
			return nil, startErr
		}
		deps.Releases = releaseService
		deps.PluginSetup = pluginsetup.New(pluginsetup.Config{Settings: database, Catalog: pluginCatalog,
			Plugins: extensionRegistry})
	}
	if playbackDelivery != nil {
		deps.PlaybackCancellation = playbackDelivery
	}
	deps.Streaming = streaming
	handler, err := httpapi.New(deps)
	if err != nil {
		return nil, fmt.Errorf("initialize HTTP handler: %w", err)
	}
	application := &Application{
		database:        database,
		handler:         handler,
		extensions:      extensionRegistry,
		extensionBroker: extensionBroker,
		featuredRefresh: jobService.StartFeaturedCategoryRefresh,
		lifetimes:       life,
		managedAssets:   managedAssets,
	}
	if err := jobService.Recover(ctx); err != nil {
		return nil, fmt.Errorf("recover durable jobs: %w", err)
	}
	if playbackDelivery != nil {
		if err := playbackDelivery.Recover(ctx); err != nil {
			return nil, fmt.Errorf("recover playback delivery: %w", err)
		}
	}
	inspectionService.Notify()
	if extensionRegistry != nil {
		// An update the server stopped in the middle of is resolved first,
		// whether automatic or approved by an administrator.
		if recovered := extensionRegistry.RecoverInterruptedUpdates(ctx); len(recovered) > 0 {
			slog.Warn("resolved interrupted plugin updates", "extension_ids", recovered)
		}
		// Installed plugins follow newer versions the server ships, before any
		// plugin runs. A failure keeps that plugin's installed
		// version and never stops the server.
		if _, err := pluginCatalog.UpgradeBundled(ctx, extensionRegistry, bundledUpgradeAudit(database)); err != nil {
			slog.Error("bundled plugin upgrades could not run", "error", err)
		}
		if err := life.run("extension event delivery", extensionRegistry.StartDelivery, extensionRegistry.Close); err != nil {
			return nil, err
		}
		if err := life.loop("catalog event dispatch", time.Second, application.dispatchCatalogEvents); err != nil {
			return nil, err
		}
		// Markers from before title languages take their provider plugin's
		// declared language, after any bundled upgrade and then daily.
		if err := life.loop("marker title languages", 24*time.Hour, func(ctx context.Context) {
			backfillMarkerTitleLanguages(ctx, database, extensionRegistry)
		}); err != nil {
			return nil, err
		}
	}
	if err := life.loop("retention", 24*time.Hour, application.retentionPass(configuration)); err != nil {
		return nil, err
	}
	if err := life.loop("job-retention", time.Hour, application.jobRetentionPass(configuration.JobRetentionDays)); err != nil {
		return nil, err
	}
	// Problem reports past their retention, uploads not finished by their
	// 30-minute deadline and failed reports are deleted with every byte of
	// them every five minutes, and a finish whose lease ran out (it crashed)
	// returns to receiving. The first pass runs at startup.
	if err := life.loop("problem report retention", 5*time.Minute, application.pruneProblemReports); err != nil {
		return nil, err
	}
	// Name match keys for rows from before they existed are filled in
	// the background, in small transactions; matching stays correct, just
	// slower, until it finishes, and a stopped pass resumes on the next tick.
	if err := life.loop("name match key backfill", 10*time.Minute, func(ctx context.Context) {
		if _, err := database.BackfillNameMatchKeys(ctx, 0); err != nil && ctx.Err() == nil {
			slog.Error("backfill name match keys", "error", err)
		}
	}); err != nil {
		return nil, err
	}
	// Provider studio logos stored as JPEGs, which flattened a transparent
	// logo's alpha, are remade as PNGs from the stored provider images,
	// a bounded batch per tick; each JPEG stays until its PNG
	// is ready, and a stopped pass resumes from its cursor.
	if err := life.loop("studio logo regeneration", 10*time.Minute, func(ctx context.Context) {
		result, err := database.RegenerateStudioLogos(ctx, 0)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("regenerate studio logos", "error", err)
			}
			return
		}
		if result.Requested > 0 {
			slog.Info("regenerating studio logos as PNG", "requested", result.Requested,
				"chosen_by_person", result.Protected, "no_readable_copy", result.Unavailable, "finished", result.Finished)
		}
		if result.MarksRequested > 0 {
			slog.Info("making studio marks from stored square images", "requested", result.MarksRequested)
		}
	}); err != nil {
		return nil, err
	}
	// A studio's square mark may be an emblem cut from its bound logo.
	// Each logo is looked at once, a bounded batch per tick
	// with one catalog announcement per batch, so a new logo gets its mark
	// within about a minute and existing studios are worked through in the
	// background. The cut itself is a background-lane PNG job; a studio
	// whose cut an administrator rejected is skipped.
	measureStudioMark := generatedassets.StudioMarkCropMeasurer(managedAssets)
	if err := life.loop("studio mark derivation", time.Minute, func(ctx context.Context) {
		result, err := database.DeriveStudioMarks(ctx, 0, measureStudioMark)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("derive studio marks", "error", err)
			}
			return
		}
		if result.Checked > 0 {
			slog.Info("looked for studio logo emblems", "checked", result.Checked, "cut", result.Cut,
				"unreadable", result.Unreadable, "changed", result.Changed, "finished", result.Finished)
		}
	}); err != nil {
		return nil, err
	}
	// The portrait galleries earlier versions recorded for stash-box
	// performers are removed after an upgrade in committed
	// batches, each one locking its galleries and checking them again, so a
	// gallery an administrator curates meanwhile is kept and startup never
	// waits. A stopped run resumes from its cursor; a finished one reads one
	// row a tick.
	if err := life.loop("performer portrait gallery cleanup", 10*time.Minute, func(ctx context.Context) {
		removed, err := database.RunPerformerPortraitGalleryCleanup(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("clean up performer portrait galleries", "error", err)
			}
			return
		}
		if removed > 0 {
			slog.Info("removed performer portrait galleries", "removed", removed)
		}
	}); err != nil {
		return nil, err
	}
	// Every target's automatic artwork is ranked again after an upgrade,
	// in committed batches that lock each target, so a person's
	// selection made meanwhile is never overwritten. It starts once the
	// portrait gallery cleanup has recorded the order those galleries hold,
	// and resumes from its cursor after a restart.
	if err := life.loop("main image ranking", 10*time.Minute, func(ctx context.Context) {
		changed, err := database.RunMainImageRanking(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("rank main images", "error", err)
			}
			return
		}
		if changed > 0 {
			slog.Info("ranked main images again", "changed", changed)
		}
		// A cleanup that never finishes would hold the ranking back with
		// nothing to show for it; say so each tick it waits.
		if waiting, remaining, err := database.PortraitGalleryCleanupBacklog(ctx); err != nil {
			if ctx.Err() == nil {
				slog.Error("read portrait gallery cleanup backlog", "error", err)
			}
		} else if waiting {
			slog.Info("main image ranking waiting for portrait cleanup", "remaining", remaining)
		}
	}); err != nil {
		return nil, err
	}
	// After an upgrade, existing studios' content memberships are counted in
	// committed batches of studios, so startup never waits; until then a studio list under a
	// category says contentCategoriesPending. A stopped run resumes from its cursor; a finished
	// one reads one row a tick.
	if err := life.loop("studio content memberships", 10*time.Minute, func(ctx context.Context) {
		if _, err := database.RunStudioContentMembershipRepair(ctx); err != nil && ctx.Err() == nil {
			slog.Error("count studio content memberships", "error", err)
		}
	}); err != nil {
		return nil, err
	}
	// After an upgrade, the sources of existing scene links are inferred in
	// committed batches in the background, so startup never waits for it.
	// Until it finishes they read as manual; a later tick resumes
	// an interrupted run from its cursor.
	if err := life.loop("scene link source inference", 10*time.Minute, application.inferSceneLinkSources); err != nil {
		return nil, err
	}
	// Provider scene titles are published again under the current rule in
	// committed batches in the background, once per rule version. This was a
	// single startup transaction over every provider-titled scene; on a large
	// library it stopped startup, so startup no longer waits for it.
	if err := life.loop("reconcile provider scene titles", 10*time.Minute, application.reconcileSceneTitles); err != nil {
		return nil, err
	}
	// Content category rule v2's stored values follow every
	// write within about a second, and the migration's backfill drains here
	// in batches.
	if err := life.loop("refresh content categories", time.Second, application.refreshContentCategories); err != nil {
		return nil, err
	}
	// Dolby Vision files inspected before profiles were stored have their
	// profile read in the background at the lowest priority, behind the
	// resource admission and honoring a pause; until then a plan reads it
	// at play time, or tone-maps.
	if configuration.FFprobePath != "" {
		backfill := playback.NewDolbyVisionBackfill(database, playback.FFprobeDolbyVision(configuration.FFprobePath),
			playback.DolbyVisionBackfillGate(
				func(ctx context.Context) bool {
					return jobService.AwaitBackgroundAdmission(ctx, "dolby-vision-profile-backfill")
				},
				func(ctx context.Context) (func(), error) { return control.Wait(ctx, processing.Backfill, nil) }))
		if err := life.loop("Dolby Vision profile backfill", 30*time.Minute, func(ctx context.Context) {
			if _, err := backfill.Run(ctx); err != nil && ctx.Err() == nil {
				slog.Error("backfill Dolby Vision profiles", "error", err)
			}
		}); err != nil {
			return nil, err
		}
	}
	return application, nil
}

// extensionVectorStore is the vector store extensions own, with its lifetime.
type extensionVectorStore interface {
	extensionvector.Store
	Close() error
}

// openExtensionVectorStore opens the driver's vector store and probes it. It
// returns nil, without error, when the database cannot host vectors.
func openExtensionVectorStore(ctx context.Context, configuration config.Config) (extensionVectorStore, error) {
	var store extensionVectorStore
	var probe func(context.Context) error
	switch configuration.DatabaseDriver {
	case "sqlite":
		sqliteStore, err := extensionvector.NewSQLiteStore(filepath.Join(configuration.ExtensionRoot, "broker-data", "vectors"))
		if err != nil {
			return nil, fmt.Errorf("initialize extension vector broker: %w", err)
		}
		store, probe = sqliteStore, sqliteStore.Probe
	case "postgres":
		postgresStore, err := extensionvector.NewPostgresStore(configuration.DatabaseDSN)
		if err != nil {
			return nil, fmt.Errorf("initialize extension vector broker: %w", err)
		}
		store, probe = postgresStore, postgresStore.Probe
	default:
		return nil, nil
	}
	if err := probe(ctx); err != nil {
		_ = store.Close()
		return nil, nil
	}
	return store, nil
}

func resolveDeploymentInfo(ctx context.Context, configuration config.Config) (httpapi.DeploymentInfo, error) {
	if configuration.DeploymentMode != "demo" {
		return httpapi.DeploymentInfo{Mode: "production"}, nil
	}
	manifest, err := demo.LoadManifest(configuration.DemoCorpusManifest)
	if err != nil {
		return httpapi.DeploymentInfo{}, fmt.Errorf("load configured demo corpus: %w", err)
	}
	if _, err := demo.VerifyCorpus(ctx, manifest, configuration.DemoCorpusRoot); err != nil {
		return httpapi.DeploymentInfo{}, fmt.Errorf("verify configured demo corpus: %w", err)
	}
	return httpapi.DeploymentInfo{Mode: "demo", InstanceID: configuration.DeploymentID,
		CorpusID: manifest.CorpusID}, nil
}

func (application *Application) Handler() http.Handler {
	return application.handler.Routes()
}

func (application *Application) ExtensionBroker() *extensionbroker.Service {
	return application.extensionBroker
}

func (application *Application) StopAcceptingTraffic() {
	application.handler.SetReady(false)
}

// Close stops every component startup started, in reverse start order.
func (application *Application) Close() error {
	return application.lifetimes.stop()
}

// retentionPass prunes once per call. Audit retention of zero keeps audit
// events indefinitely; performance samples are always bounded.
func (application *Application) retentionPass(configuration config.Config) func(context.Context) {
	performanceRetentionDays := configuration.PerformanceRetentionDays
	if performanceRetentionDays <= 0 {
		performanceRetentionDays = config.DefaultPerformanceRetentionDays
	}
	return func(ctx context.Context) {
		if configuration.AuditRetentionDays > 0 {
			application.pruneAuthorizationAuditEvents(ctx, configuration.AuditRetentionDays)
		}
		application.pruneJourneyTimingSamples(ctx, performanceRetentionDays)
	}
}

// jobRetentionBatch and jobRetentionBudget bound one hourly pass, so a large
// backlog drains over several passes without holding the database for long.
const (
	jobRetentionBatch  = 5000
	jobRetentionBudget = 10 * time.Minute
)

// retentionPrune deletes up to a batch of rows, judged against at.
type retentionPrune struct {
	name string
	run  func(context.Context, time.Time, int) (int64, error)
	at   time.Time
}

// jobRetentionPass retires generated assets of replaced generator versions
// and clip thumbnails no longer needed and, when retentionDays is positive, deletes finished jobs and per-run
// provider history older than that. Each runs in batches until none remain
// or the pass's time budget runs out.
// inferSceneLinkSources runs the scene link source inference to its end, or
// until the server stops. It returns at once when the inference is complete.
func (application *Application) inferSceneLinkSources(ctx context.Context) {
	complete, err := application.database.SceneLinkSourceInferenceComplete(ctx)
	if err != nil {
		slog.Error("read scene link source inference", "error", err)
		return
	}
	if complete {
		return
	}
	started := time.Now()
	if err := application.database.RunSceneLinkSourceInference(ctx); err != nil {
		if ctx.Err() == nil {
			slog.Error("infer scene link sources", "error", err)
		}
		return
	}
	slog.Info("inferred scene link sources", "duration", time.Since(started).String())
}

// contentCategoryPassesPerTick bounds one tick of the content category
// refresh, so the loop yields between ticks while a backfill drains.
const contentCategoryPassesPerTick = 200

// refreshContentCategories drains rule v2's queues: each pass is
// one batch in its own transaction, so a failure is logged and the next tick
// resumes from the last committed batch; it never stops the server.
func (application *Application) refreshContentCategories(ctx context.Context) {
	started := time.Now()
	var genders, scenes, performers int
	for pass := 0; pass < contentCategoryPassesPerTick && ctx.Err() == nil; pass++ {
		result, err := application.database.RefreshContentCategories(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("refresh content categories", "error", err)
			}
			return
		}
		genders, scenes, performers = genders+result.Genders, scenes+result.Scenes, performers+result.Performers
		// A drain that changed a library's scenes' categories queues its featured categories at
		// once; the due check would otherwise wait for its next look.
		for _, libraryID := range result.Drained {
			if application.featuredRefresh == nil {
				break
			}
			if _, err := application.featuredRefresh(ctx, libraryID); err != nil && ctx.Err() == nil {
				slog.Warn("queue featured categories after the content category refresh", "library", libraryID,
					"error", err)
			}
		}
		if !result.Pending {
			break
		}
		if result.Genders+result.Scenes+result.Performers+result.Parked+result.Reconciled == 0 {
			// Only rows a writer still holds: wait for the next tick.
			break
		}
	}
	if genders+scenes+performers >= 1000 {
		slog.Info("refreshed content categories", "genders", genders, "scenes", scenes, "performers", performers,
			"duration", time.Since(started).Round(time.Millisecond))
	}
}

// reconcileSceneTitles runs the provider scene title reconciliation to its
// end, or until the server stops. A failure is logged and the next tick
// resumes from the last committed batch; it never stops the server.
func (application *Application) reconcileSceneTitles(ctx context.Context) {
	started := time.Now()
	result, err := application.database.ReconcileUntouchedSceneProviderTitles(ctx, 0)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("reconcile provider scene titles", "error", err)
		}
		return
	}
	if result.Changed > 0 || result.Skipped > 0 {
		// A skipped scene has more title claims than one batch may read; its
		// next provider claim write publishes its title.
		slog.Info("reconciled provider scene titles", "changed", result.Changed, "skipped", result.Skipped,
			"duration", time.Since(started).String())
	}
}

func (application *Application) jobRetentionPass(retentionDays int) func(context.Context) {
	return func(ctx context.Context) {
		passContext, cancel := context.WithTimeout(ctx, jobRetentionBudget)
		defer cancel()
		now := time.Now()
		before := now.AddDate(0, 0, -retentionDays)
		prunes := []retentionPrune{{"superseded generated assets", application.database.PruneSupersededGeneratedAssets, now},
			// Clip thumbnails of replaced files and past a
			// file's bound, rows and stored files.
			{"clip thumbnails", application.pruneClipThumbnails, now},
			// Expired direct-play failures and delivery-share records
			// past their 30 days, whether or not anyone plays.
			{"expired direct-play failures", application.database.PruneDirectPlayFailures, now},
			{"playback plan records", application.database.PrunePlaybackPlanRecords, now}}
		if retentionDays > 0 {
			prunes = append(prunes,
				retentionPrune{"finished jobs", application.database.PruneFinishedJobs, before},
				retentionPrune{"metadata provider run events", application.database.PruneMetadataProviderRunEvents, before})
		}
		for _, prune := range prunes {
			var total int64
			for passContext.Err() == nil {
				deleted, err := prune.run(passContext, prune.at, jobRetentionBatch)
				if err != nil {
					if passContext.Err() == nil {
						slog.Error("prune "+prune.name, "error", err)
					}
					break
				}
				total += deleted
				if deleted < jobRetentionBatch {
					break
				}
			}
			if total > 0 {
				slog.Info("pruned "+prune.name, "count", total)
			}
		}
	}
}

// pruneClipThumbnails retires clip thumbnails no longer needed and deletes
// the stale ones with their stored files (storage.PruneClipThumbnails).
func (application *Application) pruneClipThumbnails(ctx context.Context, now time.Time, limit int) (int64, error) {
	return application.database.PruneClipThumbnails(ctx, now, limit, application.managedAssets.Remove)
}

func (application *Application) pruneAuthorizationAuditEvents(ctx context.Context, retentionDays int) {
	pruneContext, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	deleted, err := application.database.PruneAuthorizationAuditEvents(pruneContext,
		time.Now().AddDate(0, 0, -retentionDays))
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("prune authorization audit events", "error", err)
		return
	}
	if deleted > 0 {
		slog.Info("pruned authorization audit events", "count", deleted)
	}
}

func (application *Application) pruneJourneyTimingSamples(ctx context.Context, retentionDays int) {
	pruneContext, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	deleted, err := application.database.PruneJourneyTimingSamples(pruneContext,
		time.Now().AddDate(0, 0, -retentionDays))
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("prune performance journey samples", "error", err)
		return
	}
	if deleted > 0 {
		slog.Info("pruned performance journey samples", "count", deleted)
	}
}

// Failed problem reports are kept this long so an administrator can see they
// failed; they hold no bytes of the report.
const problemReportFailedKeptFor = 24 * time.Hour

func (application *Application) pruneProblemReports(ctx context.Context) {
	pruneContext, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	now := time.Now()
	deleted, err := application.database.PruneProblemReports(pruneContext, now, now.Add(-problemReportFailedKeptFor))
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("prune problem reports", "error", err)
		return
	}
	if deleted > 0 {
		slog.Info("pruned problem reports", "count", deleted)
	}
}

func (application *Application) dispatchCatalogEvents(ctx context.Context) {
	for {
		events, err := application.database.ListPendingCatalogEvents(ctx, 100)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				slog.Error("list transactional catalog events", "error", err)
			}
			return
		}
		if len(events) == 0 {
			return
		}
		for _, event := range events {
			extensionEvent := extensions.Event{ID: event.ID, Type: event.Type, Origin: event.Origin,
				Transaction: event.TransactionID, OrderingKey: event.OrderingKey, Sequence: event.Sequence,
				OccurredAt: event.OccurredAt, Payload: event.Payload, Trace: event.Trace}
			if err := application.extensions.PublishCommitted(ctx, extensionEvent); err != nil {
				_ = application.database.RecordCatalogEventFailure(ctx, event.ID, err.Error())
				return
			}
			if err := application.database.MarkCatalogEventDispatched(ctx, event.ID); err != nil {
				slog.Error("mark transactional catalog event dispatched", "event_id", event.ID, "error", err)
				return
			}
		}
	}
}

// absolutizeSourceLocators handles filesystem library sources whose locator is
// not an absolute local path. Nothing
// guesses where a relative one pointed. Every enabled one is disabled first, a
// state every reader honors, with the reason unresolved_locator. With
// VELVET_LEGACY_SOURCE_BASE set, each relative one Velvet disabled so (never
// one an administrator disabled) is then made absolute against it, as written,
// at WARN, enabled again and its waiting work queued. One WARN names those
// still unresolved.
func absolutizeSourceLocators(ctx context.Context, database *storage.Database, base string, logger *slog.Logger) error {
	if _, err := database.DisableUnresolvedSources(ctx); err != nil {
		return fmt.Errorf("disable library sources with unresolved locators: %w", err)
	}
	if base != "" {
		changes, err := database.AbsolutizeRelativeSourceLocators(ctx, base)
		if err != nil {
			return fmt.Errorf("make library source locators absolute: %w", err)
		}
		for _, change := range changes {
			if change.Err != nil {
				// Another source has its absolute form, or it changed meanwhile.
				logger.Warn("relative library source locator left as it is", "source", change.SourceID,
					"locator", change.From, "absolute", change.To, "error", change.Err)
				continue
			}
			logger.Warn("relative library source locator made absolute against VELVET_LEGACY_SOURCE_BASE",
				"source", change.SourceID, "from", change.From, "to", change.To)
		}
	}
	unresolved, err := database.DisableUnresolvedSources(ctx)
	if err != nil {
		return fmt.Errorf("list library sources with unresolved locators: %w", err)
	}
	if len(unresolved) == 0 {
		return nil
	}
	ids := make([]string, 0, len(unresolved))
	for _, source := range unresolved {
		ids = append(ids, source.SourceID)
	}
	logger.Warn("library sources whose locators are not absolute local paths are disabled until each is given "+
		"one (or VELVET_LEGACY_SOURCE_BASE names the directory relative ones were relative to)",
		"count", len(ids), "sources", strings.Join(ids, ","))
	return nil
}

// listenPorts is the TCP port of a listen address, for the broker's
// local-network rules.
func listenPorts(address string) ([]int, error) {
	_, text, err := net.SplitHostPort(address)
	port, convErr := strconv.Atoi(text)
	if err != nil || convErr != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("VELVET_HTTP_ADDR must name a numeric port from 1 to 65535")
	}
	return []int{port}, nil
}

// remotePlaybackCapabilities keeps GeneratedAssetCapabilities local while
// appending eligible remote worker encoders after local sensed encoders.
type remotePlaybackCapabilities struct {
	local playback.CapabilitySource
	pool  *remotetranscode.Pool
}

func (capabilities remotePlaybackCapabilities) GeneratedAssetCapabilities(ctx context.Context) ([]generatedassets.Capability, error) {
	return capabilities.local.GeneratedAssetCapabilities(ctx)
}

func (capabilities remotePlaybackCapabilities) SensedPlaybackEncoders(ctx context.Context) ([]generatedassets.Capability, error) {
	var local []generatedassets.Capability
	if sensor, ok := capabilities.local.(interface {
		SensedPlaybackEncoders(context.Context) ([]generatedassets.Capability, error)
	}); ok {
		if encoders, err := sensor.SensedPlaybackEncoders(ctx); err == nil {
			local = encoders
		}
	}
	remote := capabilities.pool.Encoders()
	result := make([]generatedassets.Capability, 0, len(local)+len(remote))
	result = append(result, local...)
	result = append(result, remote...)
	return result, nil
}
