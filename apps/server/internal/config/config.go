package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/assetstore"
	"github.com/Velvet-Project/velvet-server/internal/extensionbroker"
	"github.com/Velvet-Project/velvet-server/internal/gatewaypeer"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/personalizationpin"
	"github.com/Velvet-Project/velvet-server/internal/pluginsources"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

const (
	defaultHTTPAddress = ":8080"
	defaultShutdown    = 10 * time.Second
	// Core requires PostgreSQL. The DSN default reaches a local
	// server; container images set their own.
	defaultDatabaseDriver             = "postgres"
	defaultDatabaseDSN                = "host=localhost port=5432 user=velvet dbname=velvet sslmode=disable"
	defaultLogLevel                   = "info"
	defaultFFprobePath                = "ffprobe"
	defaultFFprobeWorkers             = 2
	defaultFingerprintWorkers         = 2
	defaultSoftwareFingerprintWorkers = 1
	maxFingerprintWorkers             = 16
	defaultGeneratedAssetWorkers      = 4
	maxGeneratedAssetWorkers          = 16
	defaultSpriteWorkers              = 2
	maxSpriteWorkers                  = 16
	// Stereo previews of VR scenes: the square size of each
	// eye, the angle its center crop covers, and how many stereo preview
	// jobs the presentation walk keeps queued at once (0 stops it).
	defaultStereoPreviewEyeSize        = 480
	minStereoPreviewEyeSize            = 128
	maxStereoPreviewEyeSize            = 960
	defaultStereoPreviewCropDegrees    = 90
	minStereoPreviewCropDegrees        = 30
	maxStereoPreviewCropDegrees        = 180
	defaultStereoPreviewBacklog        = 8
	maxStereoPreviewBacklog            = 64
	defaultStereoPreviewWorkers        = 1
	maxStereoPreviewWorkers            = 16
	defaultSeekVideoWorkers            = 1
	maxSeekVideoWorkers                = 4
	defaultPHashBackfillWorkers        = 4
	defaultPHashBackfillStreaming      = 1
	maxPHashBackfillWorkers            = 16
	defaultPHashBackfillDiscovery      = 30 * time.Second
	maxPHashBackfillDiscovery          = time.Hour
	defaultMetadataWorkers             = 2
	maxMetadataWorkers                 = 8
	defaultPeopleMetadataWorkers       = 2
	maxPeopleMetadataWorkers           = 8
	defaultImagePullWorkers            = 4
	maxImagePullWorkers                = 16
	defaultFFprobeTimeout              = 20 * time.Second
	defaultFFmpegPath                  = "ffmpeg"
	defaultGeneratedAssetRoot          = "generated-assets"
	defaultGeneratedAssetTimeout       = 30 * time.Second
	maxGeneratedAssetTimeout           = 4 * time.Minute
	defaultGeneratedFingerprintTimeout = 10 * time.Minute
	maxGeneratedFingerprintTimeout     = time.Hour
	defaultGeneratedSeekTimeout        = 4 * time.Minute
	maxGeneratedSeekTimeout            = 15 * time.Minute
	defaultGeneratedTranscodeTimeout   = 6 * time.Hour
	maxGeneratedTranscodeTimeout       = 24 * time.Hour
	minHardwareDecodeStallTimeout      = 10 * time.Second
	maxHardwareDecodeStallTimeout      = 10 * time.Minute
	minFingerprintSlowSeekBudget       = time.Minute
	maxFingerprintSlowSeekBudget       = time.Hour
	defaultExtensionRoot               = "extensions"
	defaultMetadataImageRoot           = "/data/velvet/images/performers/gallery"
	defaultBackupRoot                  = "/data/backups"
	defaultManagedMediaRoot            = "/data/velvet"
	defaultDeploymentMode              = "production"
	defaultFaceInferenceTimeout        = 30 * time.Second
	defaultFaceInferenceModelRoot      = "/data/velvet/extension-models/people-identification"
	defaultAuditRetentionDays          = 90
	defaultJobRetentionDays            = 30
	maxPerformanceRetentionDays        = 365
)

// DefaultHardwareDecodeStallTimeout bounds one GPU-decoded pHash frame grab
// with a fast seek, sprite tile, preview or thumbnail decode unless
// VELVET_HARDWARE_DECODE_STALL_TIMEOUT sets another. Such a decode covers at
// most a GOP or a few short segments: the VR measurements in
// docs/media-fingerprints.md put a 25-sample software pHash pass, two grabs
// at a time, at about two minutes, so about ten seconds a grab on the CPU,
// and the GPU is faster. 90 s is far above any healthy grab, yet a small part
// of the fingerprint budget a wedged grab used to hold and below the default
// seek timeout.
const DefaultHardwareDecodeStallTimeout = 90 * time.Second

// DefaultFingerprintSlowSeekBudget bounds the software accurate-seek
// fallback of one pHash unless VELVET_FINGERPRINT_SLOW_SEEK_BUDGET sets
// another. Stash grabs a frame whose fast seek failed, and every later one,
// with -ss after -i, which decodes from the start of the file: on a damaged
// 8K VR file one such grab can decode most of the file and use an hour of CPU. A fallback still running when the budget ends is
// killed and the pHash deferred (fingerprint_deferred_slow_seek), never
// stored differently and never counted as damage.
const DefaultFingerprintSlowSeekBudget = 10 * time.Minute

// DefaultPerformanceRetentionDays applies when VELVET_PERFORMANCE_RETENTION_DAYS
// is unset; a zero-valued Config also uses it so samples are never kept forever.
const DefaultPerformanceRetentionDays = 30

type OIDCClient struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
}

