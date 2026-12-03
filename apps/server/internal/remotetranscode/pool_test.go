package remotetranscode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/mediaruntime"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscodeconfig"
)

type fakeCapsWorker struct {
	mu       sync.Mutex
	key      []byte
	caps     CapabilitiesResponse
	status   int
	badProof bool
	raw      string
}

func (f *fakeCapsWorker) handler(name string) http.Handler {
	auth := NewAuthenticator(map[string][]byte{name: f.key})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, nonce, ok := auth.VerifyRequest(r, DirServerToWorker, nil)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		caps := f.caps
		status := f.status
		badProof := f.badProof
		raw := f.raw
		f.mu.Unlock()
		if badProof {
			w.Header().Set(ProofHeader, "invalid")
		} else {
			w.Header().Set(ProofHeader, ComputeProof(f.key, ProofWorkerResponse, nonce))
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if raw != "" {
			_, _ = w.Write([]byte(raw))
			return
		}
		_ = json.NewEncoder(w).Encode(caps)
	})
}

func TestPoolAcceptanceRejectionEncodersCapacityAndRecovery(t *testing.T) {
	serverIdentity := mediaruntime.Identity{
		State:              mediaruntime.StateIdentified,
		Version:            "n8.1.3",
		BuildConfiguration: "--enable-gpl --enable-libx264",
		Packaged:           true,
	}
	var idMu sync.Mutex
	currentID := func() mediaruntime.Identity {
		idMu.Lock()
		defer idMu.Unlock()
		return serverIdentity
	}
	serverBuild := func() hwgraph.Build {
		return hwgraph.NewBuild(nil, []string{"h264_qsv", "h264_vaapi", "libx264"}, nil)
	}

	w1 := &fakeCapsWorker{
		key: []byte(testWorkerKeyA),
		caps: CapabilitiesResponse{
			Protocol:        ProtocolVersion,
			Worker:          "gpu1",
			Version:         "dev",
			Runtime:         RuntimeInfo{Version: "n8.1.3", BuildConfiguration: "--enable-gpl --enable-libx264", Packaged: true},
			Ready:           true,
			MaxJobs:         2,
			SoftwareThreads: 16,
			Devices: []DeviceCapability{
				{Backend: "qsv", Selector: "/dev/dri/renderD128", DeviceID: "qsv-111", EncodeMode: "low_power_on", CPUDecodeReady: true},
				{Backend: "vaapi", Selector: "/dev/dri/renderD128", DeviceID: "vaapi-111", EncodeMode: "default", CPUDecodeReady: false},
				// Not in serverBuild encoders -> must be filtered out.
				{Backend: "nvidia", Selector: "0", DeviceID: "nvidia-000", EncodeMode: "default", CPUDecodeReady: true},
			},
			Generation: []GenerationDevice{
				// One render node: its first backend with the asset type's
				// graph takes the job.
				{Backend: "qsv", Selector: "/dev/dri/renderD128", DeviceID: "qsv-111", AssetTypes: []string{"thumbnail", "preview"}},
				{Backend: "vaapi", Selector: "/dev/dri/renderD128", DeviceID: "vaapi-111", AssetTypes: []string{"thumbnail", "sprite"}},
				// Neither a decoding backend nor a selector: never offered.
				{Backend: "software", Selector: "", AssetTypes: []string{"thumbnail"}},
				{Backend: "vaapi", Selector: "", AssetTypes: []string{"thumbnail"}},
			},
		},
	}
	w2 := &fakeCapsWorker{
		key: []byte(testWorkerKeyB),
		caps: CapabilitiesResponse{
			Protocol:        ProtocolVersion,
			Worker:          "gpu2",
			Version:         "dev",
			Runtime:         RuntimeInfo{Version: "n8.1.3", BuildConfiguration: "--enable-gpl --enable-libx264", Packaged: true},
			Ready:           true,
			MaxJobs:         2,
			SoftwareThreads: 8,
			Devices:         []DeviceCapability{},
		},
	}

	srv1 := httptest.NewServer(w1.handler("gpu1"))
	defer srv1.Close()
	srv2 := httptest.NewServer(w2.handler("gpu2"))
	defer srv2.Close()

	pool, err := NewPool(remotetranscodeconfig.ServerConfig{
		Workers: []remotetranscodeconfig.WorkerEndpoint{
			{Name: "gpu1", URL: srv1.URL, Key: []byte(testWorkerKeyA)},
			{Name: "gpu2", URL: srv2.URL, Key: []byte(testWorkerKeyB)},
		},
		Software: true,
	}, NewSourceRegistry(), currentID, serverBuild)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// 1. Server identity not known yet -> no worker accepted.
	idMu.Lock()
	serverIdentity.State = mediaruntime.StateIdentifying
	idMu.Unlock()
	pool.PollOnce(context.Background())
	if got := pool.Encoders(); len(got) != 0 {
		t.Fatalf("accepted workers before server identity known: %+v", got)
	}

	// 2. Server identity known -> accepted, encoders match order and build filter.
	idMu.Lock()
	serverIdentity.State = mediaruntime.StateIdentified
	idMu.Unlock()
	pool.PollOnce(context.Background())
	encoders := pool.Encoders()
	if len(encoders) != 2 {
		t.Fatalf("Encoders len = %d, want 2: %+v", len(encoders), encoders)
	}
	if encoders[0].Backend != "qsv" || encoders[0].RuntimeSelector != "remote:gpu1:/dev/dri/renderD128" ||
		encoders[0].DeviceID != "remote:gpu1:qsv-111" || encoders[0].Key != "playback-sensed:remote:gpu1:qsv:qsv-111" {
		t.Fatalf("encoder[0] = %+v", encoders[0])
	}
	if encoders[1].Backend != "vaapi" || encoders[1].RuntimeSelector != "remote:gpu1:/dev/dri/renderD128" ||
		encoders[1].Key != "playback-sensed:remote:gpu1:vaapi:vaapi-111" {
		t.Fatalf("encoder[1] = %+v", encoders[1])
	}

	// 2b. Generation devices: one per physical device, the first backend
	// whose graph passed, then each worker's CPU (Software is set).
	describe := func(devices []generatedassets.RemoteDevice) string {
		var parts []string
		for _, device := range devices {
			parts = append(parts, device.Worker+"/"+device.Backend+"/"+device.Selector)
		}
		return strings.Join(parts, " ")
	}
	for assetType, want := range map[string]string{
		"thumbnail": "gpu1/qsv//dev/dri/renderD128 gpu1/software/ gpu2/software/",
		"preview":   "gpu1/qsv//dev/dri/renderD128 gpu1/software/ gpu2/software/",
		"sprite":    "gpu1/vaapi//dev/dri/renderD128 gpu1/software/ gpu2/software/",
	} {
		if got := describe(pool.GenerationDevices(assetType)); got != want {
			t.Fatalf("GenerationDevices(%s) = %q, want %q", assetType, got, want)
		}
	}
	if got := pool.GenerationDevices("thumbnail")[0].Key(); got != "remote:gpu1:/dev/dri/renderD128" {
		t.Fatalf("remote device key = %q, want the playback key of its render node", got)
	}
	// A generation job never takes a worker's last job slot.
	pool.mu.Lock()
	pool.byName["gpu1"].activeJobs = 1
	pool.mu.Unlock()
	if got := describe(pool.GenerationDevices("thumbnail")); got != "gpu2/software/" {
		t.Fatalf("GenerationDevices with gpu1's last slot free = %q, want gpu2's CPU only", got)
	}
	pool.mu.Lock()
	pool.byName["gpu1"].activeJobs = 0
	pool.mu.Unlock()

	// 3. EncodeMode and CPUDecodeReady lookups.
	if mode, remote := pool.EncodeMode("qsv", "remote:gpu1:/dev/dri/renderD128"); !remote || mode != "low_power_on" {
		t.Fatalf("EncodeMode(qsv remote) = (%q, %v), want (low_power_on, true)", mode, remote)
	}
	if ready, remote := pool.CPUDecodeReady("qsv", "remote:gpu1:/dev/dri/renderD128"); !remote || !ready {
		t.Fatalf("CPUDecodeReady(qsv remote) = (%v, %v), want (true, true)", ready, remote)
	}
	if ready, remote := pool.CPUDecodeReady("vaapi", "remote:gpu1:/dev/dri/renderD128"); !remote || ready {
		t.Fatalf("CPUDecodeReady(vaapi remote) = (%v, %v), want (false, true)", ready, remote)
	}
	if mode, remote := pool.EncodeMode("vaapi", "/dev/dri/renderD128"); remote || mode != "" {
		t.Fatalf("EncodeMode(local) = (%q, %v), want (\"\", false)", mode, remote)
	}

	// 4. SoftwareWorker picks fewest active jobs, respects capacity.
	name, threads, ok := pool.SoftwareWorker()
	if !ok || name != "gpu1" || threads != 16 {
		t.Fatalf("SoftwareWorker = (%q, %d, %v), want (gpu1, 16, true)", name, threads, ok)
	}
	pool.mu.Lock()
	pool.byName["gpu1"].activeJobs = 1
	pool.mu.Unlock()
	name, threads, ok = pool.SoftwareWorker()
	if !ok || name != "gpu2" || threads != 8 {
		t.Fatalf("SoftwareWorker with gpu1 busy = (%q, %d, %v), want (gpu2, 8, true)", name, threads, ok)
	}
	// At maxJobs capacity: gpu1 excluded from Encoders().
	pool.mu.Lock()
	pool.byName["gpu1"].activeJobs = 2
	pool.mu.Unlock()
	if got := pool.Encoders(); len(got) != 0 {
		t.Fatalf("at-capacity worker still advertised encoders: %+v", got)
	}
	pool.mu.Lock()
	pool.byName["gpu1"].activeJobs = 0
	pool.mu.Unlock()

	// 5. Rejections: protocol, not ready, runtime mismatch.
	for desc, mutate := range map[string]func(*CapabilitiesResponse){
		"bad protocol":     func(c *CapabilitiesResponse) { c.Protocol = ProtocolVersion + 1 },
		"not ready":        func(c *CapabilitiesResponse) { c.Ready = false },
		"runtime mismatch": func(c *CapabilitiesResponse) { c.Runtime.Version = "n7.0.0" },
	} {
		orig := w1.caps
		w1.mu.Lock()
		mutate(&w1.caps)
		w1.mu.Unlock()
		pool.PollOnce(context.Background())
		if got := pool.Encoders(); len(got) != 0 {
			t.Fatalf("%s: expected worker rejected, got encoders %+v", desc, got)
		}
		w1.mu.Lock()
		w1.caps = orig
		w1.mu.Unlock()
	}

	// 6. Down on bad proof and recovery on next poll.
	w1.mu.Lock()
	w1.badProof = true
	w1.mu.Unlock()
	pool.PollOnce(context.Background())
	if !pool.WorkerDown("gpu1") {
		t.Fatal("worker with bad proof was not marked down")
	}
	if mode, remote := pool.EncodeMode("qsv", "remote:gpu1:/dev/dri/renderD128"); !remote || mode != "" {
		t.Fatalf("down worker EncodeMode = (%q, %v), want (\"\", true)", mode, remote)
	}
	if ready, remote := pool.CPUDecodeReady("qsv", "remote:gpu1:/dev/dri/renderD128"); !remote || ready {
		t.Fatalf("down worker CPUDecodeReady = (%v, %v), want (false, true)", ready, remote)
	}

	// Recover on next poll.
	w1.mu.Lock()
	w1.badProof = false
	w1.mu.Unlock()
	pool.PollOnce(context.Background())
	if pool.WorkerDown("gpu1") || len(pool.Encoders()) != 2 {
		t.Fatalf("worker did not recover after poll: down=%v encoders=%d", pool.WorkerDown("gpu1"), len(pool.Encoders()))
	}
}
