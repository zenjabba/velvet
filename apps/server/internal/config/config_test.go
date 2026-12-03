package config

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
)

func TestDefaultConfigIsValid(t *testing.T) {
	config := Config{
		HTTPAddress:                 defaultHTTPAddress,
		ShutdownTimeout:             defaultShutdown,
		DatabaseDriver:              defaultDatabaseDriver,
		DatabaseDSN:                 defaultDatabaseDSN,
		LogLevel:                    defaultLogLevel,
		FFprobePath:                 defaultFFprobePath,
		FFprobeConcurrency:          defaultFFprobeWorkers,
		FFprobeTimeout:              defaultFFprobeTimeout,
		FFmpegPath:                  defaultFFmpegPath,
		GeneratedAssetRoot:          defaultGeneratedAssetRoot,
		RuntimeRoot:                 t.TempDir(),
		PlaybackRuntimeRoot:         t.TempDir(),
		GeneratedAssetTimeout:       defaultGeneratedAssetTimeout,
		BackgroundStallPercent:      20,
		BackgroundMemoryPercent:     90,
		GeneratedFingerprintTimeout: defaultGeneratedFingerprintTimeout,
		GeneratedTranscodeTimeout:   defaultGeneratedTranscodeTimeout,
		ExtensionRoot:               defaultExtensionRoot,
		BackupRoot:                  defaultBackupRoot,
		ManagedMediaRoot:            defaultManagedMediaRoot,
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}
}

func TestAuditRetentionConfiguration(t *testing.T) {
	configuration, err := Load()
	if err != nil {
		t.Fatalf("load default configuration: %v", err)
	}
	if configuration.AuditRetentionDays != defaultAuditRetentionDays {
		t.Fatalf("default audit retention = %d, want %d", configuration.AuditRetentionDays, defaultAuditRetentionDays)
	}
	t.Setenv("VELVET_AUDIT_RETENTION_DAYS", "0")
	configuration, err = Load()
	if err != nil || configuration.AuditRetentionDays != 0 {
		t.Fatalf("disabled audit retention = %d, %v", configuration.AuditRetentionDays, err)
	}
	t.Setenv("VELVET_AUDIT_RETENTION_DAYS", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("negative audit retention was accepted")
	}
}

func TestPerformanceJourneyConfiguration(t *testing.T) {
	configuration, err := Load()
	if err != nil {
		t.Fatalf("load default configuration: %v", err)
	}
	if !configuration.PerformanceJourneys || configuration.PerformanceRetentionDays != DefaultPerformanceRetentionDays {
		t.Fatalf("default performance journeys = %v/%d", configuration.PerformanceJourneys, configuration.PerformanceRetentionDays)
	}
	t.Setenv("VELVET_PERFORMANCE_JOURNEYS", "off")
	t.Setenv("VELVET_PERFORMANCE_RETENTION_DAYS", "7")
	configuration, err = Load()
	if err != nil || configuration.PerformanceJourneys || configuration.PerformanceRetentionDays != 7 {
		t.Fatalf("configured performance journeys = %v/%d, %v", configuration.PerformanceJourneys,
			configuration.PerformanceRetentionDays, err)
	}
	for _, value := range []string{"true", "1", "enabled"} {
		t.Setenv("VELVET_PERFORMANCE_JOURNEYS", value)
		if _, err := Load(); err == nil {
			t.Fatalf("VELVET_PERFORMANCE_JOURNEYS=%q accepted; only on/off are valid", value)
		}
	}
	t.Setenv("VELVET_PERFORMANCE_JOURNEYS", "on")
	for _, value := range []string{"0", "-1", "366", "thirty"} {
		t.Setenv("VELVET_PERFORMANCE_RETENTION_DAYS", value)
		if _, err := Load(); err == nil {
			t.Fatalf("VELVET_PERFORMANCE_RETENTION_DAYS=%q accepted", value)
		}
	}
}

func TestPProfConfiguration(t *testing.T) {
	configuration, err := Load()
	if err != nil || configuration.PProf {
		t.Fatalf("pprof must default off: %v %v", configuration.PProf, err)
	}
	t.Setenv("VELVET_PPROF", "on")
	if configuration, err = Load(); err != nil || !configuration.PProf {
		t.Fatalf("VELVET_PPROF=on = %v, %v", configuration.PProf, err)
	}
	t.Setenv("VELVET_PPROF", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("VELVET_PPROF accepted a value other than on/off")
	}
}

func TestAutomationWebhookConfiguration(t *testing.T) {
	t.Setenv("VELVET_AUTOMATION_DEVICE_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("VELVET_WEBHOOK_PATH_MAPPINGS", "/downloads=/media,/incoming=/archive")
	configuration, err := Load()
	if err != nil {
		t.Fatalf("load automation configuration: %v", err)
	}
	if configuration.AutomationDeviceToken == "" || len(configuration.WebhookPathMappings) != 2 {
		t.Fatalf("automation configuration was not loaded: %#v", configuration.WebhookPathMappings)
	}
}

func TestWebhookPathMappingsFallBackToDeprecatedVariable(t *testing.T) {
	t.Setenv("VELVET_WHISPARR_PATH_MAPPINGS", "/downloads=/media")
	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(configuration.WebhookPathMappings) != 1 || configuration.WebhookPathMappings[0] != "/downloads=/media" {
		t.Fatalf("deprecated mappings were not read: %#v", configuration.WebhookPathMappings)
	}
	t.Setenv("VELVET_WEBHOOK_PATH_MAPPINGS", "/incoming=/archive")
	if configuration, err = Load(); err != nil {
		t.Fatal(err)
	}
	if len(configuration.WebhookPathMappings) != 1 || configuration.WebhookPathMappings[0] != "/incoming=/archive" {
		t.Fatalf("new mappings did not win: %#v", configuration.WebhookPathMappings)
	}
}

func TestExternalPlaybackPublicOriginRequiresHTTPSOrigin(t *testing.T) {
	for _, value := range []string{"http://velvet.example", "https://secret@velvet.example", "https://velvet.example/path", "https://velvet.example?token=secret", "https://velvet.example#fragment"} {
		t.Setenv("VELVET_EXTERNAL_PLAYBACK_PUBLIC_ORIGIN", value)
		if _, err := Load(); err == nil {
			t.Fatalf("unsafe external origin accepted: %q", value)
		}
	}
	t.Setenv("VELVET_EXTERNAL_PLAYBACK_PUBLIC_ORIGIN", "https://velvet.example")
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
}

func TestAutomationWebhookConfigurationRejectsInvalidValues(t *testing.T) {
	t.Setenv("VELVET_AUTOMATION_DEVICE_TOKEN", "short")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AUTOMATION_DEVICE_TOKEN") {
		t.Fatalf("expected short automation token error, got %v", err)
	}
	t.Setenv("VELVET_AUTOMATION_DEVICE_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("VELVET_WEBHOOK_PATH_MAPPINGS", "relative=/media")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "WEBHOOK_PATH_MAPPINGS") {
		t.Fatalf("expected invalid path mapping error, got %v", err)
	}
	t.Setenv("VELVET_WEBHOOK_PATH_MAPPINGS", "")
	t.Setenv("VELVET_WHISPARR_PATH_MAPPINGS", "relative=/media")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "WHISPARR_PATH_MAPPINGS") {
		t.Fatalf("expected the deprecated variable named, got %v", err)
	}
}

func TestPlaybackRuntimeDefaultsToPersistentGeneratedAssetStorage(t *testing.T) {
	generatedRoot := filepath.Join(t.TempDir(), "generated")
	t.Setenv("VELVET_GENERATED_ASSET_DIR", generatedRoot)
	previous, present := os.LookupEnv("VELVET_PLAYBACK_RUNTIME_DIR")
	if err := os.Unsetenv("VELVET_PLAYBACK_RUNTIME_DIR"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("VELVET_PLAYBACK_RUNTIME_DIR", previous)
		} else {
			_ = os.Unsetenv("VELVET_PLAYBACK_RUNTIME_DIR")
		}
	})

	configuration, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	expected := filepath.Join(generatedRoot, ".playback-runtime")
	if configuration.PlaybackRuntimeRoot != expected {
		t.Fatalf("playback staging must use persistent storage: got %q, want %q",
			configuration.PlaybackRuntimeRoot, expected)
	}
}

