// Package remotetranscode implements the server-side pool, source server and
// worker-side runtime for offloading playback FFmpeg transcodes over HTTP(S).
package remotetranscode

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

const (
	authVersion = "velvet-remote-transcode-v1"
	authScheme  = "Velvet-HMAC-SHA256"

	// ProofHeader carries the responder's HMAC proof bound to the request nonce.
	ProofHeader = "Velvet-Proof"

	// Request signing directions.
	DirServerToWorker = "server-to-worker"
	DirWorkerToServer = "worker-to-server"

	// Response proof kinds.
	ProofWorkerResponse = "worker-response"
	ProofServerResponse = "server-response"

	// MinKeyLength is the minimum accepted pre-shared key length.
	MinKeyLength = remotetranscodeconfig.MinKeyLength

	maxClockSkew          = 120 * time.Second
	replayTTL             = 5 * time.Minute
	defaultReplayCapacity = 100_000
	nonceBytes            = 16
)

// canonicalRequestText is what a request signature covers. The worker name is
// part of it, so a signature proves the name it claims and not only a key.
func canonicalRequestText(worker, direction, method, requestURI, ts, nonce string, body []byte) string {
	digest := sha256.Sum256(body)
	return strings.Join([]string{
		authVersion,
		worker,
		direction,
		method,
		requestURI,
		ts,
		nonce,
		hex.EncodeToString(digest[:]),
	}, "\n")
}

func computeHMAC(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(message))
	return mac.Sum(nil)
}

// SignRequest attaches an HMAC-SHA256 Authorization header to request and
// returns the generated nonce so the caller can verify the response proof.
func SignRequest(request *http.Request, worker string, key []byte, direction string, body []byte, now time.Time) (string, error) {
	if !remotedevice.ValidWorkerName(worker) {
		return "", errors.New("invalid remote transcode worker name")
	}
	if len(key) < MinKeyLength {
		return "", errors.New("remote transcode key is too short")
	}
	var rawNonce [nonceBytes]byte
	if _, err := rand.Read(rawNonce[:]); err != nil {
		return "", fmt.Errorf("generate request nonce: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(rawNonce[:])
	ts := strconv.FormatInt(now.Unix(), 10)
	text := canonicalRequestText(worker, direction, request.Method, request.URL.RequestURI(), ts, nonce, body)
	sig := base64.RawURLEncoding.EncodeToString(computeHMAC(key, text))
	request.Header.Set("Authorization", fmt.Sprintf("%s key=%s,ts=%s,nonce=%s,sig=%s",
		authScheme, worker, ts, nonce, sig))
	return nonce, nil
}

// ComputeProof returns the Velvet-Proof header value for a response.
func ComputeProof(key []byte, kind, nonce string) string {
	message := authVersion + "\n" + kind + "\n" + nonce
	return base64.RawURLEncoding.EncodeToString(computeHMAC(key, message))
}

// VerifyProof validates a Velvet-Proof response header in constant time.
func VerifyProof(header string, key []byte, kind, nonce string) bool {
	if len(key) < MinKeyLength || nonce == "" {
		return false
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	expected := computeHMAC(key, authVersion+"\n"+kind+"\n"+nonce)
	return hmac.Equal(got, expected)
}

type replayCache struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	entries  map[string]time.Time
}

func newReplayCache(capacity int, ttl time.Duration) *replayCache {
	if capacity <= 0 {
		capacity = defaultReplayCapacity
	}
	if ttl <= 0 {
		ttl = replayTTL
	}
	return &replayCache{
		capacity: capacity,
		ttl:      ttl,
		entries:  make(map[string]time.Time),
	}
}

func (cache *replayCache) add(key string, now time.Time) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if expires, seen := cache.entries[key]; seen && now.Before(expires) {
		return false
	}
	if len(cache.entries) >= cache.capacity {
		for existing, expires := range cache.entries {
			if !now.Before(expires) {
				delete(cache.entries, existing)
			}
		}
		if len(cache.entries) >= cache.capacity {
			return false
		}
	}
	cache.entries[key] = now.Add(cache.ttl)
	return true
}

// Authenticator verifies signed requests and prevents replay within replayTTL.
type Authenticator struct {
	keys   map[string][]byte
	now    func() time.Time
	replay *replayCache
}

// NewAuthenticator builds an Authenticator for the provided worker-to-key map.
func NewAuthenticator(keys map[string][]byte) *Authenticator {
	copied := make(map[string][]byte, len(keys))
	for name, key := range keys {
		copied[name] = append([]byte(nil), key...)
	}
	return &Authenticator{
		keys:   copied,
		now:    time.Now,
		replay: newReplayCache(defaultReplayCapacity, replayTTL),
	}
}

// Key returns a copy of the worker's key if present.
func (auth *Authenticator) Key(worker string) ([]byte, bool) {
	key, ok := auth.keys[worker]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), key...), true
}

func (auth *Authenticator) clock() time.Time {
	if auth.now != nil {
		return auth.now()
	}
	return time.Now()
}

// VerifyRequest checks the Authorization header, timestamp window, HMAC and
// replay cache. On failure it returns ok=false without disclosing details.
func (auth *Authenticator) VerifyRequest(request *http.Request, direction string, body []byte) (worker, nonce string, ok bool) {
	header := strings.TrimSpace(request.Header.Get("Authorization"))
	params, found := strings.CutPrefix(header, authScheme+" ")
	if !found {
		return "", "", false
	}
	fields := map[string]string{}
	for _, part := range strings.Split(params, ",") {
		name, value, hasEq := strings.Cut(strings.TrimSpace(part), "=")
		if !hasEq || name == "" || value == "" {
			return "", "", false
		}
		if _, dup := fields[name]; dup {
			return "", "", false
		}
		fields[name] = value
	}
	if len(fields) != 4 {
		return "", "", false
	}
	worker = fields["key"]
	tsText := fields["ts"]
	nonce = fields["nonce"]
	sigText := fields["sig"]
	if !remotedevice.ValidWorkerName(worker) || tsText == "" || nonce == "" || sigText == "" {
		return "", "", false
	}
	ts, err := strconv.ParseInt(tsText, 10, 64)
	if err != nil {
		return "", "", false
	}
	now := auth.clock()
	skew := now.Sub(time.Unix(ts, 0))
	if skew < 0 {
		skew = -skew
	}
	if skew > maxClockSkew {
		return "", "", false
	}
	decodedNonce, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil || len(decodedNonce) != nonceBytes || base64.RawURLEncoding.EncodeToString(decodedNonce) != nonce {
		return "", "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil || len(sig) != sha256.Size {
		return "", "", false
	}
	key, exists := auth.keys[worker]
	if !exists || len(key) < MinKeyLength {
		return "", "", false
	}
	text := canonicalRequestText(worker, direction, request.Method, request.URL.RequestURI(), tsText, nonce, body)
	expected := computeHMAC(key, text)
	if !hmac.Equal(sig, expected) {
		return "", "", false
	}
	if !auth.replay.add(worker+"\x00"+nonce, now) {
		return "", "", false
	}
	return worker, nonce, true
}
