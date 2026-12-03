package remotetranscode

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type sourceRegistration struct {
	worker  string
	jobID   string
	path    string
	size    int64
	modTime time.Time
	expires time.Time
}

// SourceRegistry holds active, per-job source file grants served to transcode
// workers over the dedicated source listener.
type SourceRegistry struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]sourceRegistration
}

// NewSourceRegistry creates an empty SourceRegistry.
func NewSourceRegistry() *SourceRegistry {
	return &SourceRegistry{
		now:     time.Now,
		entries: make(map[string]sourceRegistration),
	}
}

func (registry *SourceRegistry) clock() time.Time {
	if registry.now != nil {
		return registry.now()
	}
	return time.Now()
}

// Register grants worker access to path under sourceID until expires, pinning
// the file's size and modification time at registration.
func (registry *SourceRegistry) Register(sourceID, worker, jobID, path string, expires time.Time) error {
	if !ValidOpaqueID(sourceID) {
		return errors.New("invalid source registration ID")
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat remote transcode source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("remote transcode source is not a regular file")
	}
	now := registry.clock()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for id, entry := range registry.entries {
		if !now.Before(entry.expires) {
			delete(registry.entries, id)
		}
	}
	registry.entries[sourceID] = sourceRegistration{
		worker:  worker,
		jobID:   jobID,
		path:    path,
		size:    info.Size(),
		modTime: info.ModTime(),
		expires: expires,
	}
	return nil
}

// Revoke removes sourceID immediately so subsequent worker requests return 404.
func (registry *SourceRegistry) Revoke(sourceID string) {
	registry.mu.Lock()
	delete(registry.entries, sourceID)
	registry.mu.Unlock()
}

func (registry *SourceRegistry) lookup(sourceID, worker string, now time.Time) (sourceRegistration, bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry, ok := registry.entries[sourceID]
	if !ok {
		return sourceRegistration{}, false
	}
	if !now.Before(entry.expires) {
		delete(registry.entries, sourceID)
		return sourceRegistration{}, false
	}
	if entry.worker != worker {
		return sourceRegistration{}, false
	}
	return entry, true
}

// SourceHandler returns the HTTP handler for the dedicated source listener.
// It serves only GET and HEAD under /v1/source/<sourceId>; everything else is 404.
func SourceHandler(registry *SourceRegistry, auth *Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/source/", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			writer.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		worker, nonce, ok := auth.VerifyRequest(request, DirWorkerToServer, nil)
		if !ok {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		sourceID := strings.TrimPrefix(request.URL.Path, "/v1/source/")
		if sourceID == "" || strings.Contains(sourceID, "/") {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		entry, found := registry.lookup(sourceID, worker, registry.clock())
		if !found {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		file, err := os.Open(entry.path)
		if err != nil {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != entry.size || !info.ModTime().Equal(entry.modTime) {
			slog.Warn("remote transcode source changed after registration", "worker", worker)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		key, hasKey := auth.Key(worker)
		if !hasKey {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set(ProofHeader, ComputeProof(key, ProofServerResponse, nonce))
		http.ServeContent(writer, request, filepath.Base(entry.path), entry.modTime, file)
	})
	return mux
}

// SourceServer runs the dedicated HTTP(S) source listener without a
// WriteTimeout so long Range streams are never cut short.
type SourceServer struct {
	server   *http.Server
	listener net.Listener
	done     chan struct{}
}

// StartSourceServer binds addr and begins serving registered sources.
func StartSourceServer(addr, certFile, keyFile string, registry *SourceRegistry, auth *Authenticator) (*SourceServer, error) {
	if addr == "" {
		addr = DefaultSourceAddr
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen remote transcode source server on %s: %w", addr, err)
	}
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			_ = listener.Close()
			return nil, fmt.Errorf("load remote transcode source TLS key pair: %w", err)
		}
		tlsConfig := &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
		listener = tls.NewListener(listener, tlsConfig)
	}
	httpServer := &http.Server{
		Handler:           SourceHandler(registry, auth),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	sourceServer := &SourceServer{
		server:   httpServer,
		listener: listener,
		done:     make(chan struct{}),
	}
	go func() {
		defer close(sourceServer.done)
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("remote transcode source server stopped", "error", err)
		}
	}()
	return sourceServer, nil
}

// Addr returns the listener's bound network address.
func (server *SourceServer) Addr() string {
	return server.listener.Addr().String()
}

// Close shuts down the source listener and waits for active handlers to finish.
func (server *SourceServer) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := server.server.Shutdown(ctx)
	<-server.done
	return err
}