func TestLoadFromEnvironment(t *testing.T) {
	t.Setenv("VELVET_HTTP_ADDR", "127.0.0.1:9090")
	t.Setenv("VELVET_SHUTDOWN_TIMEOUT", "25s")
	t.Setenv("VELVET_DATABASE_DRIVER", "POSTGRES")
	t.Setenv("VELVET_DATABASE_DSN", "postgres://velvet@example/velvet")
	t.Setenv("VELVET_LOG_LEVEL", "WARN")
	t.Setenv("VELVET_FFPROBE_PATH", "/opt/velvet/ffprobe")
	t.Setenv("VELVET_FFPROBE_CONCURRENCY", "4")
	t.Setenv("VELVET_FFPROBE_TIMEOUT", "45s")
	t.Setenv("VELVET_FFMPEG_PATH", "/opt/velvet/ffmpeg")
	t.Setenv("VELVET_GENERATED_ASSET_DIR", "/var/lib/velvet/generated")
	t.Setenv("VELVET_RUNTIME_DIR", "/run/velvet")
	t.Setenv("VELVET_PLAYBACK_RUNTIME_DIR", "/var/lib/velvet/playback-runtime")
	t.Setenv("VELVET_GENERATED_ASSET_TIMEOUT", "20s")
	t.Setenv("VELVET_GENERATED_FINGERPRINT_TIMEOUT", "12m")
	t.Setenv("VELVET_GENERATED_TRANSCODE_TIMEOUT", "8h")
	t.Setenv("VELVET_EXTENSION_DIR", "/var/lib/velvet/extensions")
	t.Setenv("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON", `[{"extensionId":"app.velvet.metadata.tmdb","handle":"provider-api","envReference":"VELVET_PLUGIN_CREDENTIAL_TMDB","headerName":"Authorization","prefix":"Bearer "}]`)
	t.Setenv("VELVET_BACKUP_DIR", "/var/lib/velvet/backups")
	t.Setenv("VELVET_MANAGED_MEDIA_ROOT", "/data/velvet")
	t.Setenv("VELVET_BACKUP_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	t.Setenv("VELVET_METADATA_CREDENTIAL_KEY", base64.StdEncoding.EncodeToString([]byte("abcdef0123456789abcdef0123456789")))
	t.Setenv("VELVET_WRITABLE_MEDIA_ROOTS", "/data/velvet")
	t.Setenv("VELVET_SOURCE_BROWSE_ROOTS", "/media,/archive")
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN_SCOPES", "catalog:read,catalog:write")
	t.Setenv("VELVET_OIDC_ISSUER", "https://identity.example.test")
	t.Setenv("VELVET_OIDC_CLIENT_ID", "velvet-native")
	t.Setenv("VELVET_DEPLOYMENT_MODE", "production")
	t.Setenv("VELVET_FACE_INFERENCE_SOCKET", "/run/velvet/face-inference.sock")
	t.Setenv("VELVET_FACE_INFERENCE_TIMEOUT", "45s")
	t.Setenv("VELVET_MEDIA_MD5_ENABLED", "true")

	config, err := Load()
	if err != nil {
		t.Fatalf("Load() returned an error: %v", err)
	}

	if config.HTTPAddress != "127.0.0.1:9090" {
		t.Fatalf("unexpected HTTP address: %q", config.HTTPAddress)
	}
	if config.ShutdownTimeout != 25*time.Second {
		t.Fatalf("unexpected shutdown timeout: %v", config.ShutdownTimeout)
	}
	if config.DatabaseDriver != "postgres" {
		t.Fatalf("unexpected database driver: %q", config.DatabaseDriver)
	}
	if config.LogLevel != "warn" {
		t.Fatalf("unexpected log level: %q", config.LogLevel)
	}
	if config.FFprobePath != "/opt/velvet/ffprobe" || config.FFprobeConcurrency != 4 || config.FFprobeTimeout != 45*time.Second {
		t.Fatalf("unexpected FFprobe configuration: %#v", config)
	}
	if !config.MediaMD5Enabled {
		t.Fatal("optional media MD5 compatibility setting was not loaded")
	}
	if config.FFmpegPath != "/opt/velvet/ffmpeg" || config.GeneratedAssetRoot != "/var/lib/velvet/generated" ||
		config.RuntimeRoot != "/run/velvet" || config.PlaybackRuntimeRoot != "/var/lib/velvet/playback-runtime" ||
		config.GeneratedAssetTimeout != 20*time.Second || config.GeneratedFingerprintTimeout != 12*time.Minute ||
		config.GeneratedSeekTimeout != defaultGeneratedSeekTimeout ||
		config.GeneratedTranscodeTimeout != 8*time.Hour ||
		config.ExtensionRoot != "/var/lib/velvet/extensions" {
		t.Fatalf("unexpected generated asset configuration: %#v", config)
	}
	if len(config.ExtensionCredentialBindings) != 1 || config.ExtensionCredentialBindings[0].Handle != "provider-api" ||
		config.ExtensionCredentialBindings[0].EnvReference != "VELVET_PLUGIN_CREDENTIAL_TMDB" {
		t.Fatalf("unexpected extension credential bindings: %#v", config.ExtensionCredentialBindings)
	}
	if config.BootstrapDeviceToken != "0123456789abcdef0123456789abcdef" {
		t.Fatal("bootstrap device token was not loaded")
	}
	if len(config.BootstrapDeviceScopes) != 2 || config.BootstrapDeviceScopes[0] != "catalog:read" ||
		config.BootstrapDeviceScopes[1] != "catalog:write" {
		t.Fatalf("bootstrap device scopes were not loaded: %#v", config.BootstrapDeviceScopes)
	}
	if config.OIDCIssuer != "https://identity.example.test" || config.OIDCClientID != "velvet-native" {
		t.Fatalf("OIDC configuration was not loaded: %#v", config)
	}
	if config.DeploymentMode != "production" {
		t.Fatalf("unexpected deployment mode: %q", config.DeploymentMode)
	}
	if config.FaceInferenceSocket != "/run/velvet/face-inference.sock" || config.FaceInferenceTimeout != 45*time.Second ||
		config.FaceInferenceModelRoot != defaultFaceInferenceModelRoot {
		t.Fatalf("unexpected face inference configuration: %#v", config)
	}
	if len(config.WritableMediaRoots) != 1 || config.WritableMediaRoots[0] != "/data/velvet" {
		t.Fatalf("writable media roots were not loaded: %#v", config.WritableMediaRoots)
	}
	if len(config.SourceBrowseRoots) != 2 || config.SourceBrowseRoots[0] != "/media" || config.SourceBrowseRoots[1] != "/archive" {
		t.Fatalf("source browse roots were not loaded: %#v", config.SourceBrowseRoots)
	}
	if config.BackupRoot != "/var/lib/velvet/backups" || config.ManagedMediaRoot != "/data/velvet" ||
		len(config.BackupEncryptionKey) != 32 || len(config.MetadataCredentialKey) != 32 {
		t.Fatalf("backup configuration was not loaded: %#v", config)
	}
}

func TestSourceBrowseRootsAreAbsoluteAndBounded(t *testing.T) {
	t.Setenv("VELVET_SOURCE_BROWSE_ROOTS", "relative")
	if _, err := Load(); err == nil {
		t.Fatal("relative source browse root accepted")
	}

	roots := make([]string, 33)
	for index := range roots {
		roots[index] = filepath.Join("/media", string(rune('a'+index)))
	}
	t.Setenv("VELVET_SOURCE_BROWSE_ROOTS", strings.Join(roots, ","))
	if _, err := Load(); err == nil {
		t.Fatal("unbounded source browse roots accepted")
	}
}

func TestFaceInferenceRequiresAbsoluteSocketAndBoundedTimeout(t *testing.T) {
	config := Config{HTTPAddress: defaultHTTPAddress, ShutdownTimeout: defaultShutdown,
		DatabaseDriver: defaultDatabaseDriver, DatabaseDSN: defaultDatabaseDSN, LogLevel: defaultLogLevel,
		FFprobePath: defaultFFprobePath, FFprobeConcurrency: defaultFFprobeWorkers, FFprobeTimeout: defaultFFprobeTimeout,
		FaceInferenceSocket: "relative.sock", FaceInferenceTimeout: defaultFaceInferenceTimeout}
	if err := config.Validate(); err == nil {
		t.Fatal("relative inference socket accepted")
	}
	config.FaceInferenceSocket = "/run/velvet/face.sock"
	config.FaceInferenceTimeout = 6 * time.Minute
	if err := config.Validate(); err == nil {
		t.Fatal("unbounded inference timeout accepted")
	}
}

func TestFaceInferenceModelRootCannotOverlapManagedData(t *testing.T) {
	t.Setenv("VELVET_MANAGED_MEDIA_ROOT", "/data/velvet")
	t.Setenv("VELVET_FACE_INFERENCE_MODEL_ROOT", "/data/velvet")
	if _, err := Load(); err == nil {
		t.Fatal("managed data root accepted as destructive People model root")
	}
	t.Setenv("VELVET_FACE_INFERENCE_MODEL_ROOT", "/data/velvet/extensions")
	if _, err := Load(); err == nil {
		t.Fatal("another managed subsystem accepted as destructive People model root")
	}
	t.Setenv("VELVET_FACE_INFERENCE_MODEL_ROOT", "/data/velvet/extension-models/people-identification")
	if _, err := Load(); err != nil {
		t.Fatalf("dedicated People model root rejected: %v", err)
	}
}

func TestLoadRejectsPlaintextOrUnknownExtensionCredentialBindingFields(t *testing.T) {
	t.Setenv("VELVET_EXTENSION_CREDENTIAL_BINDINGS_JSON", `[{"extensionId":"app.velvet.metadata.tmdb","handle":"provider-api","envReference":"VELVET_PLUGIN_CREDENTIAL_TMDB","headerName":"Authorization","secret":"must-not-live-here"}]`)
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a plaintext or unknown extension credential field")
	}
}