type Config struct {
	BackgroundStallPercent      int
	BackgroundMemoryPercent     int
	AuditRetentionDays          int
	JobRetentionDays            int
	PerformanceJourneys         bool
	PerformanceRetentionDays    int
	PProf                       bool
	HTTPAddress                 string
	ShutdownTimeout             time.Duration
	DatabaseDriver              string
	DatabaseDSN                 string
	RedisURL                    string
	LogLevel                    string
	FFprobePath                 string
	FFprobeConcurrency          int
	FFprobeTimeout              time.Duration
	FFmpegPath                  string
	GeneratedAssetRoot          string
	AssetStorage                assetstore.Config
	RuntimeRoot                 string
	PlaybackRuntimeRoot         string
	GeneratedAssetTimeout       time.Duration
	GeneratedFingerprintTimeout time.Duration
	GeneratedSeekTimeout        time.Duration
	GeneratedTranscodeTimeout   time.Duration
	HardwareDecodeStallTimeout  time.Duration
	// HardwareDevices is the explicit list of GPU devices the server may use
	// (VELVET_HARDWARE_DEVICES, e.g. "nvidia:0,vaapi:/dev/dri/renderD128");
	// empty allows every sensed device of every vendor.
	HardwareDevices []hwgraph.DeviceSelector
	// BackgroundHardwareDevice pins background decodes (generated assets and
	// fingerprints) to one device, or to "software"
	// (VELVET_BACKGROUND_HARDWARE_DEVICE); the zero value pins nothing.
	// Playback still prefers the strongest healthy encoder.
	BackgroundHardwareDevice hwgraph.DeviceSelector
	// Playback hardware-stall settings (see playback_stall.go). Zero values
	// are their defaults.
	PlaybackFirstOutputDeadline time.Duration
	PlaybackStallWindow         time.Duration
	PlaybackSoftwareVRMaxWidth  int
	PlaybackSoftwarePreset      string
	// PlaybackSoftwareThreads is FFmpeg's -threads for a software playback
	// transcode; 0 is every CPU the server may use.
	PlaybackSoftwareThreads int
	// PlaybackVOD lists a transcode's whole duration up front and encodes
	// segments on demand (VELVET_PLAYBACK_VOD); on by default.
	PlaybackVOD bool
	// FingerprintSlowSeekBudget bounds the software accurate-seek fallback
	// of one pHash (VELVET_FINGERPRINT_SLOW_SEEK_BUDGET); zero is
	// DefaultFingerprintSlowSeekBudget.
	FingerprintSlowSeekBudget time.Duration
	// FingerprintNormalPriority runs software pHash decodes at normal CPU
	// priority (VELVET_FINGERPRINT_LOW_PRIORITY=false); the zero value runs
	// them at nice 19.
	FingerprintNormalPriority  bool
	FingerprintWorkers         int
	SoftwareFingerprintWorkers int
	GeneratedAssetWorkers      int
	SpriteWorkers              int
	// StereoPreviewEyeSize, StereoPreviewCropDegrees and
	// StereoPreviewBacklog configure the stereo previews of VR scenes.
	StereoPreviewEyeSize     int
	StereoPreviewCropDegrees int
	StereoPreviewBacklog     int
	// StereoPreviewWorkers is how many stereo previews render at once, in
	// their own lane apart from the background generated-asset workers.
	StereoPreviewWorkers int
	// SeekVideoWorkers bounds the seek videos (DeoVR scrub previews) that
	// render at once in their own background lane.
	SeekVideoWorkers int
	// PHashBackfillWorkers bounds pHash backfill jobs while nothing streams,
	// PHashBackfillStreamingWorkers while anyone does, and
	// PHashBackfillDiscoveryInterval spaces the provider discoveries a changed
	// backfilled pHash enrolls.
	PHashBackfillWorkers           int
	PHashBackfillStreamingWorkers  int
	PHashBackfillDiscoveryInterval time.Duration
	// VRTagNames are the tag names that mark a scene VR, from the
	// comma-separated VELVET_VR_TAG_NAMES. nil, when the variable
	// is unset, keeps storage.DefaultVRTagNames; set but empty turns the tag
	// rule off.
	VRTagNames                  []string
	MetadataWorkers             int
	PeopleMetadataWorkers       int
	ImagePullWorkers            int
	ExtensionRoot               string
	ExtensionCredentialBindings []extensionbroker.EnvironmentCredentialBinding
	PluginSources               pluginsources.Config
	MetadataImageRoot           string
	MetadataImageImports        bool
	MediaMD5Enabled             bool
	WritableMediaRoots          []string
	SourceBrowseRoots           []string
	BackupRoot                  string
	ManagedMediaRoot            string
	BackupEncryptionKey         []byte
	MetadataCredentialKey       []byte
	BootstrapDeviceToken        string
	BootstrapDeviceScopes       []string
	AutomationDeviceToken       string
	// WebhookPathMappings translate library-change webhook paths
	// (VELVET_WEBHOOK_PATH_MAPPINGS) as source=destination prefixes.
	WebhookPathMappings []string
	// webhookPathMappingsVariable names the variable they came from.
	webhookPathMappingsVariable string
	// LegacySourceBase is the absolute directory that filesystem library
	// sources saved with a relative locator were relative to
	// (VELVET_LEGACY_SOURCE_BASE). Set, they are made absolute against it at
	// startup; unset, they are left alone and not inspected.
	LegacySourceBase             string
	ProtocolServiceToken         string
	DeviceCredentialKey          []byte
	DeviceOwnerRevalidationDays  int
	ExternalPlaybackPublicOrigin string
	OIDCIssuer                   string
	OIDCClientID                 string
	OIDCLogoutClientID           string
	OIDCAdditionalClients        []OIDCClient
	DeploymentMode               string
	DeploymentID                 string
	DemoDataRoot                 string
	DemoCorpusManifest           string
	DemoCorpusRoot               string
	FaceInferenceSocket          string
	FaceInferenceTimeout         time.Duration
	FaceInferenceModelRoot       string
	// PersonalizationPIN is the deployment-wide personalization PIN from
	// VELVET_PERSONALIZATION_PIN or VELVET_PERSONALIZATION_PIN_FILE, held as a
	// keyed digest only. The zero value means none is configured.
	PersonalizationPIN personalizationpin.PIN
	// WebGatewayPeers names the Web gateway as Core sees it (VELVET_WEB_GATEWAY_PEERS):
	// IP addresses, CIDR prefixes or DNS names. Requests from it are not charged
	// to the per-address personalization PIN budget; forwarded headers are never read.
	WebGatewayPeers []string
	// RemoteTranscode configures optional remote GPU transcode workers
	// (VELVET_REMOTE_TRANSCODE_*). Empty disables remote transcoding.
	RemoteTranscode remotetranscodeconfig.ServerConfig
}

