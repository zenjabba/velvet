package remotetranscode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/mediaruntime"
	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

const (
	pollInterval = 30 * time.Second
	pollTimeout  = 5 * time.Second
	maxCapsBytes = 1 << 20 // 1 MiB
)

type workerState int

const (
	workerUnknown workerState = iota
	workerAccepted
	workerRejected
	workerDown
)

type workerEntry struct {
	name         string
	url          string
	key          []byte
	state        workerState
	rejectReason string
	downReason   string
	caps         CapabilitiesResponse
	activeJobs   int
}

// Pool tracks configured remote transcode workers, polls their capabilities,
// exposes their eligible playback encoders, and starts remote jobs.
type Pool struct {
	cfg        remotetranscodeconfig.ServerConfig
	sources    *SourceRegistry
	identity   func() mediaruntime.Identity
	graphBuild func() hwgraph.Build
	pollClient *http.Client
	jobClient  *http.Client

	mu          sync.Mutex
	order       []*workerEntry
	byName      map[string]*workerEntry
	idleTimeout time.Duration
	now         func() time.Time
	// generationSlots holds each remote device's one generation job slot.
	generationSlots map[string]chan struct{}
	// onGenerationReads, when set (by tests), is told what each generation
	// job's grant served.
	onGenerationReads func(SourceUsage)

	pollCancel context.CancelFunc
	pollDone   chan struct{}
}

// NewPool creates a Pool from a validated remotetranscodeconfig.ServerConfig.
func NewPool(cfg remotetranscodeconfig.ServerConfig, sources *SourceRegistry, identity func() mediaruntime.Identity,
	graphBuild func() hwgraph.Build) (*Pool, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if sources == nil {
		sources = NewSourceRegistry()
	}
	tlsCfg, err := remotetranscodeconfig.ClientTLSConfig("VELVET_REMOTE_TRANSCODE_CA_FILE", cfg.CAFile)
	if err != nil {
		return nil, err
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed")
	}
	pollTransport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: pollTimeout,
		TLSClientConfig:       tlsCfg.Clone(),
	}
	jobTransport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSClientConfig:       tlsCfg.Clone(),
	}
	pool := &Pool{
		cfg:        cfg,
		sources:    sources,
		identity:   identity,
		graphBuild: graphBuild,
		pollClient: &http.Client{Transport: pollTransport, CheckRedirect: noRedirect},
		jobClient:  &http.Client{Transport: jobTransport, CheckRedirect: noRedirect},
		order:      make([]*workerEntry, 0, len(cfg.Workers)),
		byName:     make(map[string]*workerEntry, len(cfg.Workers)),
		now:        time.Now,
	}
	for _, endpoint := range cfg.Workers {
		normalized, _ := remotetranscodeconfig.NormalizeBaseURL("VELVET_REMOTE_TRANSCODE_WORKERS", endpoint.URL)
		entry := &workerEntry{
			name: endpoint.Name,
			url:  normalized,
			key:  append([]byte(nil), endpoint.Key...),
		}
		pool.order = append(pool.order, entry)
		pool.byName[entry.name] = entry
	}
	return pool, nil
}

// StartPolling begins polling all configured workers immediately and then every
// 30 seconds until Close is called.
func (pool *Pool) StartPolling(ctx context.Context) {
	pool.mu.Lock()
	if pool.pollCancel != nil {
		pool.mu.Unlock()
		return
	}
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	pool.pollCancel = cancel
	pool.pollDone = done
	pool.mu.Unlock()

	go func() {
		defer close(done)
		pool.PollOnce(pollCtx)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-ticker.C:
				pool.PollOnce(pollCtx)
			}
		}
	}()
}

// Close stops polling and releases idle HTTP connections.
func (pool *Pool) Close() error {
	pool.mu.Lock()
	cancel := pool.pollCancel
	done := pool.pollDone
	pool.pollCancel = nil
	pool.pollDone = nil
	pool.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	pool.pollClient.CloseIdleConnections()
	pool.jobClient.CloseIdleConnections()
	return nil
}