func TestDemoDeploymentRequiresIsolatedIdentityAndCorpusConfiguration(t *testing.T) {
	dataRoot := t.TempDir()
	t.Setenv("VELVET_DEPLOYMENT_MODE", "demo")
	if _, err := Load(); err == nil {
		t.Fatal("demo mode was accepted without isolated configuration")
	}

	t.Setenv("VELVET_DEPLOYMENT_ID", "public-demo-east")
	t.Setenv("VELVET_DEMO_DATA_ROOT", dataRoot)
	t.Setenv("VELVET_DEMO_CORPUS_MANIFEST", "/demo/manifest.json")
	t.Setenv("VELVET_DEMO_CORPUS_ROOT", "/media/demo")
	t.Setenv("VELVET_DATABASE_DRIVER", "postgres")
	t.Setenv("VELVET_DATABASE_DSN", "host="+filepath.Join(dataRoot, "instance", "postgres")+" dbname=velvet_demo user=velvet_demo")
	t.Setenv("VELVET_GENERATED_ASSET_DIR", filepath.Join(dataRoot, "generated"))
	t.Setenv("VELVET_EXTENSION_DIR", filepath.Join(dataRoot, "extensions"))
	t.Setenv("VELVET_BACKUP_DIR", filepath.Join(dataRoot, "backups"))
	t.Setenv("VELVET_MANAGED_MEDIA_ROOT", filepath.Join(dataRoot, "velvet"))
	t.Setenv("VELVET_WRITABLE_MEDIA_ROOTS", filepath.Join(dataRoot, "velvet"))
	t.Setenv("VELVET_OIDC_ISSUER", "https://demo-identity.example.test")
	t.Setenv("VELVET_OIDC_CLIENT_ID", "velvet-public-demo")
	configuration, err := Load()
	if err != nil {
		t.Fatalf("isolated demo configuration was rejected: %v", err)
	}
	if configuration.DeploymentMode != "demo" || configuration.DeploymentID != "public-demo-east" ||
		configuration.DemoDataRoot != dataRoot || configuration.DemoCorpusManifest != "/demo/manifest.json" ||
		configuration.DemoCorpusRoot != "/media/demo" {
		t.Fatalf("demo configuration was not retained: %#v", configuration)
	}
}

func TestDemoDeploymentRejectsSharedDatabaseAndProductionCredentials(t *testing.T) {
	dataRoot := t.TempDir()
	configuration := Config{DeploymentMode: "demo", DeploymentID: "public-demo", DemoDataRoot: dataRoot,
		DemoCorpusManifest: "/demo/manifest.json", DemoCorpusRoot: "/media/demo", OIDCIssuer: "https://demo.example.test",
		OIDCClientID: "velvet-demo", DatabaseDriver: "postgres", DatabaseDSN: "postgres://production/velvet",
		GeneratedAssetRoot: filepath.Join(dataRoot, "generated"), ExtensionRoot: filepath.Join(dataRoot, "extensions"),
		BackupRoot: filepath.Join(dataRoot, "backups"), ManagedMediaRoot: filepath.Join(dataRoot, "velvet"),
		WritableMediaRoots: []string{filepath.Join(dataRoot, "velvet")}, HTTPAddress: defaultHTTPAddress,
		ShutdownTimeout: defaultShutdown, LogLevel: defaultLogLevel, FFprobePath: defaultFFprobePath,
		FFprobeConcurrency: 1, FFprobeTimeout: time.Second, FFmpegPath: defaultFFmpegPath,
		RuntimeRoot: t.TempDir(), GeneratedAssetTimeout: time.Second,
		PlaybackRuntimeRoot:         t.TempDir(),
		GeneratedFingerprintTimeout: time.Minute, GeneratedTranscodeTimeout: time.Second}
	if err := configuration.Validate(); err == nil {
		t.Fatal("demo mode accepted a shared PostgreSQL database")
	}
	socket := filepath.Join(dataRoot, "instance", "postgres")
	for _, shared := range []string{
		"host=" + socket + " dbname=velvet user=velvet_demo",
		"host=127.0.0.1 dbname=velvet_demo user=velvet_demo",
		"host=" + socket + ",production.invalid dbname=velvet_demo user=velvet_demo",
		"host=" + filepath.Join(t.TempDir(), "instance", "postgres") + " dbname=velvet_demo",
	} {
		configuration.DatabaseDSN = shared
		if err := configuration.Validate(); err == nil {
			t.Fatalf("demo mode accepted a database outside its own: %s", shared)
		}
	}
	configuration.DatabaseDriver = "sqlite"
	configuration.DatabaseDSN = filepath.Join(dataRoot, "instance", "demo.db")
	if err := configuration.Validate(); err == nil {
		t.Fatal("demo mode accepted its former SQLite database")
	}
	configuration.DatabaseDriver = "postgres"
	configuration.DatabaseDSN = "host=" + socket + " dbname=velvet_demo user=velvet_demo"
	if err := configuration.Validate(); err != nil && strings.Contains(err.Error(), "database") {
		t.Fatalf("demo mode rejected its dedicated database: %v", err)
	}
	configuration.ProtocolServiceToken = "0123456789abcdef0123456789abcdef"
	if err := configuration.Validate(); err == nil {
		t.Fatal("demo mode accepted a production protocol credential")
	}
	configuration.ProtocolServiceToken = ""
	configuration.FaceInferenceSocket = "/run/velvet/face-inference.sock"
	configuration.FaceInferenceTimeout = defaultFaceInferenceTimeout
	if err := configuration.Validate(); err == nil {
		t.Fatal("demo mode accepted the biometric inference worker")
	}
}

