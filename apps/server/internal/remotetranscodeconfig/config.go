// Package remotetranscodeconfig reads and validates the environment configuration of remote
// transcoding: the server's worker list, keys and source listener (VELVET_REMOTE_TRANSCODE_*)
// and a transcode worker's own settings (VELVET_TRANSCODE_WORKER_*). It is separate from
// package remotetranscode so that package config can load it without importing the worker
// runtime and, through it, generatedassets, which imports config.
package remotetranscodeconfig

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
)

const (
	// MinKeyLength is the minimum accepted pre-shared key length after trimming
	// surrounding whitespace.
	MinKeyLength = 32

	DefaultSourceAddr    = ":8091"
	DefaultWorkerAddr    = ":8090"
	DefaultWorkerMaxJobs = 4
	minWorkerMaxJobs     = 1
	maxWorkerMaxJobs     = 64
	maxKeysFileBytes     = 256 << 10
	maxSingleKeyBytes    = 4 << 10
	maxSoftwareThreads   = 256
)

// WorkerEndpoint is one configured remote transcode worker on Velvet Server.
type WorkerEndpoint struct {
	Name string
	URL  string
	Key  []byte
}

// ServerConfig holds the server-side remote transcode settings.
type ServerConfig struct {
	Workers           []WorkerEndpoint
	SourceAddr        string
	SourceTLSCertFile string
	SourceTLSKeyFile  string
	CAFile            string
	Software          bool
}

// Enabled reports whether any remote transcode worker is configured.
func (cfg ServerConfig) Enabled() bool {
	return len(cfg.Workers) > 0
}

// WorkerConfig holds the standalone transcode-worker subcommand settings.
type WorkerConfig struct {
	Name            string
	Key             []byte
	Addr            string
	ServerURL       string
	ScratchDir      string
	MaxJobs         int
	TLSCertFile     string
	TLSKeyFile      string
	CAFile          string
	FFmpegPath      string
	FFprobePath     string
	HardwareDevices []hwgraph.DeviceSelector
	SoftwareThreads int
	LogLevel        string
}

// LoadServerConfigFromEnv reads and validates the server-side remote transcode
// environment variables. Errors name the variable, never its secret value.
func LoadServerConfigFromEnv() (ServerConfig, error) {
	rawWorkers := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_WORKERS"))
	software, err := parseBoolEnv("VELVET_REMOTE_TRANSCODE_SOFTWARE", false)
	if err != nil {
		return ServerConfig{}, err
	}
	sourceAddr := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_SOURCE_ADDR"))
	if sourceAddr == "" {
		sourceAddr = DefaultSourceAddr
	}
	certFile := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_SOURCE_TLS_CERT_FILE"))
	keyFile := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_SOURCE_TLS_KEY_FILE"))
	caFile := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_CA_FILE"))

	if rawWorkers == "" {
		return ServerConfig{
			SourceAddr:        sourceAddr,
			SourceTLSCertFile: certFile,
			SourceTLSKeyFile:  keyFile,
			CAFile:            caFile,
			Software:          software,
		}, nil
	}

	workers, err := parseWorkerList(rawWorkers)
	if err != nil {
		return ServerConfig{}, err
	}

	rawKeys := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_KEYS"))
	keysFile := strings.TrimSpace(os.Getenv("VELVET_REMOTE_TRANSCODE_KEYS_FILE"))
	var keys map[string][]byte
	switch {
	case rawKeys != "" && keysFile != "":
		return ServerConfig{}, errors.New("set only one of VELVET_REMOTE_TRANSCODE_KEYS and VELVET_REMOTE_TRANSCODE_KEYS_FILE")
	case rawKeys == "" && keysFile == "":
		return ServerConfig{}, errors.New("VELVET_REMOTE_TRANSCODE_WORKERS requires VELVET_REMOTE_TRANSCODE_KEYS or VELVET_REMOTE_TRANSCODE_KEYS_FILE")
	case rawKeys != "":
		keys, err = parseKeysString("VELVET_REMOTE_TRANSCODE_KEYS", rawKeys, false)
	default:
		keys, err = parseKeysFile("VELVET_REMOTE_TRANSCODE_KEYS_FILE", keysFile)
	}
	if err != nil {
		return ServerConfig{}, err
	}

	known := make(map[string]bool, len(workers))
	for index := range workers {
		name := workers[index].Name
		known[name] = true
		secret, ok := keys[name]
		if !ok {
			return ServerConfig{}, fmt.Errorf("missing key for remote transcode worker %q in VELVET_REMOTE_TRANSCODE_KEYS / VELVET_REMOTE_TRANSCODE_KEYS_FILE", name)
		}
		workers[index].Key = secret
	}
	for name := range keys {
		if !known[name] {
			return ServerConfig{}, fmt.Errorf("unknown worker %q in VELVET_REMOTE_TRANSCODE_KEYS / VELVET_REMOTE_TRANSCODE_KEYS_FILE", name)
		}
	}

	cfg := ServerConfig{
		Workers:           workers,
		SourceAddr:        sourceAddr,
		SourceTLSCertFile: certFile,
		SourceTLSKeyFile:  keyFile,
		CAFile:            caFile,
		Software:          software,
	}
	if err := cfg.Validate(); err != nil {
		return ServerConfig{}, err
	}
	return cfg, nil
}

