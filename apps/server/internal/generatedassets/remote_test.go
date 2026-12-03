package generatedassets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hwgraph"
	"github.com/Velvet-Project/velvet-server/internal/stereopreview"
	"github.com/Velvet-Project/velvet-server/internal/storage"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
)

// fakeRemote is a RemoteGenerator whose workers answer from the test.
type fakeRemote struct {
	mu      sync.Mutex
	devices []RemoteDevice
	err     error
	invalid bool
	jobs    []RemoteJob
	used    []RemoteDevice
}

func (remote *fakeRemote) GenerationDevices(string) []RemoteDevice {
	return remote.devices
}

func (remote *fakeRemote) Generate(ctx context.Context, device RemoteDevice, input, output string, job RemoteJob) error {
	remote.mu.Lock()
	remote.jobs, remote.used = append(remote.jobs, job), append(remote.used, device)
	remote.mu.Unlock()
	if remote.err != nil {
		return remote.err
	}
	if remote.invalid {
		return os.WriteFile(output, []byte("not an image"), 0o600)
	}
	return generatedAssetGeneratorStub{}.Generate(ctx, input, output, GenerateThumbnailParams{})
}

func (remote *fakeRemote) calls() int {
	remote.mu.Lock()
	defer remote.mu.Unlock()
	return len(remote.jobs)
}

// countingGenerator counts the runs of the generator it wraps.
type countingGenerator struct {
	runs *int
	Generator
}

func (generator countingGenerator) Generate(ctx context.Context, input, output string, params GenerateThumbnailParams) error {
	*generator.runs++
	return generator.Generator.Generate(ctx, input, output, params)
}

var (
	remoteGPU      = RemoteDevice{Worker: "gpu1", Backend: "vaapi", Selector: "/dev/dri/renderD131", DeviceID: "vaapi-131"}
	remoteSoftware = RemoteDevice{Worker: "gpu1", Backend: "software"}
)

func TestRemoteJobCarriesWhatTheGeneratorsRead(t *testing.T) {
	layout := &stereopreview.Layout{}
	params := GenerateThumbnailParams{AssetType: string(storage.SeekAssetPreview), Width: 320, Height: 180,
		TimestampMS: 1, DurationMS: 3_000, IntervalMS: 2, Columns: 3, Rows: 4, SegmentMS: 1_000,
		SegmentStarts: []int64{3_000, 12_000}, WindowedPreview: true,
		Presentation: transcode.Presentation{}, Derived2D: true, Stereo: layout, Eye: "left",
		PickFromMS: []int64{5, 6}, PickDurationMS: 9_000, NoUpscale: true}
	params.inspected = storage.InspectedVideo{Container: "mov,mp4,m4a,3gp,3g2,mj2", Codec: "h264"}
	job, err := remoteJobFor(params)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var received RemoteJob
	if err := json.Unmarshal(wire, &received); err != nil {
		t.Fatal(err)
	}
	got, err := received.generationParams()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, params) {
		t.Fatalf("the worker's parameters differ:\n got  %+v\n want %+v", got, params)
	}
}