func TestProductionDeploymentRejectsDemoFallbackConfiguration(t *testing.T) {
	t.Setenv("VELVET_DEPLOYMENT_MODE", "production")
	t.Setenv("VELVET_DEMO_CORPUS_MANIFEST", "/demo/manifest.json")
	if _, err := Load(); err == nil {
		t.Fatal("production mode accepted a demo corpus fallback")
	}
}

func TestLoadRejectsInvalidBackupEncryptionKey(t *testing.T) {
	t.Setenv("VELVET_BACKUP_ENCRYPTION_KEY", "not-a-32-byte-base64-secret")
	if _, err := Load(); err == nil {
		t.Fatal("expected invalid backup encryption key to fail")
	}
}

func TestLoadRejectsInvalidMetadataCredentialKey(t *testing.T) {
	t.Setenv("VELVET_METADATA_CREDENTIAL_KEY", "not-a-32-byte-base64-secret")
	if _, err := Load(); err == nil {
		t.Fatal("expected invalid metadata credential key to fail")
	}
}

func TestTheLogoutClientIDNeedsAnIssuer(t *testing.T) {
	t.Setenv("VELVET_OIDC_LOGOUT_CLIENT_ID", "velvet-web")
	if _, err := Load(); err == nil {
		t.Fatal("VELVET_OIDC_LOGOUT_CLIENT_ID without VELVET_OIDC_ISSUER was accepted")
	}
}

func TestLoadReadsTheDeviceCredentialKeyAndOwnerWindow(t *testing.T) {
	configuration, err := Load()
	if err != nil || len(configuration.DeviceCredentialKey) != 0 || configuration.DeviceOwnerRevalidationDays != 30 {
		t.Fatalf("defaults = %d-byte key, %d days, %v", len(configuration.DeviceCredentialKey), configuration.DeviceOwnerRevalidationDays, err)
	}
	t.Setenv("VELVET_DEVICE_CREDENTIAL_KEY", base64.StdEncoding.EncodeToString([]byte("abcdef0123456789abcdef0123456789")))
	t.Setenv("VELVET_DEVICE_OWNER_REVALIDATE_DAYS", "90")
	configuration, err = Load()
	if err != nil || len(configuration.DeviceCredentialKey) != 32 || configuration.DeviceOwnerRevalidationDays != 90 {
		t.Fatalf("configured = %d-byte key, %d days, %v", len(configuration.DeviceCredentialKey), configuration.DeviceOwnerRevalidationDays, err)
	}
	for name, value := range map[string]string{"VELVET_DEVICE_CREDENTIAL_KEY": "short", "VELVET_DEVICE_OWNER_REVALIDATE_DAYS": "0"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s was accepted", name, value)
			}
		})
	}
	t.Setenv("VELVET_DEVICE_OWNER_REVALIDATE_DAYS", "366")
	if _, err := Load(); err == nil {
		t.Fatal("a 366-day owner window was accepted")
	}
}

func TestLoadAcceptsExplicitBootstrapAdministratorScope(t *testing.T) {
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN_SCOPES", "server:admin")
	configuration, err := Load()
	if err != nil || len(configuration.BootstrapDeviceScopes) != 1 ||
		configuration.BootstrapDeviceScopes[0] != "server:admin" {
		t.Fatalf("explicit bootstrap administrator scope was not loaded: %#v, %v",
			configuration.BootstrapDeviceScopes, err)
	}
}

func TestLoadRejectsUnsupportedBootstrapDeviceScope(t *testing.T) {
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN_SCOPES", "server:root")
	if _, err := Load(); err == nil {
		t.Fatal("Load() should reject an unsupported bootstrap device scope")
	}
}

func TestLoadRejectsWeakBootstrapDeviceToken(t *testing.T) {
	t.Setenv("VELVET_BOOTSTRAP_DEVICE_TOKEN", "too-short")
	if _, err := Load(); err == nil {
		t.Fatal("Load() should reject a weak bootstrap device token")
	}
}

func TestLoadAcceptsDedicatedProtocolServiceToken(t *testing.T) {
	t.Setenv("VELVET_PROTOCOL_SERVICE_TOKEN", "abcdef0123456789abcdef0123456789")
	configuration, err := Load()
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	if configuration.ProtocolServiceToken != "abcdef0123456789abcdef0123456789" {
		t.Fatal("protocol service token was not loaded")
	}
}

func TestLoadRejectsWeakProtocolServiceToken(t *testing.T) {
	t.Setenv("VELVET_PROTOCOL_SERVICE_TOKEN", "too-short")
	if _, err := Load(); err == nil {
		t.Fatal("Load() should reject a weak protocol service token")
	}
}

func TestLoadRequiresMetadataImportsInsideApprovedWritableRoot(t *testing.T) {
	t.Setenv("VELVET_METADATA_IMAGE_IMPORTS", "true")
	t.Setenv("VELVET_METADATA_IMAGE_DIR", "/data/velvet/images")
	if _, err := Load(); err == nil {
		t.Fatal("metadata imports escaped the writable-root gate")
	}
	t.Setenv("VELVET_WRITABLE_MEDIA_ROOTS", "/data/velvet")
	if _, err := Load(); err != nil {
		t.Fatalf("approved managed-media import failed: %v", err)
	}
}

func TestLoadRejectsPartialOIDCConfiguration(t *testing.T) {
	t.Setenv("VELVET_OIDC_ISSUER", "https://identity.example.test")
	if _, err := Load(); err == nil {
		t.Fatal("Load() should require an OIDC client identifier with the issuer")
	}
}

func TestOIDCIssuerAllowsOnlyHTTPSOrLoopbackHTTP(t *testing.T) {
	for _, issuer := range []string{"https://identity.example.test", "http://127.0.0.1:8081", "http://localhost:8081"} {
		config := Config{HTTPAddress: defaultHTTPAddress, ShutdownTimeout: defaultShutdown,
			DatabaseDriver: defaultDatabaseDriver, DatabaseDSN: defaultDatabaseDSN, LogLevel: defaultLogLevel,
			FFprobePath: defaultFFprobePath, FFprobeConcurrency: defaultFFprobeWorkers,
			FFprobeTimeout: defaultFFprobeTimeout, OIDCIssuer: issuer, OIDCClientID: "velvet"}
		if err := config.Validate(); err != nil {
			t.Fatalf("expected %q to be accepted: %v", issuer, err)
		}
	}
	config := Config{HTTPAddress: defaultHTTPAddress, ShutdownTimeout: defaultShutdown,
		DatabaseDriver: defaultDatabaseDriver, DatabaseDSN: defaultDatabaseDSN, LogLevel: defaultLogLevel,
		FFprobePath: defaultFFprobePath, FFprobeConcurrency: defaultFFprobeWorkers,
		FFprobeTimeout: defaultFFprobeTimeout, OIDCIssuer: "http://identity.example.test", OIDCClientID: "velvet"}
	if err := config.Validate(); err == nil {
		t.Fatal("remote insecure OIDC issuer was accepted")
	}
}

func TestLoadRejectsUnboundedGeneratedFingerprintTimeout(t *testing.T) {
	t.Setenv("VELVET_GENERATED_FINGERPRINT_TIMEOUT", "1h1s")
	if _, err := Load(); err == nil {
		t.Fatal("Load() should reject an excessive generated fingerprint timeout")
	}

	t.Setenv("VELVET_GENERATED_FINGERPRINT_TIMEOUT", "0s")
	if _, err := Load(); err == nil {
		t.Fatal("Load() should reject a non-positive generated fingerprint timeout")
	}
}

