package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/application"
	"github.com/Velvet-Project/velvet-server/internal/backup"
	"github.com/Velvet-Project/velvet-server/internal/buildinfo"
	"github.com/Velvet-Project/velvet-server/internal/config"
	"github.com/Velvet-Project/velvet-server/internal/extensions"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscode"
	"github.com/Velvet-Project/velvet-server/internal/storage"
)

func main() {
	os.Exit(runCommand(os.Args[1:], os.Stdout, os.Stderr, run))
}

const usage = `usage:
  velvet-server                      start the server (configured through VELVET_* environment)
  velvet-server transcode-worker     start a remote GPU transcode worker (VELVET_TRANSCODE_WORKER_*)
  velvet-server version              print build metadata as JSON and exit
  velvet-server healthcheck <readiness-url>
  velvet-server backup create|list|plan|apply <library-id> [...]
  velvet-server extension-worker [...]
  velvet-server help                 print this message
`

// runCommand dispatches the binary's arguments and returns its exit status. With no arguments it
// starts the server through serve, as the image's entrypoint expects. An argument it does not
// recognize is a usage error (status 2) rather than a second server: the image has no shell, so
// asking it anything must never start one by accident.
func runCommand(arguments []string, stdout, stderr io.Writer, serve func() error) int {
	var err error
	switch {
	case len(arguments) == 0:
		err = serve()
	case arguments[0] == "version":
		if len(arguments) != 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		err = writeVersion(stdout)
	case arguments[0] == "help" || arguments[0] == "-h" || arguments[0] == "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case arguments[0] == "healthcheck":
		err = runHealthcheck(arguments[1:])
	case arguments[0] == "extension-worker":
		err = runExtensionWorker(arguments[1:])
	case arguments[0] == "transcode-worker":
		if len(arguments) != 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		err = runTranscodeWorker()
	case arguments[0] == "backup":
		err = runBackupCommand(arguments[1:])
	default:
		fmt.Fprintf(stderr, "velvet-server: unknown argument %q\n\n%s", arguments[0], usage)
		return 2
	}
	if err != nil {
		slog.Error("velvet server stopped", "error", err)
		return 1
	}
	return 0
}