func Load() (Config, error) {
	var oidcAdditionalClients []OIDCClient
	if raw := strings.TrimSpace(os.Getenv("VELVET_OIDC_ADDITIONAL_CLIENTS")); raw != "" {
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&oidcAdditionalClients); err != nil || oidcAdditionalClients == nil {
			return Config{}, fmt.Errorf("VELVET_OIDC_ADDITIONAL_CLIENTS must be a JSON array of issuer/client_id objects")
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return Config{}, fmt.Errorf("VELVET_OIDC_ADDITIONAL_CLIENTS must contain a single JSON array")
		}
	}

	extensionCredentialBindings, err := extensionCredentialBindingsFromEnv()
	if err != nil {
		return Config{}, err
	}
	extensionRoot := stringFromEnv("VELVET_EXTENSION_DIR", defaultExtensionRoot)
	pluginSources, err := pluginSourcesFromEnv()
	if err != nil {
		return Config{}, err
	}
	for _, name := range []string{"VELVET_EXTENSION_TRUSTED_KEYS", "VELVET_EXTENSION_TRUSTED_KEYS_FILE", "VELVET_EXTENSION_TRUST_ROOTS", "VELVET_EXTENSION_TRUST_ROOTS_FILE", "VELVET_EXTENSION_REVOCATIONS_FILE"} {
		if _, set := os.LookupEnv(name); set {
			slog.Warn("Extension signing configuration is ignored; plugin sources, package checksums and administrator permission review now control installation.")
			break
		}
	}
	webhookPathMappings, webhookPathMappingsVariable := webhookPathMappingsFromEnv()
	shutdownTimeout, err := durationFromEnv("VELVET_SHUTDOWN_TIMEOUT", defaultShutdown)
	if err != nil {
		return Config{}, err
	}
	ffprobeTimeout, err := durationFromEnv("VELVET_FFPROBE_TIMEOUT", defaultFFprobeTimeout)
	if err != nil {
		return Config{}, err
	}
	ffprobeConcurrency, err := intFromEnv("VELVET_FFPROBE_CONCURRENCY", defaultFFprobeWorkers)
	if err != nil {
		return Config{}, err
	}
	generatedAssetTimeout, err := durationFromEnv("VELVET_GENERATED_ASSET_TIMEOUT", defaultGeneratedAssetTimeout)
	if err != nil {
		return Config{}, err
	}
	fingerprintWorkers, err := intFromEnv("VELVET_FINGERPRINT_WORKERS", defaultFingerprintWorkers)
	if err != nil || fingerprintWorkers < 1 || fingerprintWorkers > maxFingerprintWorkers {
		return Config{}, fmt.Errorf("VELVET_FINGERPRINT_WORKERS must be between 1 and %d", maxFingerprintWorkers)
	}
	softwareFingerprintWorkers, err := intFromEnv("VELVET_SOFTWARE_FINGERPRINT_WORKERS",
		min(defaultSoftwareFingerprintWorkers, fingerprintWorkers))
	if err != nil || softwareFingerprintWorkers < 1 || softwareFingerprintWorkers > fingerprintWorkers {
		return Config{}, fmt.Errorf("VELVET_SOFTWARE_FINGERPRINT_WORKERS must be between 1 and VELVET_FINGERPRINT_WORKERS (%d)",
			fingerprintWorkers)
	}
	generatedAssetWorkers, err := intFromEnv("VELVET_GENERATED_ASSET_WORKERS", defaultGeneratedAssetWorkers)
	if err != nil || generatedAssetWorkers < 1 || generatedAssetWorkers > maxGeneratedAssetWorkers {
		return Config{}, fmt.Errorf("VELVET_GENERATED_ASSET_WORKERS must be between 1 and %d", maxGeneratedAssetWorkers)
	}
	spriteWorkers, err := intFromEnv("VELVET_SPRITE_WORKERS", defaultSpriteWorkers)
	if err != nil || spriteWorkers < 1 || spriteWorkers > maxSpriteWorkers {
		return Config{}, fmt.Errorf("VELVET_SPRITE_WORKERS must be between 1 and %d", maxSpriteWorkers)
	}
	stereoPreviewEyeSize, err := intFromEnv("VELVET_STEREO_PREVIEW_EYE_SIZE", defaultStereoPreviewEyeSize)
	if err != nil || stereoPreviewEyeSize < minStereoPreviewEyeSize || stereoPreviewEyeSize > maxStereoPreviewEyeSize ||
		stereoPreviewEyeSize%2 != 0 {
		return Config{}, fmt.Errorf("VELVET_STEREO_PREVIEW_EYE_SIZE must be an even number between %d and %d",
			minStereoPreviewEyeSize, maxStereoPreviewEyeSize)
	}
	stereoPreviewCropDegrees, err := intFromEnv("VELVET_STEREO_PREVIEW_CROP_DEGREES", defaultStereoPreviewCropDegrees)
	if err != nil || stereoPreviewCropDegrees < minStereoPreviewCropDegrees ||
		stereoPreviewCropDegrees > maxStereoPreviewCropDegrees {
		return Config{}, fmt.Errorf("VELVET_STEREO_PREVIEW_CROP_DEGREES must be between %d and %d",
			minStereoPreviewCropDegrees, maxStereoPreviewCropDegrees)
	}
	stereoPreviewBacklog, err := intFromEnv("VELVET_STEREO_PREVIEW_BACKLOG", defaultStereoPreviewBacklog)
	if err != nil || stereoPreviewBacklog < 0 || stereoPreviewBacklog > maxStereoPreviewBacklog {
		return Config{}, fmt.Errorf("VELVET_STEREO_PREVIEW_BACKLOG must be between 0 and %d", maxStereoPreviewBacklog)
	}
	stereoPreviewWorkers, err := intFromEnv("VELVET_STEREO_PREVIEW_WORKERS", defaultStereoPreviewWorkers)
	if err != nil || stereoPreviewWorkers < 1 || stereoPreviewWorkers > maxStereoPreviewWorkers {
		return Config{}, fmt.Errorf("VELVET_STEREO_PREVIEW_WORKERS must be between 1 and %d", maxStereoPreviewWorkers)
	}
	seekVideoWorkers, err := intFromEnv("VELVET_SEEK_VIDEO_WORKERS", defaultSeekVideoWorkers)
	if err != nil || seekVideoWorkers < 1 || seekVideoWorkers > maxSeekVideoWorkers {
		return Config{}, fmt.Errorf("VELVET_SEEK_VIDEO_WORKERS must be between 1 and %d", maxSeekVideoWorkers)
	}
	phashBackfillWorkers, err := intFromEnv("VELVET_PHASH_BACKFILL_WORKERS", defaultPHashBackfillWorkers)
	if err != nil || phashBackfillWorkers < 1 || phashBackfillWorkers > maxPHashBackfillWorkers {
		return Config{}, fmt.Errorf("VELVET_PHASH_BACKFILL_WORKERS must be between 1 and %d", maxPHashBackfillWorkers)
	}
	phashBackfillStreamingWorkers, err := intFromEnv("VELVET_PHASH_BACKFILL_STREAMING_WORKERS",
		min(defaultPHashBackfillStreaming, phashBackfillWorkers))
	if err != nil || phashBackfillStreamingWorkers < 0 || phashBackfillStreamingWorkers > phashBackfillWorkers {
		return Config{}, fmt.Errorf("VELVET_PHASH_BACKFILL_STREAMING_WORKERS must be between 0 and VELVET_PHASH_BACKFILL_WORKERS (%d)",
			phashBackfillWorkers)
	}
	phashBackfillDiscoveryInterval, err := durationFromEnv("VELVET_PHASH_BACKFILL_DISCOVERY_INTERVAL",
		defaultPHashBackfillDiscovery)
	if err != nil || phashBackfillDiscoveryInterval < time.Second || phashBackfillDiscoveryInterval > maxPHashBackfillDiscovery {
		return Config{}, fmt.Errorf("VELVET_PHASH_BACKFILL_DISCOVERY_INTERVAL must be between 1s and 1h")
	}
	var vrTagNames []string
	if raw, ok := os.LookupEnv("VELVET_VR_TAG_NAMES"); ok {
		vrTagNames = []string{}
		for _, name := range strings.Split(raw, ",") {
			if name = strings.TrimSpace(name); name != "" {
				vrTagNames = append(vrTagNames, name)
			}
		}
		if len(vrTagNames) > 32 {
			return Config{}, fmt.Errorf("VELVET_VR_TAG_NAMES must name at most 32 tags")
		}
	}
	metadataWorkers, err := intFromEnv("VELVET_METADATA_WORKERS", defaultMetadataWorkers)
	if err != nil || metadataWorkers < 1 || metadataWorkers > maxMetadataWorkers {
		return Config{}, fmt.Errorf("VELVET_METADATA_WORKERS must be between 1 and %d", maxMetadataWorkers)
	}
	peopleMetadataWorkers, err := intFromEnv("VELVET_PEOPLE_METADATA_WORKERS", defaultPeopleMetadataWorkers)
	if err != nil || peopleMetadataWorkers < 1 || peopleMetadataWorkers > maxPeopleMetadataWorkers {
		return Config{}, fmt.Errorf("VELVET_PEOPLE_METADATA_WORKERS must be between 1 and %d", maxPeopleMetadataWorkers)
	}
	imagePullWorkers, err := intFromEnv("VELVET_IMAGE_PULL_WORKERS", defaultImagePullWorkers)
	if err != nil || imagePullWorkers < 1 || imagePullWorkers > maxImagePullWorkers {
		return Config{}, fmt.Errorf("VELVET_IMAGE_PULL_WORKERS must be between 1 and %d", maxImagePullWorkers)
	}
	backgroundStall, err := intFromEnv("VELVET_BACKGROUND_STALL_PERCENT", 20)
	if err != nil || backgroundStall < 1 || backgroundStall > 100 {
		return Config{}, fmt.Errorf("VELVET_BACKGROUND_STALL_PERCENT must be between 1 and 100")
	}
	backgroundMemory, err := intFromEnv("VELVET_BACKGROUND_MEMORY_PERCENT", 90)
	if err != nil || backgroundMemory < 1 || backgroundMemory > 100 {
		return Config{}, fmt.Errorf("VELVET_BACKGROUND_MEMORY_PERCENT must be between 1 and 100")
	}
	auditRetentionDays, err := intFromEnv("VELVET_AUDIT_RETENTION_DAYS", defaultAuditRetentionDays)
	if err != nil {
		return Config{}, err
	}
	jobRetentionDays, err := intFromEnv("VELVET_JOB_RETENTION_DAYS", defaultJobRetentionDays)
	if err != nil {
		return Config{}, err
	}
	performanceJourneys, err := switchFromEnv("VELVET_PERFORMANCE_JOURNEYS", true)
	if err != nil {
		return Config{}, err
	}
	performanceRetentionDays, err := intFromEnv("VELVET_PERFORMANCE_RETENTION_DAYS", DefaultPerformanceRetentionDays)
	if err != nil {
		return Config{}, err
	}
	if performanceRetentionDays < 1 {
		return Config{}, fmt.Errorf("VELVET_PERFORMANCE_RETENTION_DAYS must be between 1 and %d", maxPerformanceRetentionDays)
	}
	pprofEnabled, err := switchFromEnv("VELVET_PPROF", false)
	if err != nil {
		return Config{}, err
	}
	generatedSeekTimeout, err := durationFromEnv("VELVET_GENERATED_SEEK_TIMEOUT", defaultGeneratedSeekTimeout)
	if err != nil {
		return Config{}, err
	}
	generatedFingerprintTimeout, err := durationFromEnv("VELVET_GENERATED_FINGERPRINT_TIMEOUT", defaultGeneratedFingerprintTimeout)
	if err != nil {
		return Config{}, err
	}
	generatedTranscodeTimeout, err := durationFromEnv("VELVET_GENERATED_TRANSCODE_TIMEOUT", defaultGeneratedTranscodeTimeout)
	if err != nil {
		return Config{}, err
	}
	hardwareDecodeStallTimeout, err := durationFromEnv("VELVET_HARDWARE_DECODE_STALL_TIMEOUT", DefaultHardwareDecodeStallTimeout)
	if err != nil {
		return Config{}, err
	}
	hardwareDevices, backgroundHardwareDevice, err := hardwareDevicesFromEnv()
	if err != nil {
		return Config{}, err
	}
	fingerprintSlowSeekBudget, err := durationFromEnv("VELVET_FINGERPRINT_SLOW_SEEK_BUDGET", DefaultFingerprintSlowSeekBudget)
	if err != nil {
		return Config{}, err
	}
	if fingerprintSlowSeekBudget == 0 {
		// Zero is the default only in a Config built in code; Validate
		// checks the range of any other value.
		return Config{}, fmt.Errorf("VELVET_FINGERPRINT_SLOW_SEEK_BUDGET must be between %s and %s",
			minFingerprintSlowSeekBudget, maxFingerprintSlowSeekBudget)
	}
	fingerprintLowPriority, err := boolFromEnv("VELVET_FINGERPRINT_LOW_PRIORITY", true)
	if err != nil {
		return Config{}, err
	}
	metadataImageImports, err := boolFromEnv("VELVET_METADATA_IMAGE_IMPORTS", false)
	if err != nil {
		return Config{}, err
	}
	s3PathStyle, err := boolFromEnv("VELVET_S3_PATH_STYLE", false)
	if err != nil {
		return Config{}, err
	}
	s3AllowHTTP, err := boolFromEnv("VELVET_S3_ALLOW_HTTP", false)
	if err != nil {
		return Config{}, err
	}
	mediaMD5Enabled, err := boolFromEnv("VELVET_MEDIA_MD5_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	faceInferenceTimeout, err := durationFromEnv("VELVET_FACE_INFERENCE_TIMEOUT", defaultFaceInferenceTimeout)
	if err != nil {
		return Config{}, err
	}

	backupKey, err := secretKeyFromEnv("VELVET_BACKUP_ENCRYPTION_KEY")
	if err != nil {
		return Config{}, err
	}
	metadataCredentialKey, err := secretKeyFromEnv("VELVET_METADATA_CREDENTIAL_KEY")
	if err != nil {
		return Config{}, err
	}
	// VELVET_DEVICE_CREDENTIAL_KEY keys media player credential digests and
	// owner seals; empty disables the credentials. A credential keeps working
	// for VELVET_DEVICE_OWNER_REVALIDATE_DAYS after its owner's last sign-in.
	deviceCredentialKey, err := secretKeyFromEnv("VELVET_DEVICE_CREDENTIAL_KEY")
	if err != nil {
		return Config{}, err
	}
	deviceOwnerRevalidationDays, err := intFromEnv("VELVET_DEVICE_OWNER_REVALIDATE_DAYS", 30)
	if err != nil {
		return Config{}, err
	}
	if deviceOwnerRevalidationDays < 1 {
		return Config{}, fmt.Errorf("VELVET_DEVICE_OWNER_REVALIDATE_DAYS must be from 1 to 365")
	}
	personalizationPIN, err := personalizationPINFromEnv()
	if err != nil {
		return Config{}, err
	}
	remoteTranscode, err := remotetranscodeconfig.LoadServerConfigFromEnv()
	if err != nil {
		return Config{}, err
	}
	managedMediaRoot := stringFromEnv("VELVET_MANAGED_MEDIA_ROOT", defaultManagedMediaRoot)
	generatedAssetRoot := stringFromEnv("VELVET_GENERATED_ASSET_DIR", defaultGeneratedAssetRoot)
	defaultConfiguredFaceModelRoot := filepath.Join(managedMediaRoot, "extension-models", "people-identification")
	config := Config{
		HTTPAddress:        stringFromEnv("VELVET_HTTP_ADDR", defaultHTTPAddress),
		ShutdownTimeout:    shutdownTimeout,
		DatabaseDriver:     strings.ToLower(stringFromEnv("VELVET_DATABASE_DRIVER", defaultDatabaseDriver)),
		DatabaseDSN:        stringFromEnv("VELVET_DATABASE_DSN", defaultDatabaseDSN),
		RedisURL:           firstNonEmpty(stringFromEnv("VELVET_REDIS_URL", ""), stringFromEnv("REDIS_URL", "")),
		LogLevel:           strings.ToLower(stringFromEnv("VELVET_LOG_LEVEL", defaultLogLevel)),
		FFprobePath:        stringFromEnv("VELVET_FFPROBE_PATH", defaultFFprobePath),
		FFprobeConcurrency: ffprobeConcurrency,
		FFprobeTimeout:     ffprobeTimeout,
		FFmpegPath:         stringFromEnv("VELVET_FFMPEG_PATH", defaultFFmpegPath),
		GeneratedAssetRoot: generatedAssetRoot,
		AssetStorage: assetstore.Config{Backend: stringFromEnv("VELVET_ASSET_STORAGE", "local"),
			Bucket: stringFromEnv("VELVET_S3_BUCKET", ""), Region: stringFromEnv("VELVET_S3_REGION", ""),
			Endpoint: stringFromEnv("VELVET_S3_ENDPOINT", ""), Prefix: stringFromEnv("VELVET_S3_PREFIX", ""),
			PathStyle: s3PathStyle, AllowHTTP: s3AllowHTTP},
		RuntimeRoot:                    stringFromEnv("VELVET_RUNTIME_DIR", os.TempDir()),
		PlaybackRuntimeRoot:            stringFromEnv("VELVET_PLAYBACK_RUNTIME_DIR", filepath.Join(generatedAssetRoot, ".playback-runtime")),
		GeneratedAssetTimeout:          generatedAssetTimeout,
		BackgroundStallPercent:         backgroundStall,
		BackgroundMemoryPercent:        backgroundMemory,
		AuditRetentionDays:             auditRetentionDays,
		JobRetentionDays:               jobRetentionDays,
		PerformanceJourneys:            performanceJourneys,
		PerformanceRetentionDays:       performanceRetentionDays,
		PProf:                          pprofEnabled,
		GeneratedFingerprintTimeout:    generatedFingerprintTimeout,
		GeneratedSeekTimeout:           generatedSeekTimeout,
		GeneratedTranscodeTimeout:      generatedTranscodeTimeout,
		HardwareDecodeStallTimeout:     hardwareDecodeStallTimeout,
		HardwareDevices:                hardwareDevices,
		BackgroundHardwareDevice:       backgroundHardwareDevice,
		FingerprintSlowSeekBudget:      fingerprintSlowSeekBudget,
		FingerprintNormalPriority:      !fingerprintLowPriority,
		FingerprintWorkers:             fingerprintWorkers,
		SoftwareFingerprintWorkers:     softwareFingerprintWorkers,
		GeneratedAssetWorkers:          generatedAssetWorkers,
		SpriteWorkers:                  spriteWorkers,
		StereoPreviewEyeSize:           stereoPreviewEyeSize,
		StereoPreviewCropDegrees:       stereoPreviewCropDegrees,
		StereoPreviewBacklog:           stereoPreviewBacklog,
		StereoPreviewWorkers:           stereoPreviewWorkers,
		SeekVideoWorkers:               seekVideoWorkers,
		PHashBackfillWorkers:           phashBackfillWorkers,
		PHashBackfillStreamingWorkers:  phashBackfillStreamingWorkers,
		PHashBackfillDiscoveryInterval: phashBackfillDiscoveryInterval,
		VRTagNames:                     vrTagNames,
		MetadataWorkers:                metadataWorkers,
		PeopleMetadataWorkers:          peopleMetadataWorkers,
		ImagePullWorkers:               imagePullWorkers,
		ExtensionRoot:                  extensionRoot,
		ExtensionCredentialBindings:    extensionCredentialBindings,
		PluginSources:                  pluginSources,
		MetadataImageRoot:              stringFromEnv("VELVET_METADATA_IMAGE_DIR", defaultMetadataImageRoot),
		MetadataImageImports:           metadataImageImports,
		MediaMD5Enabled:                mediaMD5Enabled,
		WritableMediaRoots:             valuesFromEnv("VELVET_WRITABLE_MEDIA_ROOTS"),
		SourceBrowseRoots:              valuesFromEnv("VELVET_SOURCE_BROWSE_ROOTS"),
		BackupRoot:                     stringFromEnv("VELVET_BACKUP_DIR", defaultBackupRoot),
		ManagedMediaRoot:               managedMediaRoot,
		BackupEncryptionKey:            backupKey,
		MetadataCredentialKey:          metadataCredentialKey,
		BootstrapDeviceToken:           stringFromEnv("VELVET_BOOTSTRAP_DEVICE_TOKEN", ""),
		BootstrapDeviceScopes:          valuesFromEnv("VELVET_BOOTSTRAP_DEVICE_TOKEN_SCOPES"),
		AutomationDeviceToken:          stringFromEnv("VELVET_AUTOMATION_DEVICE_TOKEN", ""),
		WebhookPathMappings:            webhookPathMappings,
		webhookPathMappingsVariable:    webhookPathMappingsVariable,
		LegacySourceBase:               stringFromEnv("VELVET_LEGACY_SOURCE_BASE", ""),
		ProtocolServiceToken:           stringFromEnv("VELVET_PROTOCOL_SERVICE_TOKEN", ""),
		DeviceCredentialKey:            deviceCredentialKey,
		DeviceOwnerRevalidationDays:    deviceOwnerRevalidationDays,
		ExternalPlaybackPublicOrigin:   stringFromEnv("VELVET_EXTERNAL_PLAYBACK_PUBLIC_ORIGIN", ""),
		OIDCIssuer:                     stringFromEnv("VELVET_OIDC_ISSUER", ""),
		OIDCClientID:                   stringFromEnv("VELVET_OIDC_CLIENT_ID", ""),
		OIDCLogoutClientID:             stringFromEnv("VELVET_OIDC_LOGOUT_CLIENT_ID", ""),
		OIDCAdditionalClients:          oidcAdditionalClients,
		DeploymentMode:                 strings.ToLower(stringFromEnv("VELVET_DEPLOYMENT_MODE", defaultDeploymentMode)),
		DeploymentID:                   stringFromEnv("VELVET_DEPLOYMENT_ID", ""),
		DemoDataRoot:                   stringFromEnv("VELVET_DEMO_DATA_ROOT", ""),
		DemoCorpusManifest:             stringFromEnv("VELVET_DEMO_CORPUS_MANIFEST", ""),
		DemoCorpusRoot:                 stringFromEnv("VELVET_DEMO_CORPUS_ROOT", ""),
		FaceInferenceSocket:            stringFromEnv("VELVET_FACE_INFERENCE_SOCKET", ""),
		FaceInferenceTimeout:           faceInferenceTimeout,
		FaceInferenceModelRoot:         stringFromEnv("VELVET_FACE_INFERENCE_MODEL_ROOT", defaultConfiguredFaceModelRoot),
		PersonalizationPIN:             personalizationPIN,
		WebGatewayPeers:                valuesFromEnv("VELVET_WEB_GATEWAY_PEERS"),
		RemoteTranscode:                remoteTranscode,
	}
	if err := config.loadPlaybackStall(); err != nil {
		return Config{}, err
	}

	if err := config.Validate(); err != nil {
		return Config{}, err
	}

	return config, nil
}