// Validate checks a ServerConfig built from environment or code.
func (cfg ServerConfig) Validate() error {
	if !cfg.Enabled() {
		return nil
	}
	seen := make(map[string]bool, len(cfg.Workers))
	keyOwners := make(map[string]string, len(cfg.Workers))
	for _, worker := range cfg.Workers {
		// The key is what proves a worker's name: two workers holding one key
		// could each act as the other, and use the other's source grants.
		if other, shared := keyOwners[string(worker.Key)]; shared {
			return fmt.Errorf("remote transcode workers %q and %q share a key; give each worker its own", other, worker.Name)
		}
		keyOwners[string(worker.Key)] = worker.Name
		if !remotedevice.ValidWorkerName(worker.Name) {
			return fmt.Errorf("VELVET_REMOTE_TRANSCODE_WORKERS contains an invalid worker name %q", worker.Name)
		}
		if seen[worker.Name] {
			return fmt.Errorf("VELVET_REMOTE_TRANSCODE_WORKERS contains duplicate worker %q", worker.Name)
		}
		seen[worker.Name] = true
		if _, err := NormalizeBaseURL("VELVET_REMOTE_TRANSCODE_WORKERS", worker.URL); err != nil {
			return err
		}
		if len(worker.Key) < MinKeyLength {
			return fmt.Errorf("remote transcode key for worker %q must be at least %d characters", worker.Name, MinKeyLength)
		}
	}
	addr := cfg.SourceAddr
	if addr == "" {
		addr = DefaultSourceAddr
	}
	if err := validateListenAddr("VELVET_REMOTE_TRANSCODE_SOURCE_ADDR", addr); err != nil {
		return err
	}
	if (cfg.SourceTLSCertFile == "") != (cfg.SourceTLSKeyFile == "") {
		return errors.New("VELVET_REMOTE_TRANSCODE_SOURCE_TLS_CERT_FILE and VELVET_REMOTE_TRANSCODE_SOURCE_TLS_KEY_FILE must be set together")
	}
	if cfg.CAFile != "" {
		if _, err := loadRootCAs("VELVET_REMOTE_TRANSCODE_CA_FILE", cfg.CAFile); err != nil {
			return err
		}
	}
	return nil
}

