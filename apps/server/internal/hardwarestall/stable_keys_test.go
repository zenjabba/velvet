package hardwarestall

import (
	"context"
	"testing"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/gpuid"
	"github.com/Velvet-Project/velvet-server/internal/gpuid/gpuidtest"
)

const stableIntel = "pci:0000:00:02.0/8086:a780"

func useFakeIntel(t *testing.T, node string) {
	t.Helper()
	root := t.TempDir()
	gpuidtest.DRM(t, root, node, "0000:00:02.0", "0x8086", "0xa780")
	t.Cleanup(gpuid.Use(gpuid.NewResolver(root)))
}

func TestDeviceKeyFollowsTheGPUNotItsRenderNode(t *testing.T) {
	useFakeIntel(t, "renderD129")
	for _, backend := range []string{"vaapi", "qsv"} {
		if got := DeviceKey(backend, "/dev/dri/renderD129"); got != stableIntel {
			t.Fatalf("DeviceKey(%s) = %q; want %q", backend, got, stableIntel)
		}
	}
	if got := DeviceKey("videotoolbox", ""); got != "videotoolbox" {
		t.Fatalf("implicit device key changed: %q", got)
	}
	if got := DeviceKey("nvidia", "0"); got != "cuda:0" {
		t.Fatalf("unresolvable CUDA device lost its legacy key: %q", got)
	}
}

func TestNVIDIADeviceKeyIsItsUUID(t *testing.T) {
	root := t.TempDir()
	gpuidtest.NVIDIA(t, root, "0000:01:00.0", "0", "GPU-aaaa")
	t.Cleanup(gpuid.Use(gpuid.NewResolver(root)))
	if got := DeviceKey("cuda", "0"); got != "nvidia:GPU-aaaa" {
		t.Fatalf("DeviceKey = %q", got)
	}
}

func TestStoredLegacyKeysAreReKeyed(t *testing.T) {
	useFakeIntel(t, "renderD128")
	for stored, want := range map[string]string{
		"/dev/dri/renderD128": stableIntel,
		stableIntel:           stableIntel,
		"cuda:0":              "cuda:0", // no NVIDIA in this tree
		"videotoolbox":        "videotoolbox",
	} {
		if got := CanonicalDeviceKey(stored); got != want {
			t.Fatalf("CanonicalDeviceKey(%q) = %q; want %q", stored, got, want)
		}
	}
}

type memoryOutages struct{ loaded, saved map[string]time.Time }

func (store *memoryOutages) LoadGPUDeviceOutages(context.Context) (map[string]time.Time, error) {
	return store.loaded, nil
}

func (store *memoryOutages) SaveGPUDeviceOutages(_ context.Context, outages map[string]time.Time) error {
	store.saved = outages
	return nil
}

func TestRestoredOutagesMoveToStableKeys(t *testing.T) {
	useFakeIntel(t, "renderD128")
	earlier := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	store := &memoryOutages{loaded: map[string]time.Time{
		"/dev/dri/renderD128": earlier.Add(time.Hour),
		stableIntel:           earlier,
	}}
	breaker := New(0)
	if err := breaker.RestoreDeviceOutages(context.Background(), store); err != nil {
		t.Fatal(err)
	}
	defer breaker.stopDeviceOutageWrites()
	breaker.mu.Lock()
	got, legacy := breaker.unavailable[stableIntel], breaker.unavailable["/dev/dri/renderD128"]
	breaker.mu.Unlock()
	if !got.Equal(earlier) || !legacy.IsZero() {
		t.Fatalf("outages = %v / legacy %v; want the earlier clock under the stable key", got, legacy)
	}
	if _, ok := store.saved[stableIntel]; !ok || len(store.saved) != 1 {
		t.Fatalf("re-keyed outages were not saved: %v", store.saved)
	}
}

func TestLoadedGPUFailingEntriesUseStableKeys(t *testing.T) {
	useFakeIntel(t, "renderD128")
	store := &memoryQuarantineStore{stored: map[string]QuarantineEntry{
		"blob-1": {Decision: DecisionGPUFailing, Revision: 1, Device: "/dev/dri/renderD128"},
	}}
	quarantine := NewQuarantine(store)
	if err := quarantine.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !quarantine.failingOn(stableIntel) {
		t.Fatal("a GPU-failing entry stored under the render node no longer matches its GPU")
	}
}