func (config Config) Validate() error {
	if err := config.AssetStorage.Validate(); err != nil {
		return fmt.Errorf("invalid managed asset storage configuration: check VELVET_ASSET_STORAGE and VELVET_S3_* settings")
	}
	if config.DeploymentMode == "demo" && config.AssetStorage.Bucket != "" {
		return fmt.Errorf("demo mode must not configure production S3 storage")
	}
	deploymentMode := config.DeploymentMode
	if deploymentMode == "" {
		deploymentMode = defaultDeploymentMode
	}
	if !oneOf(deploymentMode, "production", "demo") {
		return fmt.Errorf("VELVET_DEPLOYMENT_MODE must be production or demo")
	}
	if deploymentMode == "production" {
		if config.DeploymentID != "" || config.DemoDataRoot != "" || config.DemoCorpusManifest != "" || config.DemoCorpusRoot != "" {
			return fmt.Errorf("production mode must not configure demo identity or corpus fallbacks")
		}
	} else {
		if !safeDeploymentID(config.DeploymentID) {
			return fmt.Errorf("VELVET_DEPLOYMENT_ID must be a lowercase demo instance identifier")
		}
		if !absoluteCleanPath(config.DemoDataRoot) || !absoluteCleanPath(config.DemoCorpusManifest) ||
			!absoluteCleanPath(config.DemoCorpusRoot) {
			return fmt.Errorf("demo data, manifest, and corpus roots must be absolute paths")
		}
		if config.OIDCIssuer == "" || config.OIDCClientID == "" {
			return fmt.Errorf("demo mode requires a dedicated OIDC issuer and client ID")
		}
		if err := config.validateDemoIsolation(); err != nil {
			return err
		}
	}
	if strings.TrimSpace(config.HTTPAddress) == "" {
		return fmt.Errorf("VELVET_HTTP_ADDR must not be empty")
	}
	if config.ShutdownTimeout <= 0 {
		return fmt.Errorf("VELVET_SHUTDOWN_TIMEOUT must be greater than zero")
	}
	if config.AuditRetentionDays < 0 {
		return fmt.Errorf("VELVET_AUDIT_RETENTION_DAYS must be zero or greater")
	}
	if config.JobRetentionDays < 0 {
		return fmt.Errorf("VELVET_JOB_RETENTION_DAYS must be zero or greater")
	}
	if config.PerformanceRetentionDays < 0 || config.PerformanceRetentionDays > maxPerformanceRetentionDays {
		return fmt.Errorf("VELVET_PERFORMANCE_RETENTION_DAYS must be between 1 and %d", maxPerformanceRetentionDays)
	}
	if err := validateDatabase(config.DatabaseDriver, config.DatabaseDSN); err != nil {
		return err
	}
	expectedFaceModelRoot := filepath.Join(filepath.Clean(config.ManagedMediaRoot), "extension-models", "people-identification")
	if config.FaceInferenceModelRoot != "" && filepath.Clean(config.FaceInferenceModelRoot) != expectedFaceModelRoot {
		return fmt.Errorf("VELVET_FACE_INFERENCE_MODEL_ROOT must be the dedicated People Identification model directory")
	}
	if config.FaceInferenceSocket != "" && (!filepath.IsAbs(config.FaceInferenceSocket) ||
		config.FaceInferenceTimeout < time.Second || config.FaceInferenceTimeout > 5*time.Minute ||
		config.FaceInferenceModelRoot == "") {
		return fmt.Errorf("face inference requires an absolute socket, a 1s-5m timeout, and its dedicated model root")
	}
	if !oneOf(config.LogLevel, "debug", "info", "warn", "error") {
		return fmt.Errorf("VELVET_LOG_LEVEL must be debug, info, warn, or error")
	}
	if strings.TrimSpace(config.FFprobePath) != "" {
		if config.FFprobeConcurrency < 1 || config.FFprobeConcurrency > 16 {
			return fmt.Errorf("VELVET_FFPROBE_CONCURRENCY must be between 1 and 16")
		}
		if config.FFprobeTimeout <= 0 {
			return fmt.Errorf("VELVET_FFPROBE_TIMEOUT must be greater than zero")
		}
	}
	generatedAssetsConfigured := strings.TrimSpace(config.FFmpegPath) != "" ||
		strings.TrimSpace(config.GeneratedAssetRoot) != "" || config.GeneratedAssetTimeout != 0
	if generatedAssetsConfigured && (strings.TrimSpace(config.FFmpegPath) == "" ||
		strings.TrimSpace(config.GeneratedAssetRoot) == "" || strings.TrimSpace(config.RuntimeRoot) == "" ||
		strings.TrimSpace(config.PlaybackRuntimeRoot) == "" ||
		config.GeneratedAssetTimeout <= 0) {
		return fmt.Errorf("generated asset FFmpeg path, persistent directory, runtime directories, and positive timeout must be configured together")
	}
	if generatedAssetsConfigured && config.GeneratedAssetTimeout > maxGeneratedAssetTimeout {
		return fmt.Errorf("VELVET_GENERATED_ASSET_TIMEOUT must not exceed %s", maxGeneratedAssetTimeout)
	}
	if generatedAssetsConfigured && config.GeneratedSeekTimeout > maxGeneratedSeekTimeout {
		return fmt.Errorf("VELVET_GENERATED_SEEK_TIMEOUT must not exceed %s", maxGeneratedSeekTimeout)
	}
	if generatedAssetsConfigured && (config.GeneratedFingerprintTimeout <= 0 ||
		config.GeneratedFingerprintTimeout > maxGeneratedFingerprintTimeout) {
		return fmt.Errorf("VELVET_GENERATED_FINGERPRINT_TIMEOUT must be greater than zero and not exceed %s", maxGeneratedFingerprintTimeout)
	}
	if err := config.validateHardwareDecodeStallTimeout(generatedAssetsConfigured); err != nil {
		return err
	}
	if err := config.validatePlaybackStall(); err != nil {
		return err
	}
	if budget := config.FingerprintSlowSeekBudget; budget != 0 &&
		(budget < minFingerprintSlowSeekBudget || budget > maxFingerprintSlowSeekBudget) {
		return fmt.Errorf("VELVET_FINGERPRINT_SLOW_SEEK_BUDGET must be between %s and %s",
			minFingerprintSlowSeekBudget, maxFingerprintSlowSeekBudget)
	}
	if generatedAssetsConfigured && config.GeneratedTranscodeTimeout > maxGeneratedTranscodeTimeout {
		return fmt.Errorf("VELVET_GENERATED_TRANSCODE_TIMEOUT must not exceed %s", maxGeneratedTranscodeTimeout)
	}
	if config.BootstrapDeviceToken != "" && len(config.BootstrapDeviceToken) < 32 {
		return fmt.Errorf("VELVET_BOOTSTRAP_DEVICE_TOKEN must contain at least 32 characters")
	}
	for _, scope := range config.BootstrapDeviceScopes {
		if !oneOf(scope, "catalog:read", "catalog:write", "scan:trigger", "server:admin") {
			return fmt.Errorf("VELVET_BOOTSTRAP_DEVICE_TOKEN_SCOPES may contain only catalog:read, catalog:write, scan:trigger, or server:admin")
		}
	}
	if config.BootstrapDeviceToken == "" && len(config.BootstrapDeviceScopes) != 0 {
		return fmt.Errorf("VELVET_BOOTSTRAP_DEVICE_TOKEN_SCOPES requires VELVET_BOOTSTRAP_DEVICE_TOKEN")
	}
	if config.ProtocolServiceToken != "" && len(config.ProtocolServiceToken) < 32 {
		return fmt.Errorf("VELVET_PROTOCOL_SERVICE_TOKEN must contain at least 32 characters")
	}
	if config.AutomationDeviceToken != "" && len(config.AutomationDeviceToken) < 32 {
		return fmt.Errorf("VELVET_AUTOMATION_DEVICE_TOKEN must contain at least 32 characters")
	}
	// Zero (a Config built in code) takes the default.
	if config.DeviceOwnerRevalidationDays < 0 || config.DeviceOwnerRevalidationDays > 365 {
		return fmt.Errorf("VELVET_DEVICE_OWNER_REVALIDATE_DAYS must be from 1 to 365")
	}
	if config.LegacySourceBase != "" && !filepath.IsAbs(config.LegacySourceBase) {
		return fmt.Errorf("VELVET_LEGACY_SOURCE_BASE must be an absolute path")
	}
	for _, mapping := range config.WebhookPathMappings {
		parts := strings.SplitN(mapping, "=", 2)
		if len(parts) != 2 || !filepath.IsAbs(strings.TrimSpace(parts[0])) || !filepath.IsAbs(strings.TrimSpace(parts[1])) {
			return fmt.Errorf("%s entries must use absolute source=destination paths",
				firstNonEmpty(config.webhookPathMappingsVariable, webhookPathMappingsVariable))
		}
	}
	if (config.OIDCIssuer == "") != (config.OIDCClientID == "") {
		return fmt.Errorf("VELVET_OIDC_ISSUER and VELVET_OIDC_CLIENT_ID must be configured together")
	}
	if config.OIDCLogoutClientID != "" && config.OIDCIssuer == "" {
		return fmt.Errorf("VELVET_OIDC_LOGOUT_CLIENT_ID requires VELVET_OIDC_ISSUER")
	}
	if config.ExternalPlaybackPublicOrigin != "" {
		origin, err := url.Parse(config.ExternalPlaybackPublicOrigin)
		if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
			(origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" {
			return fmt.Errorf("VELVET_EXTERNAL_PLAYBACK_PUBLIC_ORIGIN requires an HTTPS origin without credentials, path, query or fragment")
		}
	}
	if config.OIDCIssuer != "" && !secureOIDCIssuer(config.OIDCIssuer) {
		return fmt.Errorf("VELVET_OIDC_ISSUER must use https (loopback http is allowed for local development)")
	}
	if len(config.OIDCAdditionalClients) > 16 {
		return fmt.Errorf("VELVET_OIDC_ADDITIONAL_CLIENTS must contain at most 16 entries")
	}
	if len(config.OIDCAdditionalClients) > 0 && config.OIDCIssuer == "" {
		return fmt.Errorf("VELVET_OIDC_ADDITIONAL_CLIENTS requires the primary OIDC issuer and client ID")
	}
	seenOIDCClients := map[OIDCClient]bool{{Issuer: config.OIDCIssuer, ClientID: config.OIDCClientID}: true}
	for _, client := range config.OIDCAdditionalClients {
		if !secureOIDCIssuer(client.Issuer) || strings.TrimSpace(client.ClientID) == "" || client.ClientID != strings.TrimSpace(client.ClientID) || client.Issuer != strings.TrimSpace(client.Issuer) {
			return fmt.Errorf("VELVET_OIDC_ADDITIONAL_CLIENTS requires secure issuers and nonempty client IDs without surrounding whitespace")
		}
		if seenOIDCClients[client] {
			return fmt.Errorf("VELVET_OIDC_ADDITIONAL_CLIENTS contains a duplicate issuer/client pair")
		}
		seenOIDCClients[client] = true
	}
	for _, root := range config.WritableMediaRoots {
		if !filepath.IsAbs(filepath.Clean(root)) {
			return fmt.Errorf("VELVET_WRITABLE_MEDIA_ROOTS must contain only absolute paths")
		}
	}
	for _, root := range config.SourceBrowseRoots {
		if !filepath.IsAbs(filepath.Clean(root)) {
			return fmt.Errorf("VELVET_SOURCE_BROWSE_ROOTS must contain only absolute paths")
		}
	}
	if len(config.SourceBrowseRoots) > 32 {
		return fmt.Errorf("VELVET_SOURCE_BROWSE_ROOTS may contain at most 32 paths")
	}
	if config.MetadataImageImports && !pathWithinAnyRoot(config.MetadataImageRoot, config.WritableMediaRoots) {
		return fmt.Errorf("VELVET_METADATA_IMAGE_DIR must be inside VELVET_WRITABLE_MEDIA_ROOTS when image imports are enabled")
	}
	if config.BackupRoot != "" && !filepath.IsAbs(filepath.Clean(config.BackupRoot)) {
		return fmt.Errorf("VELVET_BACKUP_DIR must be an absolute path")
	}
	if config.ManagedMediaRoot != "" && !filepath.IsAbs(filepath.Clean(config.ManagedMediaRoot)) {
		return fmt.Errorf("VELVET_MANAGED_MEDIA_ROOT must be an absolute path")
	}
	if _, err := extensionbroker.NewEnvironmentCredentialStore(config.ExtensionCredentialBindings); err != nil {
		return fmt.Errorf("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON is invalid: %w", err)
	}
	if _, err := gatewaypeer.Parse(config.WebGatewayPeers, nil); err != nil {
		return fmt.Errorf("VELVET_WEB_GATEWAY_PEERS is invalid: %w", err)
	}
	if err := config.RemoteTranscode.Validate(); err != nil {
		return err
	}
	return nil
}