func TestLoadHardwareDecodeStallTimeout(t *testing.T) {
	configuration, err := Load()
	if err != nil || configuration.HardwareDecodeStallTimeout != 90*time.Second {
		t.Fatalf("default hardware decode stall timeout = %v, %v; want 90s", configuration.HardwareDecodeStallTimeout, err)
	}
	t.Setenv("VELVET_HARDWARE_DECODE_STALL_TIMEOUT", "2m")
	if configuration, err = Load(); err != nil || configuration.HardwareDecodeStallTimeout != 2*time.Minute {
		t.Fatalf("hardware decode stall timeout = %v, %v; want 2m", configuration.HardwareDecodeStallTimeout, err)
	}
	for _, value := range []string{"9s", "-1s", "10m1s", "soon"} {
		t.Setenv("VELVET_HARDWARE_DECODE_STALL_TIMEOUT", value)
		if _, err := Load(); err == nil {
			t.Fatalf("Load() accepted VELVET_HARDWARE_DECODE_STALL_TIMEOUT=%q", value)
		}
	}
	// The stall timer must fire before the job's own deadline.
	for _, setting := range []struct{ stall, env, value string }{
		{"90s", "VELVET_GENERATED_SEEK_TIMEOUT", "90s"},
		{"90s", "VELVET_GENERATED_SEEK_TIMEOUT", "60s"},
		{"5m", "VELVET_GENERATED_FINGERPRINT_TIMEOUT", "5m"},
		{"10m", "VELVET_GENERATED_FINGERPRINT_TIMEOUT", "10m"},
	} {
		t.Setenv("VELVET_HARDWARE_DECODE_STALL_TIMEOUT", setting.stall)
		t.Setenv(setting.env, setting.value)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must be shorter than") {
			t.Fatalf("stall %s with %s=%s = %v, want it refused", setting.stall, setting.env, setting.value, err)
		}
		os.Unsetenv(setting.env)
	}
}

func TestLoadFingerprintDecodeSettings(t *testing.T) {
	configuration, err := Load()
	if err != nil || configuration.FingerprintSlowSeekBudget != 10*time.Minute || configuration.FingerprintNormalPriority {
		t.Fatalf("defaults = budget %v, normal priority %t, %v; want 10m at the lowest priority",
			configuration.FingerprintSlowSeekBudget, configuration.FingerprintNormalPriority, err)
	}
	t.Setenv("VELVET_FINGERPRINT_SLOW_SEEK_BUDGET", "25m")
	t.Setenv("VELVET_FINGERPRINT_LOW_PRIORITY", "false")
	if configuration, err = Load(); err != nil || configuration.FingerprintSlowSeekBudget != 25*time.Minute ||
		!configuration.FingerprintNormalPriority {
		t.Fatalf("set = budget %v, normal priority %t, %v; want 25m at normal priority",
			configuration.FingerprintSlowSeekBudget, configuration.FingerprintNormalPriority, err)
	}
	t.Setenv("VELVET_FINGERPRINT_LOW_PRIORITY", "true")
	if configuration, err = Load(); err != nil || configuration.FingerprintNormalPriority {
		t.Fatalf("VELVET_FINGERPRINT_LOW_PRIORITY=true = normal priority %t, %v", configuration.FingerprintNormalPriority, err)
	}
	for _, value := range []string{"59s", "0s", "-1m", "1h1s", "later"} {
		t.Setenv("VELVET_FINGERPRINT_SLOW_SEEK_BUDGET", value)
		if _, err := Load(); err == nil {
			t.Fatalf("Load() accepted VELVET_FINGERPRINT_SLOW_SEEK_BUDGET=%q", value)
		}
	}
	t.Setenv("VELVET_FINGERPRINT_SLOW_SEEK_BUDGET", "1h")
	t.Setenv("VELVET_FINGERPRINT_LOW_PRIORITY", "sometimes")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted VELVET_FINGERPRINT_LOW_PRIORITY=sometimes")
	}
}

func TestValidateBoundsTheHardwareDecodeStallTimeout(t *testing.T) {
	valid := Config{HTTPAddress: defaultHTTPAddress, ShutdownTimeout: defaultShutdown,
		DatabaseDriver: defaultDatabaseDriver, DatabaseDSN: defaultDatabaseDSN, LogLevel: defaultLogLevel,
		FFmpegPath: defaultFFmpegPath, GeneratedAssetRoot: defaultGeneratedAssetRoot, RuntimeRoot: t.TempDir(),
		PlaybackRuntimeRoot: t.TempDir(), GeneratedAssetTimeout: defaultGeneratedAssetTimeout,
		GeneratedFingerprintTimeout: defaultGeneratedFingerprintTimeout, ManagedMediaRoot: defaultManagedMediaRoot}
	if err := valid.Validate(); err != nil {
		t.Fatalf("a zero stall timeout (the default) = %v", err)
	}
	for _, stall := range []time.Duration{5 * time.Second, 11 * time.Minute, 4 * time.Minute} {
		config := valid
		config.HardwareDecodeStallTimeout = stall
		if err := config.Validate(); err == nil {
			t.Fatalf("Validate() accepted a %s stall timeout with a 4m seek and 10m fingerprint timeout", stall)
		}
	}
	config := valid
	config.HardwareDecodeStallTimeout, config.GeneratedFingerprintTimeout = 2*time.Minute, 2*time.Minute
	if err := config.Validate(); err == nil {
		t.Fatal("Validate() accepted a stall timeout equal to the fingerprint budget")
	}
}

func TestLoadOIDCAdditionalClients(t *testing.T) {
	t.Setenv("VELVET_OIDC_ISSUER", "https://auth.example/web/")
	t.Setenv("VELVET_OIDC_CLIENT_ID", "web")
	t.Setenv("VELVET_OIDC_ADDITIONAL_CLIENTS", `[{"issuer":"https://auth.example/ios/","client_id":"velvet-ios"},{"issuer":"https://auth.example/android/","client_id":"velvet-android"}]`)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.OIDCAdditionalClients) != 2 || c.OIDCAdditionalClients[0].ClientID != "velvet-ios" {
		t.Fatalf("unexpected additional clients: %#v", c.OIDCAdditionalClients)
	}
}