// LoadWorkerConfigFromEnv reads and validates the transcode-worker settings.
func LoadWorkerConfigFromEnv() (WorkerConfig, error) {
	name := strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_NAME"))
	if !remotedevice.ValidWorkerName(name) {
		return WorkerConfig{}, errors.New("VELVET_TRANSCODE_WORKER_NAME is required and must match ^[a-z0-9][a-z0-9-]{0,31}$")
	}

	rawKey := strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_KEY"))
	keyFile := strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_KEY_FILE"))
	var key []byte
	var err error
	switch {
	case rawKey != "" && keyFile != "":
		return WorkerConfig{}, errors.New("set only one of VELVET_TRANSCODE_WORKER_KEY and VELVET_TRANSCODE_WORKER_KEY_FILE")
	case rawKey == "" && keyFile == "":
		return WorkerConfig{}, errors.New("set VELVET_TRANSCODE_WORKER_KEY or VELVET_TRANSCODE_WORKER_KEY_FILE")
	case rawKey != "":
		if len(rawKey) < MinKeyLength {
			return WorkerConfig{}, fmt.Errorf("VELVET_TRANSCODE_WORKER_KEY must be at least %d characters", MinKeyLength)
		}
		key = []byte(rawKey)
	default:
		key, err = readSingleKeyFile("VELVET_TRANSCODE_WORKER_KEY_FILE", keyFile)
		if err != nil {
			return WorkerConfig{}, err
		}
	}

	addr := strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_ADDR"))
	if addr == "" {
		addr = DefaultWorkerAddr
	}
	rawServerURL := strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_SERVER_URL"))
	if rawServerURL == "" {
		return WorkerConfig{}, errors.New("VELVET_TRANSCODE_WORKER_SERVER_URL is required")
	}
	serverURL, err := NormalizeBaseURL("VELVET_TRANSCODE_WORKER_SERVER_URL", rawServerURL)
	if err != nil {
		return WorkerConfig{}, err
	}

	scratchDir := strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_SCRATCH_DIR"))
	if scratchDir == "" {
		scratchDir = filepath.Join(os.TempDir(), "velvet-transcode-worker")
	}
	maxJobs, err := parseIntEnv("VELVET_TRANSCODE_WORKER_MAX_JOBS", DefaultWorkerMaxJobs)
	if err != nil {
		return WorkerConfig{}, err
	}

	ffmpegPath := strings.TrimSpace(os.Getenv("VELVET_FFMPEG_PATH"))
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	ffprobePath := strings.TrimSpace(os.Getenv("VELVET_FFPROBE_PATH"))
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}

	hardwareDevices, err := parseHardwareDevicesEnv("VELVET_HARDWARE_DEVICES")
	if err != nil {
		return WorkerConfig{}, err
	}

	softwareThreads, err := parseIntEnv("VELVET_PLAYBACK_SOFTWARE_THREADS", 0)
	if err != nil {
		return WorkerConfig{}, err
	}
	if softwareThreads < 0 || softwareThreads > maxSoftwareThreads {
		return WorkerConfig{}, fmt.Errorf("VELVET_PLAYBACK_SOFTWARE_THREADS must be between 0 and %d", maxSoftwareThreads)
	}
	if softwareThreads == 0 {
		softwareThreads = max(1, runtime.NumCPU())
	}

	logLevel := strings.ToLower(strings.TrimSpace(os.Getenv("VELVET_LOG_LEVEL")))
	if logLevel == "" {
		logLevel = "info"
	}

	cfg := WorkerConfig{
		Name:            name,
		Key:             key,
		Addr:            addr,
		ServerURL:       serverURL,
		ScratchDir:      scratchDir,
		MaxJobs:         maxJobs,
		TLSCertFile:     strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_TLS_CERT_FILE")),
		TLSKeyFile:      strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_TLS_KEY_FILE")),
		CAFile:          strings.TrimSpace(os.Getenv("VELVET_TRANSCODE_WORKER_CA_FILE")),
		FFmpegPath:      ffmpegPath,
		FFprobePath:     ffprobePath,
		HardwareDevices: hardwareDevices,
		SoftwareThreads: softwareThreads,
		LogLevel:        logLevel,
	}
	if err := cfg.Validate(); err != nil {
		return WorkerConfig{}, err
	}
	return cfg, nil
}

// Validate checks a WorkerConfig built from environment or code.
func (cfg WorkerConfig) Validate() error {
	if !remotedevice.ValidWorkerName(cfg.Name) {
		return errors.New("VELVET_TRANSCODE_WORKER_NAME is invalid")
	}
	if len(cfg.Key) < MinKeyLength {
		return fmt.Errorf("VELVET_TRANSCODE_WORKER_KEY must be at least %d characters", MinKeyLength)
	}
	addr := cfg.Addr
	if addr == "" {
		addr = DefaultWorkerAddr
	}
	if err := validateListenAddr("VELVET_TRANSCODE_WORKER_ADDR", addr); err != nil {
		return err
	}
	if _, err := NormalizeBaseURL("VELVET_TRANSCODE_WORKER_SERVER_URL", cfg.ServerURL); err != nil {
		return err
	}
	cleanedScratch := filepath.Clean(strings.TrimSpace(cfg.ScratchDir))
	if strings.TrimSpace(cfg.ScratchDir) == "" || cleanedScratch == "/" || cleanedScratch == "." {
		return errors.New("VELVET_TRANSCODE_WORKER_SCRATCH_DIR must be a non-root directory path")
	}
	if cfg.MaxJobs < minWorkerMaxJobs || cfg.MaxJobs > maxWorkerMaxJobs {
		return fmt.Errorf("VELVET_TRANSCODE_WORKER_MAX_JOBS must be between %d and %d", minWorkerMaxJobs, maxWorkerMaxJobs)
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return errors.New("VELVET_TRANSCODE_WORKER_TLS_CERT_FILE and VELVET_TRANSCODE_WORKER_TLS_KEY_FILE must be set together")
	}
	if cfg.CAFile != "" {
		if _, err := loadRootCAs("VELVET_TRANSCODE_WORKER_CA_FILE", cfg.CAFile); err != nil {
			return err
		}
	}
	if cfg.SoftwareThreads < 1 || cfg.SoftwareThreads > maxSoftwareThreads {
		return fmt.Errorf("VELVET_PLAYBACK_SOFTWARE_THREADS must be between 1 and %d", maxSoftwareThreads)
	}
	switch cfg.LogLevel {
	case "", "debug", "info", "warn", "error":
	default:
		return errors.New("VELVET_LOG_LEVEL must be debug, info, warn, or error")
	}
	return nil
}

