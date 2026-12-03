package remotetranscode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

const (
	defaultRelayMaxResumes   = 3
	defaultRelayResumeWindow = 30 * time.Second
	defaultRelayRetryDelay   = 50 * time.Millisecond
)

// Relay is the worker-local loopback HTTP server that FFmpeg reads from.
// It maps each active job's loopback URL to a signed upstream request against
// Velvet Server's source listener, verifies the server's Velvet-Proof, and
// resumes interrupted upstream reads without ever returning a truncated body.
type Relay struct {
	workerName string
	key        []byte
	serverURL  string
	client     *http.Client
	server     *http.Server
	listener   net.Listener
	done       chan struct{}

	mu    sync.RWMutex
	jobs  map[string]string // jobID -> sourceID
	usage map[string]*relayUsage

	maxResumes   int
	resumeWindow time.Duration
	retryDelay   time.Duration
	now          func() time.Time
}

// StartRelay starts a loopback source relay listening on 127.0.0.1:0.
func StartRelay(workerName string, key []byte, serverURL, caFile string) (*Relay, error) {
	normalized, err := remotetranscodeconfig.NormalizeBaseURL("VELVET_TRANSCODE_WORKER_SERVER_URL", serverURL)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := remotetranscodeconfig.ClientTLSConfig("VELVET_TRANSCODE_WORKER_CA_FILE", caFile)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext:           boundedReceiveDial(&net.Dialer{Timeout: 3 * time.Second}, sourceSocketBuffer),
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSClientConfig:       tlsCfg,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen transcode worker source relay: %w", err)
	}
	listener = boundedSendListener{Listener: listener, size: sourceSocketBuffer}
	relay := &Relay{
		workerName:   workerName,
		key:          append([]byte(nil), key...),
		serverURL:    normalized,
		client:       client,
		listener:     listener,
		done:         make(chan struct{}),
		jobs:         make(map[string]string),
		usage:        make(map[string]*relayUsage),
		maxResumes:   defaultRelayMaxResumes,
		resumeWindow: defaultRelayResumeWindow,
		retryDelay:   defaultRelayRetryDelay,
		now:          time.Now,
	}
	relay.server = &http.Server{
		Handler:           relay,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		defer close(relay.done)
		_ = relay.server.Serve(listener)
	}()
	return relay, nil
}

// Addr returns the relay's bound 127.0.0.1:<port> address.
func (relay *Relay) Addr() string {
	return relay.listener.Addr().String()
}

// JobURL returns the loopback HTTP URL FFmpeg uses for jobID.
func (relay *Relay) JobURL(jobID string) string {
	return "http://" + relay.Addr() + "/jobs/" + jobID + "/source"
}

// Register binds jobID to sourceID while the job is active; FFmpeg's reads
// pass through as it asks for them.
func (relay *Relay) Register(jobID, sourceID string) {
	relay.register(jobID, sourceID, false)
}

func (relay *Relay) register(jobID, sourceID string, windowed bool) {
	relay.mu.Lock()
	relay.jobs[jobID] = sourceID
	if relay.usage == nil {
		relay.usage = make(map[string]*relayUsage)
	}
	usage := &relayUsage{}
	if windowed {
		usage.streams = newReadStreams()
	}
	relay.usage[jobID] = usage
	relay.mu.Unlock()
}

// Unregister removes jobID so future requests for it return 404, and closes
// its open source windows.
func (relay *Relay) Unregister(jobID string) {
	relay.mu.Lock()
	usage := relay.usage[jobID]
	delete(relay.jobs, jobID)
	delete(relay.usage, jobID)
	relay.mu.Unlock()
	if usage != nil && usage.streams != nil {
		usage.streams.closeAll()
	}
}

// RelayUsage is what one job read through the relay: FFmpeg's requests, the
// bytes received from the source server and the bytes passed on to FFmpeg.
type RelayUsage struct {
	Requests, UpstreamBytes, DeliveredBytes int64
}