func TestLoadRejectsInvalidOIDCAdditionalClients(t *testing.T) {
	for _, value := range []string{
		`not-json`, `{"issuer":"https://auth.example/ios/"}`, `null`,
		`[{"issuer":"https://auth.example/ios/"}]`,
		`[{"issuer":"http://auth.example/ios/","client_id":"ios"}]`,
		`[{"issuer":"https://auth.example/ios/","client_id":"ios","typo":true}]`,
		`[{"issuer":"https://auth.example/web/","client_id":"web"}]`,
		`[{"issuer":"https://auth.example/ios/","client_id":"ios"},{"issuer":"https://auth.example/ios/","client_id":"ios"}]`,
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("VELVET_OIDC_ISSUER", "https://auth.example/web/")
			t.Setenv("VELVET_OIDC_CLIENT_ID", "web")
			t.Setenv("VELVET_OIDC_ADDITIONAL_CLIENTS", value)
			if _, err := Load(); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
	t.Setenv("VELVET_OIDC_ISSUER", "")
	t.Setenv("VELVET_OIDC_CLIENT_ID", "")
	t.Setenv("VELVET_OIDC_ADDITIONAL_CLIENTS", `[{"issuer":"https://auth.example/ios/","client_id":"ios"}]`)
	if _, err := Load(); err == nil {
		t.Fatal("additional clients without primary OIDC accepted")
	}
}

func TestLoadIgnoresRemovedExtensionSigningConfiguration(t *testing.T) {
	for _, name := range []string{"VELVET_EXTENSION_TRUSTED_KEYS", "VELVET_EXTENSION_TRUSTED_KEYS_FILE", "VELVET_EXTENSION_TRUST_ROOTS", "VELVET_EXTENSION_TRUST_ROOTS_FILE", "VELVET_EXTENSION_REVOCATIONS_FILE"} {
		t.Setenv(name, "invalid-or-missing")
	}
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadReadsPluginSourcePolicyOnce(t *testing.T) {
	t.Setenv("VELVET_PLUGIN_OFFICIAL_SOURCE_URL", "")
	t.Setenv("VELVET_PLUGIN_ALLOW_LOOPBACK_HTTP", "")
	config, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if config.PluginSources.OfficialURL != "https://github.com/Velvet-Project/velvet-plugin-releases/releases/latest/download/index.json" ||
		config.PluginSources.AllowLoopbackHTTP {
		t.Fatalf("default plugin source policy: %#v", config.PluginSources)
	}
	t.Setenv("VELVET_PLUGIN_OFFICIAL_SOURCE_URL", "http://127.0.0.1:8080/index.json")
	if _, err := Load(); err == nil {
		t.Fatal("loopback HTTP official source accepted without permission")
	}
	t.Setenv("VELVET_PLUGIN_ALLOW_LOOPBACK_HTTP", "true")
	config, err = Load()
	if err != nil || config.PluginSources.OfficialURL != "http://127.0.0.1:8080/index.json" ||
		!config.PluginSources.AllowLoopbackHTTP {
		t.Fatalf("permitted loopback official source: %#v %v", config.PluginSources, err)
	}
	t.Setenv("VELVET_PLUGIN_ALLOW_LOOPBACK_HTTP", "yes")
	if _, err := Load(); err == nil {
		t.Fatal("non-boolean loopback flag accepted")
	}
}

func TestLoadReadsTheBundledPluginDirectory(t *testing.T) {
	t.Setenv("VELVET_BUNDLED_PLUGINS_DIR", "")
	config, err := Load()
	if err != nil || config.PluginSources.BundledDir != "" {
		t.Fatalf("development servers bundle no plugins: %#v %v", config.PluginSources, err)
	}
	dir := t.TempDir()
	t.Setenv("VELVET_BUNDLED_PLUGINS_DIR", dir)
	config, err = Load()
	if err != nil || config.PluginSources.BundledDir != dir {
		t.Fatalf("bundled plugin directory: %#v %v", config.PluginSources, err)
	}
	t.Setenv("VELVET_BUNDLED_PLUGINS_DIR", "relative/plugins")
	if _, err := Load(); err == nil {
		t.Fatal("relative bundled plugin directory accepted")
	}
}

func TestLoadFingerprintWorkerCaps(t *testing.T) {
	configuration, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if configuration.FingerprintWorkers != 2 || configuration.SoftwareFingerprintWorkers != 1 {
		t.Fatalf("default fingerprint workers = %d/%d, want 2/1",
			configuration.FingerprintWorkers, configuration.SoftwareFingerprintWorkers)
	}

	t.Setenv("VELVET_FINGERPRINT_WORKERS", " 6 ")
	t.Setenv("VELVET_SOFTWARE_FINGERPRINT_WORKERS", "4")
	configuration, err = Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if configuration.FingerprintWorkers != 6 || configuration.SoftwareFingerprintWorkers != 4 {
		t.Fatalf("configured fingerprint workers = %d/%d, want 6/4",
			configuration.FingerprintWorkers, configuration.SoftwareFingerprintWorkers)
	}
}

func TestLoadPHashBackfillSettings(t *testing.T) {
	configuration, err := Load()
	if err != nil || configuration.PHashBackfillWorkers != 4 || configuration.PHashBackfillStreamingWorkers != 1 ||
		configuration.PHashBackfillDiscoveryInterval != 30*time.Second {
		t.Fatalf("default pHash backfill = %d/%d/%s, %v", configuration.PHashBackfillWorkers,
			configuration.PHashBackfillStreamingWorkers, configuration.PHashBackfillDiscoveryInterval, err)
	}
	t.Setenv("VELVET_PHASH_BACKFILL_WORKERS", "6")
	t.Setenv("VELVET_PHASH_BACKFILL_STREAMING_WORKERS", "0")
	t.Setenv("VELVET_PHASH_BACKFILL_DISCOVERY_INTERVAL", "2m")
	if configuration, err = Load(); err != nil || configuration.PHashBackfillWorkers != 6 ||
		configuration.PHashBackfillStreamingWorkers != 0 || configuration.PHashBackfillDiscoveryInterval != 2*time.Minute {
		t.Fatalf("configured pHash backfill = %+v, %v", configuration, err)
	}
	for name, value := range map[string]string{"VELVET_PHASH_BACKFILL_WORKERS": "17",
		"VELVET_PHASH_BACKFILL_STREAMING_WORKERS": "7", "VELVET_PHASH_BACKFILL_DISCOVERY_INTERVAL": "500ms"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() accepted %s=%s", name, value)
			}
		})
	}
}

func TestLoadRejectsInvalidFingerprintWorkerCaps(t *testing.T) {
	for _, testCase := range []struct{ total, software string }{
		{"0", "1"}, {"-2", "1"}, {"17", "1"}, {"many", "1"}, {"2.5", "1"},
		{"2", "0"}, {"2", "3"}, {"4", "lots"},
	} {
		t.Run(testCase.total+"/"+testCase.software, func(t *testing.T) {
			t.Setenv("VELVET_FINGERPRINT_WORKERS", testCase.total)
			t.Setenv("VELVET_SOFTWARE_FINGERPRINT_WORKERS", testCase.software)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() accepted fingerprint workers %s/%s", testCase.total, testCase.software)
			}
		})
	}
}

// TestLoadReadsBoundedCounts reads each bounded count's default, accepts a
// configured value and rejects values outside its range.
func TestLoadReadsBoundedCounts(t *testing.T) {
	for _, setting := range []struct {
		env        string
		read       func(Config) int
		fallback   int
		configured string
		want       int
		rejected   []string
	}{
		{"VELVET_GENERATED_ASSET_WORKERS", func(c Config) int { return c.GeneratedAssetWorkers }, 4, "8", 8, []string{"0", "17", "many"}},
		{"VELVET_SPRITE_WORKERS", func(c Config) int { return c.SpriteWorkers }, 2, "3", 3, []string{"0", "17", "many"}},
		{"VELVET_STEREO_PREVIEW_EYE_SIZE", func(c Config) int { return c.StereoPreviewEyeSize }, 480, "640", 640,
			[]string{"127", "961", "481", "big"}},
		{"VELVET_STEREO_PREVIEW_CROP_DEGREES", func(c Config) int { return c.StereoPreviewCropDegrees }, 90, "120", 120,
			[]string{"29", "181", "wide"}},
		{"VELVET_STEREO_PREVIEW_BACKLOG", func(c Config) int { return c.StereoPreviewBacklog }, 8, "0", 0,
			[]string{"-1", "65", "lots"}},
		{"VELVET_STEREO_PREVIEW_WORKERS", func(c Config) int { return c.StereoPreviewWorkers }, 1, "2", 2,
			[]string{"0", "17", "few"}},
		{"VELVET_METADATA_WORKERS", func(c Config) int { return c.MetadataWorkers }, 2, "6", 6, []string{"0", "9", "many"}},
		{"VELVET_PEOPLE_METADATA_WORKERS", func(c Config) int { return c.PeopleMetadataWorkers }, 2, "3", 3, []string{"0", "9", "many"}},
		{"VELVET_JOB_RETENTION_DAYS", func(c Config) int { return c.JobRetentionDays }, 30, "0", 0, []string{"-1", "soon"}},
	} {
		t.Run(setting.env, func(t *testing.T) {
			configuration, err := Load()
			if err != nil || setting.read(configuration) != setting.fallback {
				t.Fatalf("default %s = %d, %v; want %d", setting.env, setting.read(configuration), err, setting.fallback)
			}
			t.Setenv(setting.env, setting.configured)
			if configuration, err = Load(); err != nil || setting.read(configuration) != setting.want {
				t.Fatalf("%s=%s = %d, %v; want %d", setting.env, setting.configured, setting.read(configuration), err, setting.want)
			}
			for _, value := range setting.rejected {
				t.Setenv(setting.env, value)
				if _, err := Load(); err == nil {
					t.Fatalf("Load() accepted %s=%q", setting.env, value)
				}
			}
		})
	}
}