func TestRemoteJobsAreOnlyStillsPreviewsAndSprites(t *testing.T) {
	for name, params := range map[string]GenerateThumbnailParams{
		"a PNG still":     {AssetType: "thumbnail", Width: 320, Height: 180, Format: storage.ThumbnailFormatPNG},
		"a cropped still": {AssetType: "thumbnail", Width: 320, Height: 180, Crop: &storage.ImageCrop{}},
		"a square still":  {AssetType: "thumbnail", Width: 320, Height: 180, Square: true},
		"a VTT":           {AssetType: string(storage.SeekAssetVTT)},
		"a seek video":    {AssetType: string(storage.SeekAssetVideo)},
		"a fingerprint":   {AssetType: string(storage.SeekAssetFingerprint)},
		"a rendition":     {AssetType: "transcoded_rendition"},
	} {
		if _, err := remoteJobFor(params); !errors.Is(err, errRemoteUnsupported) {
			t.Errorf("%s: remoteJobFor = %v, want unsupported", name, err)
		}
	}
	sprite := RemoteParams{Width: 160, Height: 90, Columns: 20, Rows: 20, IntervalMS: 10_000}
	for name, job := range map[string]RemoteJob{
		"an asset type workers do not make": {AssetType: "transcoded_rendition"},
		"a huge still":                      {AssetType: "thumbnail", Params: RemoteParams{Width: 20_000, Height: 10}},
		"too many tiles":                    {AssetType: "sprite", Params: RemoteParams{Width: 16, Height: 9, Columns: 65, Rows: 1}},
		"a sheet too large": {AssetType: "sprite", Params: RemoteParams{Width: 1_000, Height: 1_000, Columns: 16,
			Rows: 16}},
		"a negative time":    {AssetType: "thumbnail", Params: RemoteParams{Width: 2, Height: 2, TimestampMS: -1}},
		"a time too far":     {AssetType: "thumbnail", Params: RemoteParams{Width: 2, Height: 2, TimestampMS: maxRemoteMS + 1}},
		"too many cuts":      {AssetType: "preview", Params: RemoteParams{Width: 2, Height: 2, SegmentStarts: make([]int64, 257)}},
		"an odd codec token": {AssetType: "sprite", Params: RemoteParams{Width: 2, Height: 2, Codec: "h264 -i x"}},
	} {
		if err := job.Validate(); err == nil {
			t.Errorf("%s: Validate accepted %+v", name, job)
		}
	}
	if err := (RemoteJob{AssetType: "sprite", Params: sprite}).Validate(); err != nil {
		t.Fatalf("a 20x20 sprite of 160x90 tiles: %v", err)
	}
}

func TestRemoteFailureClassesSurviveTheWire(t *testing.T) {
	for _, cause := range []error{errMediaDamaged, errMediaUndecodable, errHardwareDecodeStalled, errHardwareUnsupported} {
		class := RemoteFailureClass(fmt.Errorf("decode: %w", cause))
		if class == "" {
			t.Fatalf("%v has no class", cause)
		}
		if received := RemoteFailure(class, "remote worker failed"); !errors.Is(received, cause) {
			t.Fatalf("class %s came back as %v, want %v", class, received, cause)
		}
	}
	// Output the worker's validation refused, or any other failure, lets
	// this host's executors run: it is not this host's invalid output.
	for _, err := range []error{fmt.Errorf("%w: bad sheet", ErrInvalidOutput), errors.New("exit status 1")} {
		received := RemoteFailure(RemoteFailureClass(err), err.Error())
		if errors.Is(received, ErrInvalidOutput) || errors.Is(received, errMediaDamaged) ||
			errors.Is(received, errMediaUndecodable) {
			t.Fatalf("%v came back as %v", err, received)
		}
	}
}

func TestRemoteExecutorsArePlannedPerJob(t *testing.T) {
	remote := &fakeRemote{devices: []RemoteDevice{remoteGPU, remoteSoftware}}
	thumbnail := GenerateThumbnailParams{AssetType: "thumbnail", Width: 320, Height: 180}
	names := func(executors []PlannedExecutor) string {
		var parts []string
		for _, executor := range executors {
			parts = append(parts, executor.Name+"="+executor.CapabilityKey)
		}
		return strings.Join(parts, " ")
	}
	service := NewWithPlanner(nil, Config{PersistentRoot: t.TempDir(), Remote: remote}, staticPlanner{})
	if got, want := names(service.remoteExecutors(context.Background(), thumbnail)),
		"remote-vaapi=remote:gpu1:vaapi:vaapi-131:thumbnail:ffmpeg remote-software=remote:gpu1:software:default:thumbnail:ffmpeg"; got != want {
		t.Fatalf("executors = %q, want %q", got, want)
	}
	for _, executor := range service.remoteExecutors(context.Background(), thumbnail) {
		if len(executor.Name) > 40 || len(executor.CapabilityKey) > 191 {
			t.Fatalf("executor %q does not fit the attempt record", executor.Name)
		}
	}
	if got := remoteGPU.Key(); got != "remote:gpu1:/dev/dri/renderD131" {
		t.Fatalf("remote GPU key = %q, want playback's key for the device", got)
	}
	png := thumbnail
	png.Format = storage.ThumbnailFormatPNG
	if got := service.remoteExecutors(context.Background(), png); len(got) != 0 {
		t.Fatalf("a PNG still was planned on workers: %q", names(got))
	}
	// Backlog work the preview policy keeps off GPUs stays on this host.
	if got := service.remoteExecutors(WithSoftwareDecode(context.Background()), thumbnail); len(got) != 0 {
		t.Fatalf("software-only work was planned on workers: %q", names(got))
	}
	// A heavy source this host's CPU runs alone keeps off GPUs, the
	// workers' too; their CPUs may take it.
	heavy := context.WithValue(context.Background(), heavyPermitKey{}, true)
	if got := names(service.remoteExecutors(heavy, thumbnail)); !strings.HasPrefix(got, "remote-software=") ||
		strings.Contains(got, "vaapi") {
		t.Fatalf("heavy source executors = %q", got)
	}
	pinned := NewWithPlanner(nil, Config{PersistentRoot: t.TempDir(), Remote: remote,
		BackgroundDevice: hwgraph.DeviceSelector{Backend: hwgraph.Software}}, staticPlanner{})
	if got := names(pinned.remoteExecutors(context.Background(), thumbnail)); strings.Contains(got, "vaapi") {
		t.Fatalf("a pinned host planned a worker GPU: %q", got)
	}
	local := NewWithPlanner(nil, Config{PersistentRoot: t.TempDir()}, staticPlanner{})
	if got := local.remoteExecutors(context.Background(), thumbnail); len(got) != 0 {
		t.Fatalf("a host without workers planned %q", names(got))
	}
	local.SetRemote(remote)
	if got := local.remoteExecutors(context.Background(), thumbnail); len(got) != 2 {
		t.Fatalf("after SetRemote: %q", names(got))
	}
}