func parseWorkerList(raw string) ([]WorkerEndpoint, error) {
	parts := strings.Split(raw, ",")
	workers := make([]WorkerEndpoint, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, errors.New("VELVET_REMOTE_TRANSCODE_WORKERS contains an empty entry")
		}
		name, rawURL, found := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		rawURL = strings.TrimSpace(rawURL)
		if !found || !remotedevice.ValidWorkerName(name) {
			return nil, errors.New("VELVET_REMOTE_TRANSCODE_WORKERS entries must have the form name=URL with a valid worker name")
		}
		if seen[name] {
			return nil, fmt.Errorf("VELVET_REMOTE_TRANSCODE_WORKERS contains duplicate worker %q", name)
		}
		normalized, err := NormalizeBaseURL("VELVET_REMOTE_TRANSCODE_WORKERS", rawURL)
		if err != nil {
			return nil, err
		}
		seen[name] = true
		workers = append(workers, WorkerEndpoint{Name: name, URL: normalized})
	}
	return workers, nil
}

func NormalizeBaseURL(variable, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") ||
		parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return "", fmt.Errorf("%s must use http or https URLs with no userinfo, path, query or fragment", variable)
	}
	return strings.TrimRight(raw, "/"), nil
}

func validateListenAddr(variable, addr string) error {
	_, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s must be a host:port listen address", variable)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("%s must specify a valid TCP port", variable)
	}
	return nil
}

func parseKeysFile(variable, path string) (map[string][]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s could not be opened: %w", variable, err)
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxKeysFileBytes+1))
	defer clear(contents)
	if err != nil {
		return nil, fmt.Errorf("%s could not be read", variable)
	}
	if len(contents) > maxKeysFileBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", variable, maxKeysFileBytes)
	}
	return parseKeysString(variable, string(contents), true)
}

func parseKeysString(variable, raw string, fileMode bool) (map[string][]byte, error) {
	keys := map[string][]byte{}
	var entries []string
	if fileMode {
		entries = strings.Split(raw, "\n")
	} else {
		entries = strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
	}
	for _, item := range entries {
		line := strings.TrimSpace(item)
		if line == "" {
			continue
		}
		if fileMode && strings.HasPrefix(line, "#") {
			continue
		}
		name, secret, found := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		secret = strings.TrimSpace(secret)
		if !found || !remotedevice.ValidWorkerName(name) {
			return nil, fmt.Errorf("%s entries must have the form name=key with a valid worker name", variable)
		}
		if len(secret) < MinKeyLength {
			return nil, fmt.Errorf("%s key for worker %q must be at least %d characters", variable, name, MinKeyLength)
		}
		if _, dup := keys[name]; dup {
			return nil, fmt.Errorf("%s contains duplicate key for worker %q", variable, name)
		}
		keys[name] = []byte(secret)
	}
	return keys, nil
}

func readSingleKeyFile(variable, path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%s could not be opened: %w", variable, err)
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxSingleKeyBytes+1))
	defer clear(contents)
	if err != nil {
		return nil, fmt.Errorf("%s could not be read", variable)
	}
	if len(contents) > maxSingleKeyBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", variable, maxSingleKeyBytes)
	}
	secret := strings.TrimSpace(string(contents))
	if len(secret) < MinKeyLength {
		return nil, fmt.Errorf("%s must contain at least %d characters", variable, MinKeyLength)
	}
	return []byte(secret), nil
}

func parseBoolEnv(name string, fallback bool) (bool, error) {
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return false, fmt.Errorf("%s must be a valid boolean", name)
	}
	return parsed, nil
}

func parseIntEnv(name string, fallback int) (int, error) {
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer", name)
	}
	return parsed, nil
}

func parseHardwareDevicesEnv(name string) ([]hwgraph.DeviceSelector, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' })
	raw := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" && !seen[part] {
			seen[part] = true
			raw = append(raw, part)
		}
	}
	devices, err := hwgraph.ParseDeviceSelectors(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for _, device := range devices {
		if device.Backend == hwgraph.Software {
			return nil, fmt.Errorf("%s lists GPU devices; software is always available", name)
		}
	}
	return devices, nil
}

func loadRootCAs(variable, path string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s could not be read: %w", variable, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("%s contains no valid PEM certificates", variable)
	}
	return pool, nil
}

func ClientTLSConfig(variable, caFile string) (*tls.Config, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pool, err := loadRootCAs(variable, caFile)
		if err != nil {
			return nil, err
		}
		tlsConfig.RootCAs = pool
	}
	return tlsConfig, nil
}