func (config Config) validateDemoIsolation() error {
	root := filepath.Clean(config.DemoDataRoot)
	if !DemoDatabaseDSN(root, config.DatabaseDSN) {
		return fmt.Errorf("demo mode requires its dedicated PostgreSQL database %q, reached only through the socket directory %s",
			DemoDatabaseName, filepath.Join(root, DemoDatabaseSocketDir))
	}
	if filepath.Clean(config.GeneratedAssetRoot) != filepath.Join(root, "generated") ||
		filepath.Clean(config.ExtensionRoot) != filepath.Join(root, "extensions") ||
		filepath.Clean(config.BackupRoot) != filepath.Join(root, "backups") ||
		filepath.Clean(config.ManagedMediaRoot) != filepath.Join(root, "velvet") ||
		len(config.WritableMediaRoots) != 1 || filepath.Clean(config.WritableMediaRoots[0]) != filepath.Join(root, "velvet") {
		return fmt.Errorf("demo mutable storage must stay inside VELVET_DEMO_DATA_ROOT")
	}
	if pathWithinAnyRoot(config.DemoCorpusRoot, []string{root}) ||
		pathWithinAnyRoot(config.DemoCorpusManifest, []string{root}) {
		return fmt.Errorf("demo corpus and rights manifest must be outside the mutable demo data root")
	}
	if config.MetadataImageImports || len(config.BackupEncryptionKey) != 0 || len(config.MetadataCredentialKey) != 0 || config.BootstrapDeviceToken != "" ||
		len(config.BootstrapDeviceScopes) != 0 || config.ProtocolServiceToken != "" || config.AutomationDeviceToken != "" ||
		len(config.WebhookPathMappings) != 0 || config.FaceInferenceSocket != "" || len(config.DeviceCredentialKey) != 0 ||
		config.RemoteTranscode.Enabled() {
		return fmt.Errorf("demo mode rejects production-capable imports, shared secrets, and protocol credentials")
	}
	return nil
}