// TestLoadRejectsOutOfRangeSettings sets one value at a time, each of which
// Load must refuse; message, when set, must appear in the error.
func TestLoadRejectsOutOfRangeSettings(t *testing.T) {
	for _, setting := range []struct{ env, value, message string }{
		{"VELVET_DEPLOYMENT_MODE", "staging", ""},
		{"VELVET_DATABASE_DRIVER", "oracle", ""},
		{"VELVET_DATABASE_DRIVER", "mysql", "mysql is no longer supported"},
		{"VELVET_DATABASE_DRIVER", "sqlite", "sqlite is no longer supported: Velvet Core requires PostgreSQL"},
		{"VELVET_DATABASE_DRIVER", "SQLite", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "/data/instance/velvet.db", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "file:velvet.db?_pragma=busy_timeout(5000)", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "not a connection string", "not a PostgreSQL connection string"},
		// Pgconn reads these as keyword/value strings.
		{"VELVET_DATABASE_DSN", "/data/instance/velvet.db?_pragma=busy_timeout(5000)", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "velvet.sqlite?mode=rwc", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "./instance/demo.db?_txlock=immediate&_pragma=foreign_keys(1)", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "velvet.sqlite3?cache=shared", "sqlite is no longer supported"},
		// The memory database with parameters, and file
		// names whatever their extension.
		{"VELVET_DATABASE_DSN", ":memory:?cache=shared", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "velvet.sdb?mode=rwc", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "/data/instance/velvet?mode=ro", "sqlite is no longer supported"},
		{"VELVET_DATABASE_DSN", "data/velvet.data?_pragma=journal_mode(wal)", "sqlite is no longer supported"},
		{"VELVET_SHUTDOWN_TIMEOUT", "later", ""},
		{"VELVET_FFPROBE_CONCURRENCY", "17", ""},
		{"VELVET_FFPROBE_CONCURRENCY", "many", ""},
		{"VELVET_GENERATED_ASSET_TIMEOUT", "4m1s", ""},
		{"VELVET_GENERATED_TRANSCODE_TIMEOUT", "24h1s", ""},
	} {
		t.Run(setting.env+"="+setting.value, func(t *testing.T) {
			t.Setenv(setting.env, setting.value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), setting.message) {
				t.Fatalf("Load() with %s=%q = %v, want an error containing %q", setting.env, setting.value, err, setting.message)
			}
		})
	}
}

func TestLoadPersonalizationPIN(t *testing.T) {
	configuration, err := Load()
	if err != nil {
		t.Fatalf("load without a PIN: %v", err)
	}
	if configuration.PersonalizationPIN.Configured() {
		t.Fatal("no PIN configured, yet one is required")
	}

	t.Setenv("VELVET_PERSONALIZATION_PIN", " 2468 ")
	configuration, err = Load()
	if err != nil || !configuration.PersonalizationPIN.Configured() ||
		!configuration.PersonalizationPIN.Matches("2468") || configuration.PersonalizationPIN.Matches("1357") {
		t.Fatalf("PIN from the environment: %v", err)
	}
	// Loaded, the PIN leaves the environment, so no child process inherits it.
	if _, present := os.LookupEnv("VELVET_PERSONALIZATION_PIN"); present {
		t.Fatal("VELVET_PERSONALIZATION_PIN is still in the process environment after load")
	}
	child, err := exec.Command("env").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(child), "VELVET_PERSONALIZATION_PIN") || strings.Contains(string(child), "2468") {
		t.Fatal("a child process inherited the personalization PIN")
	}

	// An empty variable is unset, so a profile may pass it through blank
	// while the operator uses the file instead.
	t.Setenv("VELVET_PERSONALIZATION_PIN", "")
	path := filepath.Join(t.TempDir(), "personalization-pin")
	if err := os.WriteFile(path, []byte("8642\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VELVET_PERSONALIZATION_PIN_FILE", path)
	configuration, err = Load()
	if err != nil || !configuration.PersonalizationPIN.Matches("8642") || configuration.PersonalizationPIN.Matches("2468") {
		t.Fatalf("PIN from a file: %v", err)
	}
}

func TestLoadWebGatewayPeers(t *testing.T) {
	configuration, err := Load()
	if err != nil || len(configuration.WebGatewayPeers) != 0 {
		t.Fatalf("default gateway peers: %v %v", configuration.WebGatewayPeers, err)
	}
	t.Setenv("VELVET_WEB_GATEWAY_PEERS", "velvet-web, 172.30.0.0/24 10.0.0.5")
	configuration, err = Load()
	if err != nil || strings.Join(configuration.WebGatewayPeers, "|") != "velvet-web|172.30.0.0/24|10.0.0.5" {
		t.Fatalf("gateway peers: %v %v", configuration.WebGatewayPeers, err)
	}
	for _, invalid := range []string{"http://velvet-web", "10.0.0.0/40", "-web"} {
		t.Setenv("VELVET_WEB_GATEWAY_PEERS", invalid)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "VELVET_WEB_GATEWAY_PEERS") {
			t.Fatalf("%q: %v", invalid, err)
		}
	}
}

func TestLoadRejectsInvalidPersonalizationPINConfiguration(t *testing.T) {
	directory := t.TempDir()
	file := func(name, contents string) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, env := range map[string]map[string]string{
		"both set":       {"VELVET_PERSONALIZATION_PIN": "2468", "VELVET_PERSONALIZATION_PIN_FILE": file("both", "1357")},
		"empty file":     {"VELVET_PERSONALIZATION_PIN_FILE": file("empty", "")},
		"blank file":     {"VELVET_PERSONALIZATION_PIN_FILE": file("blank", " \n\n")},
		"missing file":   {"VELVET_PERSONALIZATION_PIN_FILE": filepath.Join(directory, "absent")},
		"relative path":  {"VELVET_PERSONALIZATION_PIN_FILE": "personalization-pin"},
		"oversized file": {"VELVET_PERSONALIZATION_PIN_FILE": file("large", strings.Repeat("1", 5<<10))},
		"too long":       {"VELVET_PERSONALIZATION_PIN": strings.Repeat("9", 65)},
		"too long file":  {"VELVET_PERSONALIZATION_PIN_FILE": file("long", strings.Repeat("9", 65))},
		"control":        {"VELVET_PERSONALIZATION_PIN": "12\x0734"},
	} {
		t.Run(name, func(t *testing.T) {
			for key, value := range env {
				t.Setenv(key, value)
			}
			_, err := Load()
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), "VELVET_PERSONALIZATION_PIN") {
				t.Fatalf("the error does not name the setting: %v", err)
			}
			for _, secret := range []string{"2468", "1357", "999999", "1111"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("the error repeats the PIN: %v", err)
				}
			}
		})
	}
}

// The legacy source base is read, and must be absolute.
func TestTheLegacySourceBaseMustBeAbsolute(t *testing.T) {
	t.Setenv("VELVET_LEGACY_SOURCE_BASE", "/srv/velvet")
	config, err := Load()
	if err != nil || config.LegacySourceBase != "/srv/velvet" {
		t.Fatalf("absolute base = %q, %v", config.LegacySourceBase, err)
	}
	t.Setenv("VELVET_LEGACY_SOURCE_BASE", "srv/velvet")
	if _, err := Load(); err == nil {
		t.Fatal("a relative VELVET_LEGACY_SOURCE_BASE was accepted")
	}
}