type relayUsage struct {
	requests, upstreamBytes, deliveredBytes atomic.Int64
	// streams, for a generation job, are its open source windows
	// (relay_window.go); nil passes every read through.
	streams *readStreams
}

// Usage is jobID's reads so far; zero once it is unregistered.
func (relay *Relay) Usage(jobID string) RelayUsage {
	relay.mu.RLock()
	usage := relay.usage[jobID]
	relay.mu.RUnlock()
	if usage == nil {
		return RelayUsage{}
	}
	return RelayUsage{Requests: usage.requests.Load(), UpstreamBytes: usage.upstreamBytes.Load(),
		DeliveredBytes: usage.deliveredBytes.Load()}
}

func (relay *Relay) usageOf(jobID string) *relayUsage {
	relay.mu.RLock()
	defer relay.mu.RUnlock()
	if usage := relay.usage[jobID]; usage != nil {
		return usage
	}
	return &relayUsage{}
}

// Close shuts down the loopback relay and releases upstream connections.
func (relay *Relay) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := relay.server.Shutdown(ctx)
	<-relay.done
	relay.client.CloseIdleConnections()
	return err
}

func (relay *Relay) clock() time.Time {
	if relay.now != nil {
		return relay.now()
	}
	return time.Now()
}

func (relay *Relay) lookup(jobID string) (string, bool) {
	relay.mu.RLock()
	sourceID, ok := relay.jobs[jobID]
	relay.mu.RUnlock()
	return sourceID, ok
}

func (relay *Relay) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rest, ok := strings.CutPrefix(request.URL.Path, "/jobs/")
	if !ok {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	jobID, ok := strings.CutSuffix(rest, "/source")
	if !ok || jobID == "" || strings.Contains(jobID, "/") {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	sourceID, active := relay.lookup(jobID)
	if !active {
		writer.WriteHeader(http.StatusNotFound)
		return
	}

	origRange := request.Header.Get("Range")
	origIfRange := request.Header.Get("If-Range")
	usage := relay.usageOf(jobID)
	if request.Method == http.MethodGet {
		usage.requests.Add(1)
		if usage.streams != nil {
			// A generation job reads one bounded range at a time, never a
			// whole file or an open-ended range.
			if !relay.serveWindowed(writer, request, sourceID, usage) {
				slog.Warn("refused a generation job's source request that is not one bounded range",
					"job_id", jobID, "range", origRange, "if_range", origIfRange != "")
				writer.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			}
			return
		}
	}

	resp, err := relay.fetchUpstream(request.Context(), request.Method, sourceID, origRange, origIfRange)
	if err != nil {
		writer.WriteHeader(http.StatusBadGateway)
		return
	}
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	for _, header := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Content-Type", "Last-Modified"} {
		if value := resp.Header.Get(header); value != "" {
			writer.Header().Set(header, value)
		}
	}
	writer.WriteHeader(resp.StatusCode)

	if request.Method == http.MethodHead {
		return
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		_, _ = io.Copy(writer, resp.Body)
		return
	}

	var startOffset, endOffset, totalSize int64
	var hasEnd bool
	expectedBytes := int64(-1)
	if resp.StatusCode == http.StatusPartialContent {
		start, end, total, parsed := parseContentRange(resp.Header.Get("Content-Range"))
		if !parsed {
			panic(http.ErrAbortHandler)
		}
		startOffset, endOffset, totalSize, hasEnd = start, end, total, true
		expectedBytes = end - start + 1
	} else if resp.ContentLength >= 0 {
		startOffset = 0
		expectedBytes = resp.ContentLength
		if expectedBytes > 0 {
			endOffset = expectedBytes - 1
			hasEnd = true
			totalSize = expectedBytes
		}
	}

	if expectedBytes == 0 {
		return
	}

	buffer := make([]byte, 32<<10)
	var copied int64
	resumes := 0
	var resumeDeadline time.Time
	currentBody := resp.Body
	resp.Body = nil
	defer func() {
		if currentBody != nil {
			_ = currentBody.Close()
		}
	}()

	for {
		n, readErr := currentBody.Read(buffer)
		if n > 0 {
			usage.upstreamBytes.Add(int64(n))
			if _, writeErr := writer.Write(buffer[:n]); writeErr != nil {
				return
			}
			copied += int64(n)
			usage.deliveredBytes.Add(int64(n))
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if expectedBytes < 0 || copied >= expectedBytes {
				return
			}
		}
		if request.Context().Err() != nil {
			return
		}
		_ = currentBody.Close()
		currentBody = nil

		// The resume budget is per burst of failures, not per response: FFmpeg
		// reads a whole film through one response, so a drop long after the
		// last burst ended starts a new budget instead of failing the stream.
		if now := relay.clock(); resumeDeadline.IsZero() || now.After(resumeDeadline) {
			resumeDeadline = now.Add(relay.resumeWindow)
			resumes = 0
		}

		resumed, nextBody := relay.resumeUpstream(
			request.Context(),
			sourceID,
			startOffset+copied,
			endOffset,
			totalSize,
			hasEnd,
			origIfRange,
			&resumes,
			resumeDeadline,
		)
		if !resumed {
			// Abort the downstream response so FFmpeg never mistakes a
			// truncated upstream read for a clean EOF.
			panic(http.ErrAbortHandler)
		}
		currentBody = nextBody
	}
}