func safeDeploymentID(value string) bool {
	if len(value) < 1 || len(value) > 80 {
		return false
	}
	for index, character := range value {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' ||
			character == '-' && index > 0 && index < len(value)-1 {
			continue
		}
		return false
	}
	return true
}

func absoluteCleanPath(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && filepath.IsAbs(filepath.Clean(value))
}

func secretKeyFromEnv(name string) ([]byte, error) {
	value := stringFromEnv(name, "")
	if value == "" {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		return nil, fmt.Errorf("%s must be a base64-encoded 32-byte key", name)
	}
	return decoded, nil
}

// maxPersonalizationPINFile bounds the secret file; a PIN is at most 64
// characters, so anything near this size is not a PIN file.
const maxPersonalizationPINFile = 4 << 10

// personalizationPINFromEnv reads the personalization PIN from
// VELVET_PERSONALIZATION_PIN or from the file VELVET_PERSONALIZATION_PIN_FILE
// names (for example a mounted container secret, which child processes never
// see in their environment). Setting both is a configuration error, as is an
// empty or oversized file. Neither set means no PIN. Errors never repeat the
// value. The variable is removed from the process environment once read, so
// no child process (ffprobe, FFmpeg, plugins) inherits it.
func personalizationPINFromEnv() (personalizationpin.PIN, error) {
	value := stringFromEnv("VELVET_PERSONALIZATION_PIN", "")
	if err := os.Unsetenv("VELVET_PERSONALIZATION_PIN"); err != nil {
		return personalizationpin.PIN{}, fmt.Errorf("remove VELVET_PERSONALIZATION_PIN from the environment: %w", err)
	}
	path := stringFromEnv("VELVET_PERSONALIZATION_PIN_FILE", "")
	switch {
	case value != "" && path != "":
		return personalizationpin.PIN{}, fmt.Errorf("set only one of VELVET_PERSONALIZATION_PIN and VELVET_PERSONALIZATION_PIN_FILE")
	case value != "":
		pin, err := personalizationpin.New(value)
		if err != nil {
			return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN is invalid: %w", err)
		}
		return pin, nil
	case path != "":
		return personalizationPINFromFile(path)
	}
	return personalizationpin.PIN{}, nil
}