// PollOnce queries /v1/capabilities on every configured worker once.
func (pool *Pool) PollOnce(ctx context.Context) {
	var wg sync.WaitGroup
	for _, entry := range pool.order {
		wg.Add(1)
		go func(worker *workerEntry) {
			defer wg.Done()
			pool.pollWorker(ctx, worker)
		}(entry)
	}
	wg.Wait()
}

func (pool *Pool) clock() time.Time {
	if pool.now != nil {
		return pool.now()
	}
	return time.Now()
}

func (pool *Pool) effectiveIdleTimeout() time.Duration {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.idleTimeout > 0 {
		return pool.idleTimeout
	}
	return DefaultIdleTimeout
}

// SetIdleTimeout overrides the job stream idle deadline (for tests).
func (pool *Pool) SetIdleTimeout(timeout time.Duration) {
	pool.mu.Lock()
	pool.idleTimeout = timeout
	pool.mu.Unlock()
}

func (pool *Pool) pollWorker(ctx context.Context, worker *workerEntry) {
	reqCtx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, worker.url+"/v1/capabilities", nil)
	if err != nil {
		pool.markDown(worker.name, "build capabilities request failed")
		return
	}
	nonce, err := SignRequest(request, worker.name, worker.key, DirServerToWorker, nil, pool.clock())
	if err != nil {
		pool.markDown(worker.name, "sign capabilities request failed")
		return
	}
	response, err := pool.pollClient.Do(request)
	if err != nil {
		if ctx.Err() == nil {
			pool.markDown(worker.name, "capabilities request failed")
		}
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		pool.markDown(worker.name, "authentication failed")
		return
	}
	if !VerifyProof(response.Header.Get(ProofHeader), worker.key, ProofWorkerResponse, nonce) {
		pool.markDown(worker.name, "invalid response proof")
		return
	}
	if response.StatusCode != http.StatusOK {
		pool.markDown(worker.name, fmt.Sprintf("unexpected status %d", response.StatusCode))
		return
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxCapsBytes+1))
	if err != nil || len(body) > maxCapsBytes {
		pool.markDown(worker.name, "malformed capabilities response")
		return
	}
	var caps CapabilitiesResponse
	if err := json.Unmarshal(body, &caps); err != nil {
		pool.markDown(worker.name, "malformed capabilities JSON")
		return
	}
	pool.applyCapabilities(worker, caps)
}

func (pool *Pool) applyCapabilities(worker *workerEntry, caps CapabilitiesResponse) {
	reason := pool.rejectionReason(caps)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	previous := worker.state
	if reason != "" {
		changed := previous != workerRejected || worker.rejectReason != reason
		worker.state = workerRejected
		worker.rejectReason = reason
		worker.downReason = ""
		worker.caps = CapabilitiesResponse{}
		if changed {
			slog.Warn("remote transcode worker rejected", "worker", worker.name, "reason", reason)
		}
		return
	}
	worker.state = workerAccepted
	worker.rejectReason = ""
	worker.downReason = ""
	worker.caps = caps
	if previous == workerDown {
		slog.Info("remote transcode worker is back up", "worker", worker.name,
			"devices", len(caps.Devices), "max_jobs", caps.MaxJobs)
	} else if previous != workerAccepted {
		slog.Info("remote transcode worker accepted", "worker", worker.name,
			"devices", len(caps.Devices), "max_jobs", caps.MaxJobs)
	}
}

func (pool *Pool) rejectionReason(caps CapabilitiesResponse) string {
	if pool.identity == nil {
		return "server_runtime_unknown"
	}
	serverIdentity := pool.identity()
	if serverIdentity.State != mediaruntime.StateIdentified || serverIdentity.Error != "" ||
		serverIdentity.Version == "" || serverIdentity.BuildConfiguration == "" {
		return "server_runtime_unknown"
	}
	if caps.Protocol != ProtocolVersion {
		return "unsupported_protocol"
	}
	if !caps.Ready {
		return "worker_not_ready"
	}
	if caps.Runtime.Version != serverIdentity.Version ||
		caps.Runtime.BuildConfiguration != serverIdentity.BuildConfiguration {
		return "runtime_mismatch"
	}
	if caps.MaxJobs < 1 {
		return "invalid_max_jobs"
	}
	return ""
}