func (relay *Relay) resumeUpstream(ctx context.Context, sourceID string, from, end, total int64,
	hasEnd bool, ifRange string, resumes *int, deadline time.Time) (bool, io.ReadCloser) {
	rangeHeader := fmt.Sprintf("bytes=%d-", from)
	if hasEnd {
		rangeHeader = fmt.Sprintf("bytes=%d-%d", from, end)
	}
	for *resumes < relay.maxResumes && !relay.clock().After(deadline) {
		if ctx.Err() != nil {
			return false, nil
		}
		if *resumes > 0 && relay.retryDelay > 0 {
			timer := time.NewTimer(relay.retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, nil
			case <-timer.C:
			}
		}
		*resumes++
		resp, err := relay.fetchUpstream(ctx, http.MethodGet, sourceID, rangeHeader, ifRange)
		if err != nil {
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			_ = resp.Body.Close()
			continue
		}
		gotStart, gotEnd, gotTotal, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || gotStart != from || (hasEnd && gotEnd != end) || (total > 0 && gotTotal != total) {
			_ = resp.Body.Close()
			continue
		}
		return true, resp.Body
	}
	return false, nil
}

func (relay *Relay) fetchUpstream(ctx context.Context, method, sourceID, rangeHeader, ifRange string) (*http.Response, error) {
	targetURL := relay.serverURL + "/v1/source/" + sourceID
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	if ifRange != "" {
		req.Header.Set("If-Range", ifRange)
	}
	nonce, err := SignRequest(req, relay.workerName, relay.key, DirWorkerToServer, nil, relay.clock())
	if err != nil {
		return nil, err
	}
	resp, err := relay.client.Do(req)
	if err != nil {
		return nil, err
	}
	if !VerifyProof(resp.Header.Get(ProofHeader), relay.key, ProofServerResponse, nonce) {
		_ = resp.Body.Close()
		return nil, errors.New("server response proof verification failed")
	}
	return resp, nil
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(header), "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	span, totalText, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false
	}
	startText, endText, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, 0, false
	}
	start, err1 := strconv.ParseInt(startText, 10, 64)
	end, err2 := strconv.ParseInt(endText, 10, 64)
	total, err3 := strconv.ParseInt(totalText, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || start < 0 || end < start || total <= end {
		return 0, 0, 0, false
	}
	return start, end, total, true
}