func TestStableIntelKeyKeepsTheBeyondUHDLimit(t *testing.T) {
	useFakeIntel(t, "renderD128")
	key := DeviceKey("vaapi", "/dev/dri/renderD128")
	if key != stableIntel {
		t.Fatalf("DeviceKey = %q; want %q", key, stableIntel)
	}
	if got := DeviceVendor(key); got != VendorIntel {
		t.Fatalf("DeviceVendor(%q) = %q; want intel", key, got)
	}
	if got := New(0).DecodeSlots().Limit(key, DecodeClassHEVCBeyondUHD); got != 1 {
		t.Fatalf("Limit(%q) = %d; want 1", key, got)
	}
}

func TestStableKeysNameTheirVendor(t *testing.T) {
	for key, vendor := range map[string]Vendor{
		"pci:0000:03:00.0/1002:744c": VendorAMD,
		"pci:0000:01:00.0/10de:2684": VendorNVIDIA,
		"pci:0000:00:02.0/8086:A780": VendorIntel,
		"pci:0000:05:00.0/1234:5678": VendorUnknown,
		"pci:garbage":                VendorUnknown,
		"nvidia:GPU-aaaa":            VendorNVIDIA,
	} {
		if got := DeviceVendor(key); got != vendor {
			t.Errorf("DeviceVendor(%q) = %q; want %q", key, got, vendor)
		}
	}
}

func TestNVIDIAStableKeyIsAnNVIDIADevice(t *testing.T) {
	root := t.TempDir()
	gpuidtest.NVIDIA(t, root, "0000:01:00.0", "0", "GPU-aaaa")
	t.Cleanup(gpuid.Use(gpuid.NewResolver(root)))
	if got := DeviceVendor(DeviceKey("cuda", "0")); got != VendorNVIDIA {
		t.Fatalf("DeviceVendor = %q; want nvidia", got)
	}
}

func TestAdoptedStoreRowsUseStableKeys(t *testing.T) {
	useFakeIntel(t, "renderD128")
	quarantine := NewQuarantine(&memoryQuarantineStore{})
	if err := quarantine.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := quarantine.Decide(context.Background(), DecisionKeepCPU, []string{"blob-1"},
		func(context.Context, int64) (Decided, error) {
			return Decided{Rows: map[string]QuarantineEntry{
				"blob-1": {Decision: DecisionGPUFailing, Revision: 9, Device: "/dev/dri/renderD128"}}}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !quarantine.failingOn(stableIntel) {
		t.Fatal("a row the store returned under the render node does not match its GPU")
	}
}

func TestDeviceKeyKeepsRemoteSelectorsDistinctFromLocalGPUs(t *testing.T) {
	useFakeIntel(t, "renderD128")
	local := DeviceKey("vaapi", "/dev/dri/renderD128")
	remoteVAAPI := DeviceKey("vaapi", "remote:gpu1:/dev/dri/renderD128")
	remoteQSV := DeviceKey("qsv", "remote:gpu1:/dev/dri/renderD128")
	if remoteVAAPI != "remote:gpu1:/dev/dri/renderD128" {
		t.Fatalf("remote VAAPI DeviceKey = %q, want unchanged remote selector", remoteVAAPI)
	}
	if remoteQSV != remoteVAAPI {
		t.Fatalf("remote VAAPI %q and QSV %q on one node must share a key", remoteVAAPI, remoteQSV)
	}
	if remoteVAAPI == local {
		t.Fatalf("remote DeviceKey %q collided with local GPU %q", remoteVAAPI, local)
	}
	if got := DeviceKey("nvidia", "remote:gpu2:0"); got != "remote:gpu2:0" {
		t.Fatalf("remote NVIDIA DeviceKey = %q, want remote:gpu2:0", got)
	}
	if got := DeviceKey("videotoolbox", "remote:mac1:"); got != "remote:mac1:" {
		t.Fatalf("remote VideoToolbox DeviceKey = %q, want remote:mac1:", got)
	}
}