func (pool *Pool) markDown(name, reason string) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	worker, ok := pool.byName[name]
	if !ok {
		return
	}
	changed := worker.state != workerDown || worker.downReason != reason
	worker.state = workerDown
	worker.downReason = reason
	worker.rejectReason = ""
	if changed {
		slog.Warn("remote transcode worker marked down", "worker", worker.name, "reason", reason)
	}
}

// Encoders returns every eligible playback hardware encoder of every accepted,
// up worker that has capacity below its maxJobs as counted by the server.
func (pool *Pool) Encoders() []generatedassets.Capability {
	build := hwgraph.AnyBuild
	if pool.graphBuild != nil {
		build = pool.graphBuild()
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	var encoders []generatedassets.Capability
	for _, worker := range pool.order {
		if worker.state != workerAccepted || worker.activeJobs >= worker.caps.MaxJobs {
			continue
		}
		for _, device := range worker.caps.Devices {
			backend := hwgraph.Backend(device.Backend)
			if !slices.Contains(hwgraph.PlaybackOrder, backend) || !build.HasEncoder(hwgraph.HardwareEncoder(backend)) {
				continue
			}
			encoders = append(encoders, generatedassets.Capability{
				Key:             "playback-sensed:remote:" + worker.name + ":" + device.Backend + ":" + device.DeviceID,
				DeviceID:        "remote:" + worker.name + ":" + device.DeviceID,
				RuntimeSelector: remotedevice.Selector(worker.name, device.Selector),
				Backend:         device.Backend,
				Operation:       "transcode",
				Packaged:        true,
				Visible:         true,
				Usable:          true,
				Healthy:         true,
				Eligible:        true,
			})
		}
	}
	return encoders
}

// EncodeMode returns the proven encoder mode for a remote selector, along with
// whether selector is a remote selector at all.
func (pool *Pool) EncodeMode(executor, selector string) (mode string, remote bool) {
	workerName, local, ok := remotedevice.Split(selector)
	if !ok {
		return "", false
	}
	wantBackend := hwgraph.ForHWAccel(executor)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	worker, exists := pool.byName[workerName]
	if !exists || worker.state != workerAccepted {
		return "", true
	}
	for _, device := range worker.caps.Devices {
		if hwgraph.ForHWAccel(device.Backend) == wantBackend && device.Selector == local {
			return device.EncodeMode, true
		}
	}
	return "", true
}

// CPUDecodeReady reports whether a remote device passed its CPU-decode
// GPU-encode probe on the worker, along with whether selector is remote.
func (pool *Pool) CPUDecodeReady(executor, selector string) (ready, remote bool) {
	workerName, local, ok := remotedevice.Split(selector)
	if !ok {
		return false, false
	}
	wantBackend := hwgraph.ForHWAccel(executor)
	pool.mu.Lock()
	defer pool.mu.Unlock()
	worker, exists := pool.byName[workerName]
	if !exists || worker.state != workerAccepted {
		return false, true
	}
	for _, device := range worker.caps.Devices {
		if hwgraph.ForHWAccel(device.Backend) == wantBackend && device.Selector == local {
			return device.CPUDecodeReady, true
		}
	}
	return false, true
}

// SoftwareWorker chooses the accepted, up worker with capacity and the fewest
// active jobs when remote software encoding is enabled.
func (pool *Pool) SoftwareWorker() (worker string, threads int, ok bool) {
	if !pool.cfg.Software {
		return "", 0, false
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	var best *workerEntry
	for _, entry := range pool.order {
		if entry.state != workerAccepted || entry.activeJobs >= entry.caps.MaxJobs {
			continue
		}
		if best == nil || entry.activeJobs < best.activeJobs {
			best = entry
		}
	}
	if best == nil {
		return "", 0, false
	}
	return best.name, max(1, best.caps.SoftwareThreads), true
}

// WorkerDown reports whether the named worker is currently marked down.
func (pool *Pool) WorkerDown(name string) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	worker, ok := pool.byName[name]
	return ok && worker.state == workerDown
}