func personalizationPINFromFile(path string) (personalizationpin.PIN, error) {
	if !filepath.IsAbs(path) {
		return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN_FILE must be an absolute path")
	}
	file, err := os.Open(path)
	if err != nil {
		return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN_FILE could not be opened: %w", err)
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxPersonalizationPINFile+1))
	defer clear(contents)
	if err != nil {
		return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN_FILE could not be read")
	}
	if len(contents) > maxPersonalizationPINFile {
		return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN_FILE must not exceed 4 KiB")
	}
	if strings.TrimSpace(string(contents)) == "" {
		return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN_FILE is empty")
	}
	pin, err := personalizationpin.New(string(contents))
	if err != nil {
		return personalizationpin.PIN{}, fmt.Errorf("VELVET_PERSONALIZATION_PIN_FILE is invalid: %w", err)
	}
	return pin, nil
}

func pathWithinAnyRoot(value string, roots []string) bool {
	value = filepath.Clean(strings.TrimSpace(value))
	if !filepath.IsAbs(value) {
		return false
	}
	for _, root := range roots {
		root = filepath.Clean(root)
		relative, err := filepath.Rel(root, value)
		if err == nil && (relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

func secureOIDCIssuer(value string) bool {
	issuer, err := url.Parse(value)
	if err != nil || issuer.Host == "" || issuer.User != nil {
		return false
	}
	if issuer.Scheme == "https" {
		return true
	}
	if issuer.Scheme != "http" {
		return false
	}
	host := issuer.Hostname()
	return host == "localhost" || net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()
}

func intFromEnv(name string, fallback int) (int, error) {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer: %w", name, err)
	}
	return parsed, nil
}

// switchFromEnv reads an explicit on/off operator switch.
func switchFromEnv(name string, fallback bool) (bool, error) {
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("%s must be on or off", name)
}

// hardwareDevicesFromEnv reads the explicit device selection:
// VELVET_HARDWARE_DEVICES, a list of "backend" or "backend:selector"
// (nvidia, vaapi, qsv, videotoolbox, amf, v4l2m2m), and
// VELVET_BACKGROUND_HARDWARE_DEVICE, one such device or "software". A
// pinned device must be one the list allows.
func hardwareDevicesFromEnv() ([]hwgraph.DeviceSelector, hwgraph.DeviceSelector, error) {
	devices, err := hwgraph.ParseDeviceSelectors(valuesFromEnv("VELVET_HARDWARE_DEVICES"))
	if err != nil {
		return nil, hwgraph.DeviceSelector{}, fmt.Errorf("VELVET_HARDWARE_DEVICES: %w", err)
	}
	for _, device := range devices {
		if device.Backend == hwgraph.Software {
			return nil, hwgraph.DeviceSelector{}, fmt.Errorf("VELVET_HARDWARE_DEVICES lists GPU devices; software is always available")
		}
	}
	var background hwgraph.DeviceSelector
	if value := stringFromEnv("VELVET_BACKGROUND_HARDWARE_DEVICE", ""); value != "" {
		background, err = hwgraph.ParseDeviceSelector(value)
		if err != nil {
			return nil, hwgraph.DeviceSelector{}, fmt.Errorf("VELVET_BACKGROUND_HARDWARE_DEVICE: %w", err)
		}
		// Selectors compare as written: config loading reads no hardware, so
		// a render node and a pci: key of one GPU do not match here.
		overlaps := len(devices) == 0 || background.Backend == hwgraph.Software
		for _, device := range devices {
			overlaps = overlaps || (device.Backend == background.Backend && sameDeviceSelector(device.Selector,
				background.Selector))
		}
		if !overlaps {
			return nil, hwgraph.DeviceSelector{}, fmt.Errorf("VELVET_BACKGROUND_HARDWARE_DEVICE %s is not in VELVET_HARDWARE_DEVICES; "+
				"name the device with the same selector form in both", background)
		}
	}
	return devices, background, nil
}

// sameDeviceSelector reports whether two selectors of one backend overlap as
// written: either is empty, they are equal, or one is a pci: address and the
// other that address with its IDs.
func sameDeviceSelector(left, right string) bool {
	return left == "" || right == "" || left == right ||
		(strings.HasPrefix(left, "pci:") && strings.HasPrefix(right, left+"/")) ||
		(strings.HasPrefix(right, "pci:") && strings.HasPrefix(left, right+"/"))
}

const (
	webhookPathMappingsVariable = "VELVET_WEBHOOK_PATH_MAPPINGS"
	// legacyWebhookPathMappingsVariable is read until it is removed.
	legacyWebhookPathMappingsVariable = "VELVET_WHISPARR_PATH_MAPPINGS"
)

// webhookPathMappingsFromEnv reads the webhook path mappings, falling back
// to the deprecated variable.
func webhookPathMappingsFromEnv() ([]string, string) {
	mappings := valuesFromEnv(webhookPathMappingsVariable)
	legacy := valuesFromEnv(legacyWebhookPathMappingsVariable)
	if legacy == nil {
		return mappings, webhookPathMappingsVariable
	}
	if mappings != nil {
		slog.Warn("Deprecated setting ignored.", "variable", legacyWebhookPathMappingsVariable,
			"replacement", webhookPathMappingsVariable)
		return mappings, webhookPathMappingsVariable
	}
	slog.Warn("Deprecated setting.", "variable", legacyWebhookPathMappingsVariable,
		"replacement", webhookPathMappingsVariable)
	return legacy, legacyWebhookPathMappingsVariable
}

func stringFromEnv(name, fallback string) string {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback
	}
	return strings.TrimSpace(value)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func boolFromEnv(name string, fallback bool) (bool, error) {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return false, fmt.Errorf("%s must be a valid boolean: %w", name, err)
	}
	return parsed, nil
}

func valuesFromEnv(name string) []string {
	value := stringFromEnv(name, "")
	if value == "" {
		return nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' })
	result := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" && !seen[part] {
			seen[part] = true
			result = append(result, part)
		}
	}
	return result
}