// remoteRun runs a thumbnail job with remote first and a counted local
// software fallback.
func remoteRun(t *testing.T, remote *fakeRemote) (storage.GeneratedAsset, *generatedAssetRepositoryStub, int, error) {
	t.Helper()
	mediaRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(mediaRoot, "scene.mp4"), []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	repository := &generatedAssetRepositoryStub{work: storage.GeneratedAssetWork{
		Asset: storage.GeneratedAsset{ID: "asset-1", Type: "thumbnail",
			Parameters: []byte(`{"width":640,"height":360,"timestampMs":1000}`)},
		Locations:  []storage.InspectionLocation{{SourceRoot: mediaRoot, RelativePath: "scene.mp4"}},
		StorageKey: "asset-1.jpg",
	}}
	var results []string
	planner := recordingPlanner{results: &results, staticPlanner: staticPlanner{executors: []PlannedExecutor{
		{Name: "vaapi", CapabilityKey: "vaapi:test:thumbnail:ffmpeg", Generator: generatedAssetGeneratorStub{
			err: errors.New("the local planner ran")}},
	}}}
	service := NewWithPlanner(repository, Config{PersistentRoot: t.TempDir(), Remote: remote}, planner)
	localRuns := 0
	service.clip = countingGenerator{runs: &localRuns, Generator: generatedAssetGeneratorStub{}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	asset, err := service.Run(ctx, "asset-1", "job-1")
	return asset, repository, localRuns, err
}

func TestRunMakesAStillOnTheWorkerFirst(t *testing.T) {
	remote := &fakeRemote{devices: []RemoteDevice{remoteGPU, remoteSoftware}}
	asset, repository, localRuns, err := remoteRun(t, remote)
	if err != nil || asset.Status != string(storage.GeneratedAssetReady) {
		t.Fatalf("Run = %#v, %v", asset, err)
	}
	if remote.calls() != 1 || remote.used[0] != remoteGPU || localRuns != 0 {
		t.Fatalf("remote calls %d on %+v, local runs %d", remote.calls(), remote.used, localRuns)
	}
	if job := remote.jobs[0]; job.AssetType != "thumbnail" || job.Params.Width != 640 || job.Params.TimestampMS != 1000 {
		t.Fatalf("job = %+v", job)
	}
	if repository.failedAttemptCode != "" {
		t.Fatalf("failed attempt %q", repository.failedAttemptCode)
	}
}

func TestRunFallsBackToThisHostAfterARemoteFailure(t *testing.T) {
	for name, remote := range map[string]*fakeRemote{
		"a worker failure":            {err: errors.New("connection to the worker gpu1 lost")},
		"output this host refuses":    {invalid: true},
		"a stall on the worker's GPU": {err: RemoteFailure(RemoteFailureStalled, "stalled")},
	} {
		t.Run(name, func(t *testing.T) {
			remote.devices = []RemoteDevice{remoteGPU}
			asset, _, localRuns, err := remoteRun(t, remote)
			if err != nil || asset.Status != string(storage.GeneratedAssetReady) {
				t.Fatalf("Run = %#v, %v", asset, err)
			}
			if remote.calls() != 1 || localRuns != 1 {
				t.Fatalf("remote calls %d, local runs %d; want one each", remote.calls(), localRuns)
			}
		})
	}
}

// TestRunLetsOneWorkerReadTheSource checks a job's source is read by one
// worker at most: after a worker failed having read it, this host makes the
// asset; only a worker that read none of it hands the job to the next.
func TestRunLetsOneWorkerReadTheSource(t *testing.T) {
	for name, testCase := range map[string]struct {
		remote      *fakeRemote
		remoteCalls int
	}{
		"a worker that read the source":   {&fakeRemote{err: errors.New("connection to the worker gpu1 lost")}, 1},
		"output this host refuses":        {&fakeRemote{invalid: true}, 1},
		"a busy worker that read nothing": {&fakeRemote{err: fmt.Errorf("%w: device busy", ErrRemoteUnread)}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			testCase.remote.devices = []RemoteDevice{remoteGPU, remoteSoftware}
			asset, _, localRuns, err := remoteRun(t, testCase.remote)
			if err != nil || asset.Status != string(storage.GeneratedAssetReady) {
				t.Fatalf("Run = %#v, %v", asset, err)
			}
			if testCase.remote.calls() != testCase.remoteCalls || localRuns != 1 {
				t.Fatalf("remote calls %d, local runs %d; want %d and 1", testCase.remote.calls(), localRuns,
					testCase.remoteCalls)
			}
		})
	}
}