// versionInfo is what `velvet-server version` prints: the metadata release builds stamp in
// through -ldflags plus the Go toolchain and target the binary was built for.
type versionInfo struct {
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	BuiltAt     string `json:"builtAt"`
	PackageType string `json:"packageType"`
	GoVersion   string `json:"goVersion"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
}

func currentVersion() versionInfo {
	info := buildinfo.Current()
	return versionInfo{
		Version:     info.Version,
		Commit:      info.Commit,
		BuiltAt:     info.BuiltAt,
		PackageType: buildinfo.PackageType,
		GoVersion:   runtime.Version(),
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
	}
}

// writeVersion prints one JSON object and touches no configuration, storage or network.
func writeVersion(stdout io.Writer) error {
	return json.NewEncoder(stdout).Encode(currentVersion())
}

func runBackupCommand(arguments []string) error {
	if len(arguments) < 2 {
		return fmt.Errorf("usage: velvet-server backup create|list|plan|apply <library-id> [...]")
	}
	configuration, err := config.Load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	database, err := storage.Open(ctx, storage.Config{DSN: configuration.DatabaseDSN})
	if err != nil {
		return err
	}
	defer database.Close()
	var registry *extensions.Registry
	if configuration.ExtensionRoot != "" {
		registry, err = extensions.NewRegistry(configuration.ExtensionRoot)
		if err != nil {
			return err
		}
	}
	service, err := backup.New(database, backup.Config{Root: configuration.BackupRoot, ManagedMediaRoot: configuration.ManagedMediaRoot, DatabaseDriver: configuration.DatabaseDriver, BuildVersion: buildinfo.Version, EncryptionKey: configuration.BackupEncryptionKey, Extensions: registry})
	if err != nil {
		return err
	}
	command, libraryID := arguments[0], arguments[1]
	var output any
	switch command {
	case "list":
		output, err = service.List(ctx, libraryID)
	case "create":
		request := backup.CreateRequest{}
		for _, arg := range arguments[2:] {
			switch arg {
			case "--encrypt":
				request.Encrypted = true
			case "--include-managed-media":
				request.IncludeManagedMedia = true
			default:
				return fmt.Errorf("unknown backup option %q", arg)
			}
		}
		output, err = service.Create(ctx, libraryID, request)
	case "plan":
		if len(arguments) < 3 {
			return fmt.Errorf("usage: velvet-server backup plan <library-id> <backup-id> [--source-remap=old=new] [--path-remap=old=new]")
		}
		request := backup.RestoreRequest{SourceRemap: map[string]string{}, PathRemap: map[string]string{}}
		for _, argument := range arguments[3:] {
			name, value, found := strings.Cut(argument, "=")
			if !found {
				return fmt.Errorf("invalid restore remap %q", argument)
			}
			from, to, found := strings.Cut(value, "=")
			if !found || strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" {
				return fmt.Errorf("invalid restore remap %q", argument)
			}
			switch name {
			case "--source-remap":
				request.SourceRemap[from] = to
			case "--path-remap":
				request.PathRemap[from] = to
			default:
				return fmt.Errorf("unknown restore option %q", name)
			}
		}
		output, err = service.PlanRestore(ctx, libraryID, arguments[2], request)
	case "apply":
		if len(arguments) != 4 {
			return fmt.Errorf("usage: velvet-server backup apply <library-id> <restore-id> <confirmation>")
		}
		output, err = service.ApplyRestore(ctx, libraryID, arguments[2], arguments[3])
	default:
		return fmt.Errorf("unknown backup command %q", command)
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(output)
}

func runExtensionWorker(arguments []string) error {
	return extensions.RunWorkerCommand(context.Background(), arguments, os.Stdin, os.Stdout, os.Stderr)
}

func runTranscodeWorker() error {
	return remotetranscode.RunWorker()
}

func runHealthcheck(arguments []string) error {
	if len(arguments) != 1 {
		return fmt.Errorf("usage: velvet-server healthcheck <readiness-url>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return checkHealth(ctx, arguments[0])
}

func checkHealth(ctx context.Context, url string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("create health request: %w", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("request readiness: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("readiness returned status %d", response.StatusCode)
	}
	return nil
}

func run() error {
	configuration, err := config.Load()
	if err != nil {
		return err
	}

	logger := newLogger(configuration.LogLevel)
	slog.SetDefault(logger)

	// Large libraries may need several minutes to reconcile accumulated provider
	// claims and recover durable work before the readiness endpoint can start.
	applicationContext, cancelApplication := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelApplication()
	app, err := application.New(applicationContext, configuration, buildinfo.Current())
	if err != nil {
		return err
	}
	defer func() {
		if err := app.Close(); err != nil {
			logger.Error("close Velvet Server", "error", err)
		}
	}()

	server := &http.Server{
		Addr:              configuration.HTTPAddress,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	serveErrors := make(chan error, 1)
	go func() {
		logger.Info("starting Velvet Server", "address", server.Addr, "version", buildinfo.Version)
		serveErrors <- server.ListenAndServe()
	}()

	shutdownSignal, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case <-shutdownSignal.Done():
		app.StopAcceptingTraffic()
		shutdownContext, cancel := context.WithTimeout(context.Background(), configuration.ShutdownTimeout)
		defer cancel()
		logger.Info("shutting down Velvet Server")
		return server.Shutdown(shutdownContext)
	case serveError := <-serveErrors:
		if errors.Is(serveError, http.ErrServerClosed) {
			return nil
		}
		return serveError
	}
}

func newLogger(level string) *slog.Logger {
	logLevel := slog.LevelInfo
	switch level {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
}