func extensionCredentialBindingsFromEnv() ([]extensionbroker.EnvironmentCredentialBinding, error) {
	value := stringFromEnv("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON", "")
	if value == "" {
		return nil, nil
	}
	if len(value) > 64<<10 {
		return nil, fmt.Errorf("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON must not exceed 64 KiB")
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	var bindings []extensionbroker.EnvironmentCredentialBinding
	if err := decoder.Decode(&bindings); err != nil {
		return nil, fmt.Errorf("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON must be a JSON array of credential references: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON must contain one JSON value")
	}
	if _, err := extensionbroker.NewEnvironmentCredentialStore(bindings); err != nil {
		return nil, fmt.Errorf("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON is invalid: %w", err)
	}
	return bindings, nil
}

// validateHardwareDecodeStallTimeout keeps the stall timeout in range and,
// with generated assets configured, below the fingerprint budget and the
// seek timeout: a stall timer that outlasts the job's own deadline would
// never fire while the job could still redo the decode in software. Zero is
// DefaultHardwareDecodeStallTimeout, and a zero seek timeout is its default.
func (config Config) validateHardwareDecodeStallTimeout(generatedAssetsConfigured bool) error {
	stall := config.HardwareDecodeStallTimeout
	if stall == 0 {
		stall = DefaultHardwareDecodeStallTimeout
	}
	if stall < minHardwareDecodeStallTimeout || stall > maxHardwareDecodeStallTimeout {
		return fmt.Errorf("VELVET_HARDWARE_DECODE_STALL_TIMEOUT must be between %s and %s",
			minHardwareDecodeStallTimeout, maxHardwareDecodeStallTimeout)
	}
	if !generatedAssetsConfigured {
		return nil
	}
	seek := config.GeneratedSeekTimeout
	if seek <= 0 {
		seek = defaultGeneratedSeekTimeout
	}
	if stall >= config.GeneratedFingerprintTimeout || stall >= seek {
		return fmt.Errorf("VELVET_HARDWARE_DECODE_STALL_TIMEOUT (%s) must be shorter than "+
			"VELVET_GENERATED_FINGERPRINT_TIMEOUT (%s) and VELVET_GENERATED_SEEK_TIMEOUT (%s)",
			stall, config.GeneratedFingerprintTimeout, seek)
	}
	return nil
}

func durationFromEnv(name string, fallback time.Duration) (time.Duration, error) {
	value, ok := os.LookupEnv(name)
	if !ok {
		return fallback, nil
	}
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid duration: %w", name, err)
	}
	return duration, nil
}

func oneOf(value string, allowed ...string) bool {
	for _, candidate := range allowed {
		if value == candidate {
			return true
		}
	}
	return false
}

// pluginSourcesFromEnv reads the plugin source policy once at startup.
func pluginSourcesFromEnv() (pluginsources.Config, error) {
	flag := os.Getenv("VELVET_PLUGIN_ALLOW_LOOPBACK_HTTP")
	if flag != "" && flag != "true" && flag != "false" {
		return pluginsources.Config{}, fmt.Errorf("VELVET_PLUGIN_ALLOW_LOOPBACK_HTTP must be true or false")
	}
	policy := pluginsources.Config{OfficialURL: os.Getenv("VELVET_PLUGIN_OFFICIAL_SOURCE_URL"), AllowLoopbackHTTP: flag == "true"}
	if policy.OfficialURL == "" {
		policy.OfficialURL = pluginsources.DefaultOfficialURL
	}
	if err := policy.ValidateURL(policy.OfficialURL); err != nil {
		return pluginsources.Config{}, fmt.Errorf("VELVET_PLUGIN_OFFICIAL_SOURCE_URL must be HTTPS with a public address, or explicitly permitted loopback HTTP: %w", err)
	}
	// The bundle directory may be absent; the catalog then offers no bundled source.
	policy.BundledDir = os.Getenv("VELVET_BUNDLED_PLUGINS_DIR")
	if policy.BundledDir != "" && !filepath.IsAbs(policy.BundledDir) {
		return pluginsources.Config{}, fmt.Errorf("VELVET_BUNDLED_PLUGINS_DIR must be an absolute path")
	}
	// Installed plugins follow newer bundled versions unless turned off.
	switch autoUpgrade := os.Getenv("VELVET_PLUGIN_AUTO_UPGRADE_BUNDLED"); autoUpgrade {
	case "", "true":
		policy.AutoUpgradeBundled = true
	case "false":
		policy.AutoUpgradeBundled = false
	default:
		return pluginsources.Config{}, fmt.Errorf("VELVET_PLUGIN_AUTO_UPGRADE_BUNDLED must be true or false")
	}
	return policy, nil
}