func TestRunFailsADamagedSourceWithoutReadingItAgain(t *testing.T) {
	remote := &fakeRemote{devices: []RemoteDevice{remoteGPU, remoteSoftware},
		err: RemoteFailure(RemoteFailureDamaged, "invalid NAL unit")}
	asset, repository, localRuns, err := remoteRun(t, remote)
	if err == nil && asset.Status == string(storage.GeneratedAssetReady) {
		t.Fatal("a damaged source made a still")
	}
	if remote.calls() != 1 || localRuns != 0 {
		t.Fatalf("remote calls %d, local runs %d; want the job to stop at the first", remote.calls(), localRuns)
	}
	if repository.failedAttemptCode != "media_damaged" {
		t.Fatalf("failure code %q, want media_damaged", repository.failedAttemptCode)
	}
}

// TestRunLogsTheWorkerThatCalledTheSourceDamaged checks the log names the
// worker whose classification ended the job.
func TestRunLogsTheWorkerThatCalledTheSourceDamaged(t *testing.T) {
	logs := captureWarnings(t)
	remote := &fakeRemote{devices: []RemoteDevice{remoteGPU},
		err: RemoteFailure(RemoteFailureUndecodable, "invalid data found")}
	if _, _, localRuns, err := remoteRun(t, remote); err == nil || localRuns != 0 {
		t.Fatalf("Run = %v with %d local runs, want the job to end on the worker's word", err, localRuns)
	}
	text := logs.String()
	for _, want := range []string{"a remote worker classified the source as damaged", "worker=gpu1",
		"class=media_undecodable", "asset_id=asset-1", "executor=vaapi"} {
		if !strings.Contains(text, want) {
			t.Fatalf("log lacks %q:\n%s", want, text)
		}
	}
}

func TestRemoteBackgroundJobsHoldTheirDeviceSlot(t *testing.T) {
	budget := NewBackgroundBudget(func(context.Context) (int, bool) { return 100, true })
	ctx := context.WithValue(context.Background(), backgroundBudgetKey{}, budget)
	executor := PlannedExecutor{Name: "remote-vaapi", Generator: remoteGenerator{device: remoteGPU}}
	_, release, err := backgroundExecutor(ctx, executor, false)
	if err != nil {
		t.Fatal(err)
	}
	budget.mu.Lock()
	held, cpu := budget.devices[remoteGPU.Key()], budget.inUse
	budget.mu.Unlock()
	if held != 1 || cpu != 0 {
		t.Fatalf("remote job holds %d slots of its device and %d CPU threads; want 1 and 0", held, cpu)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err := backgroundExecutor(waitCtx, executor, false); err == nil {
		t.Fatal("a second background job took the same remote device")
	}
	release()
	_, again, err := backgroundExecutor(ctx, executor, false)
	if err != nil {
		t.Fatal(err)
	}
	again()
}