// PostgreSQL strings stay valid when a value merely looks like a file:
// a socket directory, a database name or a service file path.
func TestPostgresDSNsThatMentionFilesAreAccepted(t *testing.T) {
	for _, dsn := range []string{
		"host=/data/instance/postgres dbname=velvet.db user=velvet",
		"host=localhost dbname=velvet application_name=velvet.sqlite sslmode=disable",
		"postgres://velvet@localhost:5432/velvet.db?sslmode=disable",
		"postgresql:///velvet?host=/run/postgresql&application_name=a.sqlite3",
		"dbname = velvet host = localhost",
		"host=/run/postgresql dbname=velvet options='-c search_path=a?b'",
		"application_name=a?b host=localhost",
	} {
		if err := validateDatabase("postgres", dsn); err != nil {
			t.Errorf("validateDatabase(%q) = %v, want accepted", dsn, err)
		}
	}
}

// Stable PCI and UUID selectors load, and a background pin may use one.
func TestLoadHardwareDeviceStableSelectors(t *testing.T) {
	t.Setenv("VELVET_HARDWARE_DEVICES", "vaapi:pci:0000:00:02.0,nvidia:GPU-aaaa")
	t.Setenv("VELVET_BACKGROUND_HARDWARE_DEVICE", "nvidia:GPU-aaaa")
	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []hwgraph.DeviceSelector{{Backend: hwgraph.VAAPI, Selector: "pci:0000:00:02.0"},
		{Backend: hwgraph.NVIDIA, Selector: "GPU-aaaa"}}
	if len(configuration.HardwareDevices) != len(want) ||
		configuration.HardwareDevices[0] != want[0] || configuration.HardwareDevices[1] != want[1] {
		t.Fatalf("devices = %+v; want %+v", configuration.HardwareDevices, want)
	}
	if configuration.BackgroundHardwareDevice != want[1] {
		t.Fatalf("background device = %+v", configuration.BackgroundHardwareDevice)
	}
}

// A pin and an allowlist entry compare as written, without hardware: a pin
// naming the GPU in another selector form is refused with a message that
// says to use the same form; a pci: address covers its own IDs form.
func TestBackgroundPinMustUseTheAllowlistSelectorForm(t *testing.T) {
	t.Setenv("VELVET_HARDWARE_DEVICES", "vaapi:pci:0000:00:02.0/8086:a780")
	t.Setenv("VELVET_BACKGROUND_HARDWARE_DEVICE", "vaapi:/dev/dri/renderD128")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "same selector form") {
		t.Fatalf("Load() = %v; want an error naming the selector form", err)
	}
	t.Setenv("VELVET_BACKGROUND_HARDWARE_DEVICE", "vaapi:pci:0000:00:02.0")
	if configuration, err := Load(); err != nil ||
		configuration.BackgroundHardwareDevice.Selector != "pci:0000:00:02.0" {
		t.Fatalf("address pin = %+v, %v", configuration.BackgroundHardwareDevice, err)
	}
	t.Setenv("VELVET_HARDWARE_DEVICES", "vaapi:pci:0000:00:02.0")
	t.Setenv("VELVET_BACKGROUND_HARDWARE_DEVICE", "vaapi:PCI:0000:00:02.0/8086:A780")
	if _, err := Load(); err != nil {
		t.Fatalf("an IDs pin under an address allowlist entry was refused: %v", err)
	}
}

// Device selection is explicit. VELVET_HARDWARE_DEVICES lists the
// GPUs the server may use, of any vendor, and VELVET_BACKGROUND_HARDWARE_DEVICE
// pins background work to one of them, or to software.
func TestLoadHardwareDeviceSelection(t *testing.T) {
	configuration, err := Load()
	if err != nil || len(configuration.HardwareDevices) != 0 || configuration.BackgroundHardwareDevice.Backend != "" {
		t.Fatalf("default device selection = %+v %+v, %v", configuration.HardwareDevices,
			configuration.BackgroundHardwareDevice, err)
	}
	t.Setenv("VELVET_HARDWARE_DEVICES", "nvidia:0, vaapi:/dev/dri/renderD129,videotoolbox")
	t.Setenv("VELVET_BACKGROUND_HARDWARE_DEVICE", "vaapi:/dev/dri/renderD129")
	configuration, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []hwgraph.DeviceSelector{{Backend: hwgraph.NVIDIA, Selector: "0"},
		{Backend: hwgraph.VAAPI, Selector: "/dev/dri/renderD129"}, {Backend: hwgraph.VideoToolbox}}
	if len(configuration.HardwareDevices) != len(want) {
		t.Fatalf("devices = %+v", configuration.HardwareDevices)
	}
	for index := range want {
		if configuration.HardwareDevices[index] != want[index] {
			t.Fatalf("devices = %+v; want %+v", configuration.HardwareDevices, want)
		}
	}
	if configuration.BackgroundHardwareDevice != want[1] {
		t.Fatalf("background device = %+v", configuration.BackgroundHardwareDevice)
	}
	t.Setenv("VELVET_BACKGROUND_HARDWARE_DEVICE", "software")
	if configuration, err = Load(); err != nil || configuration.BackgroundHardwareDevice.Backend != hwgraph.Software {
		t.Fatalf("software pin = %+v, %v", configuration.BackgroundHardwareDevice, err)
	}
	for env, value := range map[string]string{
		"VELVET_HARDWARE_DEVICES":           "intel:0",
		"VELVET_BACKGROUND_HARDWARE_DEVICE": "qsv:/dev/dri/renderD128", // not in the list
	} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, value)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() accepted %s=%q", env, value)
			}
		})
	}
	t.Setenv("VELVET_HARDWARE_DEVICES", "software")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted software as a GPU device")
	}
}

// Installed bundled plugins follow newer bundled versions unless
// the operator turns it off.
func TestLoadReadsTheBundledPluginAutoUpgradeSetting(t *testing.T) {
	t.Setenv("VELVET_PLUGIN_AUTO_UPGRADE_BUNDLED", "")
	config, err := Load()
	if err != nil || !config.PluginSources.AutoUpgradeBundled {
		t.Fatalf("automatic bundled upgrades are on by default: %#v %v", config.PluginSources, err)
	}
	t.Setenv("VELVET_PLUGIN_AUTO_UPGRADE_BUNDLED", "false")
	config, err = Load()
	if err != nil || config.PluginSources.AutoUpgradeBundled {
		t.Fatalf("automatic bundled upgrades turned off: %#v %v", config.PluginSources, err)
	}
	t.Setenv("VELVET_PLUGIN_AUTO_UPGRADE_BUNDLED", "no")
	if _, err := Load(); err == nil {
		t.Fatal("non-boolean automatic upgrade setting accepted")
	}
}

func TestLoadRemoteTranscodeConfiguration(t *testing.T) {
	configuration, err := Load()
	if err != nil {
		t.Fatalf("default Load() failed: %v", err)
	}
	if configuration.RemoteTranscode.Enabled() {
		t.Fatal("remote transcoding must be disabled by default")
	}

	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.10:8090")
	t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+key)
	t.Setenv("VELVET_REMOTE_TRANSCODE_SOURCE_ADDR", "127.0.0.1:8091")
	t.Setenv("VELVET_REMOTE_TRANSCODE_SOFTWARE", "true")

	configuration, err = Load()
	if err != nil {
		t.Fatalf("Load() with valid remote transcode config failed: %v", err)
	}
	if !configuration.RemoteTranscode.Enabled() {
		t.Fatal("remote transcoding should be enabled")
	}
	if len(configuration.RemoteTranscode.Workers) != 1 || configuration.RemoteTranscode.Workers[0].Name != "gpu1" {
		t.Fatalf("workers = %+v, want [gpu1]", configuration.RemoteTranscode.Workers)
	}
	if !configuration.RemoteTranscode.Software {
		t.Fatal("RemoteTranscode.Software should be true")
	}
	if configuration.RemoteTranscode.SourceAddr != "127.0.0.1:8091" {
		t.Fatalf("SourceAddr = %q, want 127.0.0.1:8091", configuration.RemoteTranscode.SourceAddr)
	}

	t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a remote worker without a key")
	}
}
