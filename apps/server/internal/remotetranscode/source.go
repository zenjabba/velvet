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
	"sync/atomic"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

type sourceRegistration struct {
	worker  string
	jobID   string
	path    string
	info    os.FileInfo // the file as registered: its identity, size and modification time
	expires time.Time
	// ended closes when the grant is revoked or found expired, ending the
	// reads already in flight as well as refusing new ones.
	ended chan struct{}
	usage *sourceUsage
	// maxRange, when set, makes every GET name one bounded range of at most
	// maxRange bytes, with no If-Range: a generation job's grant, which
	// never reads more than its worker's relay asks for.
	maxRange int64
}

// SourceUsage is what a grant served: the worker's requests and the bytes
// read from the source file for them.
type SourceUsage struct {
	Requests, Bytes, FileSize int64
}

type sourceUsage struct {
	requests, bytes atomic.Int64
}

// errGrantEnded stops a source read whose grant was revoked or expired.
var errGrantEnded = errors.New("remote transcode source grant ended")

// grantReader serves a registered file only while its grant lasts: a read
// that started before the run ended must not continue after it.
type grantReader struct {
	file    *os.File
	ended   <-chan struct{}
	expires time.Time
	now     func() time.Time
	usage   *sourceUsage
}

func (reader *grantReader) live() error {
	select {
	case <-reader.ended:
		return errGrantEnded
	default:
	}
	if !reader.now().Before(reader.expires) {
		return errGrantEnded
	}
	return nil
}

func (reader *grantReader) Read(buffer []byte) (int, error) {
	if err := reader.live(); err != nil {
		return 0, err
	}
	n, err := reader.file.Read(buffer)
	if reader.usage != nil {
		reader.usage.bytes.Add(int64(n))
	}
	return n, err
}

func (reader *grantReader) Seek(offset int64, whence int) (int64, error) {
	if err := reader.live(); err != nil {
		return 0, err
	}
	return reader.file.Seek(offset, whence)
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
	return registry.register(sourceID, worker, jobID, path, expires, 0)
}

// RegisterBounded is Register for a grant whose every GET must name one
// bounded range of at most maxRange bytes; any other GET is refused with 416.
func (registry *SourceRegistry) RegisterBounded(sourceID, worker, jobID, path string, expires time.Time,
	maxRange int64) error {
	if maxRange <= 0 {
		return errors.New("a bounded source grant needs a positive range bound")
	}
	return registry.register(sourceID, worker, jobID, path, expires, maxRange)
}

func (registry *SourceRegistry) register(sourceID, worker, jobID, path string, expires time.Time,
	maxRange int64) error {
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
			registry.endLocked(id, entry)
		}
	}
	if prior, exists := registry.entries[sourceID]; exists {
		registry.endLocked(sourceID, prior)
	}
	registry.entries[sourceID] = sourceRegistration{
		worker:   worker,
		jobID:    jobID,
		path:     path,
		info:     info,
		expires:  expires,
		ended:    make(chan struct{}),
		usage:    &sourceUsage{},
		maxRange: maxRange,
	}
	return nil
}

// RevokeUsage is Revoke, returning what the grant served.
func (registry *SourceRegistry) RevokeUsage(sourceID string) SourceUsage {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	entry, ok := registry.entries[sourceID]
	if !ok {
		return SourceUsage{}
	}
	registry.endLocked(sourceID, entry)
	return SourceUsage{Requests: entry.usage.requests.Load(), Bytes: entry.usage.bytes.Load(),
		FileSize: entry.info.Size()}
}

// endLocked removes a grant and ends the reads in flight under it.
func (registry *SourceRegistry) endLocked(sourceID string, entry sourceRegistration) {
	delete(registry.entries, sourceID)
	close(entry.ended)
}

// Revoke removes sourceID immediately: later worker requests return 404, and
// reads already in flight stop.
func (registry *SourceRegistry) Revoke(sourceID string) {
	registry.mu.Lock()
	if entry, ok := registry.entries[sourceID]; ok {
		registry.endLocked(sourceID, entry)
	}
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
		registry.endLocked(sourceID, entry)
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
		key, hasKey := auth.Key(worker)
		if !hasKey {
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Every response to an authenticated request carries the proof, so the
		// worker's relay can tell a real 404 (grant ended) from a forged one.
		writer.Header().Set(ProofHeader, ComputeProof(key, ProofServerResponse, nonce))
		writer.Header().Set("Cache-Control", "no-store")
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
		if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, entry.info) ||
			info.Size() != entry.info.Size() || !info.ModTime().Equal(entry.info.ModTime()) {
			slog.Warn("remote transcode source changed after registration", "worker", worker)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if request.Method == http.MethodGet && entry.maxRange > 0 {
			start, end, bounded := parseBoundedRange(request.Header.Get("Range"))
			if !bounded || end-start+1 > entry.maxRange || request.Header.Get("If-Range") != "" {
				writer.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", entry.info.Size()))
				writer.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
		}
		if request.Method == http.MethodGet && entry.usage != nil {
			entry.usage.requests.Add(1)
		}
		source := &grantReader{file: file, ended: entry.ended, expires: entry.expires, now: registry.clock,
			usage: entry.usage}
		http.ServeContent(writer, request, filepath.Base(entry.path), entry.info.ModTime(), source)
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
		addr = remotetranscodeconfig.DefaultSourceAddr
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
		listener = tls.NewListener(boundedSendListener{Listener: listener, size: sourceSocketBuffer}, tlsConfig)
	} else {
		listener = boundedSendListener{Listener: listener, size: sourceSocketBuffer}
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
