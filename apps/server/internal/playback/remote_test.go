package playback

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscode"
	"github.com/Velvet-Project/velvet-server/internal/transcode"
)

type fakeRemoteRunner struct {
	mu             sync.Mutex
	jobs           []remotetranscode.Job
	start          func(context.Context, remotetranscode.Job) (*hardwarestall.Command, error)
	softwareWorker func() (string, int, bool)
}

func (runner *fakeRemoteRunner) Start(ctx context.Context, job remotetranscode.Job) (*hardwarestall.Command, error) {
	runner.mu.Lock()
	copied := job
	copied.Arguments = slices.Clone(job.Arguments)
	runner.jobs = append(runner.jobs, copied)
	fn := runner.start
	runner.mu.Unlock()
	if fn == nil {
		return nil, errors.New("fake remote runner start not set")
	}
	return fn(ctx, job)
}

func (runner *fakeRemoteRunner) SoftwareWorker() (string, int, bool) {
	if runner.softwareWorker == nil {
		return "", 0, false
	}
	return runner.softwareWorker()
}

func (runner *fakeRemoteRunner) recorded() []remotetranscode.Job {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return slices.Clone(runner.jobs)
}

// runFakeRemoteEncode executes a real local software libx264 HLS encode from
// job.Source into job.Dir and returns a *hardwarestall.Command matching the
// remote runner contract.
func runFakeRemoteEncode(ctx context.Context, ffmpeg string, job remotetranscode.Job, realtime bool) (*hardwarestall.Command, error) {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	if realtime {
		args = append(args, "-re")
	}
	args = append(args,
		"-i", job.Source,
		"-map", "0:v:0",
		"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency",
		"-force_key_frames", "expr:gte(t,n_forced*2)",
		"-an",
		"-f", "hls", "-hls_time", "2", "-hls_playlist_type", "event",
		"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments+temp_file",
		"-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "segment-%06d.m4s",
		"media.m3u8",
	)
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	cmd.Dir = job.Dir
	cmd.Stdout = job.Stdout
	cmd.Stderr = job.Stderr
	return hardwarestall.Start(cmd, nil)
}

func TestRemoteHardwareSessionPassesWorkerLocalSelectorAndPublishes(t *testing.T) {
	fixture := newStallFixture(t, "exit 99")
	fixture.work.Session.Executor = "vaapi"
	fixture.work.Session.ExecutorDevice = "remote:w1:/dev/dri/renderD128"
	fixture.work.Session.CapabilityKey = "playback-sensed:remote:w1:vaapi:vaapi-1:live-hls:abc"

	repository := newStallRepository(fixture.work)
	var encodeModeDevice string
	runner := &fakeRemoteRunner{
		start: func(ctx context.Context, job remotetranscode.Job) (*hardwarestall.Command, error) {
			return runFakeRemoteEncode(ctx, fixture.ffmpeg, job, false)
		},
	}
	service := fixture.service(t, repository, DeliveryConfig{
		HardwareStall: hardwarestall.New(0),
		GraphBuild:    cpuScaleBuild,
		EncodeMode: func(executor, device string) string {
			encodeModeDevice = device
			if executor == "vaapi" && device == "remote:w1:/dev/dri/renderD128" {
				return "low_power_on"
			}
			return ""
		},
		Remote: runner,
	})

	if err := service.Start(context.Background(), "remote-hw-session"); err != nil {
		t.Fatal(err)
	}
	final := awaitPackage(t, repository, 30*time.Second)
	hasMaster := false
	for _, resource := range final {
		if resource.Kind == "master" {
			hasMaster = true
		}
	}
	if !hasMaster {
		t.Fatal("completed remote hardware package has no master manifest")
	}

	if encodeModeDevice != "remote:w1:/dev/dri/renderD128" {
		t.Fatalf("EncodeMode received %q, want full remote selector", encodeModeDevice)
	}
	jobs := runner.recorded()
	if len(jobs) != 1 {
		t.Fatalf("remote jobs = %d, want 1", len(jobs))
	}
	job := jobs[0]
	if job.Worker != "w1" {
		t.Fatalf("worker = %q, want w1", job.Worker)
	}
	joined := strings.Join(job.Arguments, " ")
	if !strings.Contains(joined, "/dev/dri/renderD128") {
		t.Fatalf("arguments missing worker-local device selector: %q", joined)
	}
	if strings.Contains(joined, "remote:w1:") {
		t.Fatalf("arguments leaked remote: prefix into worker FFmpeg args: %q", joined)
	}
	if !strings.Contains(joined, "-i "+mediaexec.RemoteSourceInput) {
		t.Fatalf("arguments missing RemoteSourceInput placeholder: %q", joined)
	}
	if !strings.Contains(joined, "-low_power 1") {
		t.Fatalf("arguments missing encodeMode option -low_power 1: %q", joined)
	}
	if hardware, software := fixture.runs(t); hardware != 0 || software != 0 {
		t.Fatalf("local runs = %d hardware, %d software; want 0", hardware, software)
	}
}

func TestRemoteStartFailureBeforePublicationFallsBackToLocalSoftware(t *testing.T) {
	fixture := newStallFixture(t, "exit 99")
	fixture.work.Session.Executor = "vaapi"
	fixture.work.Session.ExecutorDevice = "remote:w1:/dev/dri/renderD128"

	repository := newStallRepository(fixture.work)
	runner := &fakeRemoteRunner{
		start: func(context.Context, remotetranscode.Job) (*hardwarestall.Command, error) {
			return nil, errors.New("connection refused")
		},
	}
	service := fixture.service(t, repository, DeliveryConfig{
		HardwareStall: hardwarestall.New(0),
		GraphBuild:    cpuScaleBuild,
		Remote:        runner,
	})

	if err := service.Start(context.Background(), "remote-fallback-session"); err != nil {
		t.Fatal(err)
	}
	awaitPackage(t, repository, 30*time.Second)

	if len(runner.recorded()) != 1 {
		t.Fatalf("remote attempts = %d, want 1", len(runner.recorded()))
	}
	if hardware, software := fixture.runs(t); hardware != 0 || software != 1 {
		t.Fatalf("local runs = %d hardware, %d software; want 0 hardware, 1 software", hardware, software)
	}
	if _, _, executors := repository.snapshot(); !slices.Equal(executors, []string{"software"}) {
		t.Fatalf("session executors = %v, want [software]", executors)
	}
}

func TestRemoteFailureAfterPublicationReturnsRestartRequired(t *testing.T) {
	for _, tc := range []struct {
		name     string
		executor string
		device   string
		soft     bool
	}{
		{"remote hardware", "vaapi", "remote:w1:/dev/dri/renderD128", false},
		{"remote software", "software", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newStallFixture(t, "exit 99")
			fixture.work.Session.Executor = tc.executor
			fixture.work.Session.ExecutorDevice = tc.device

			repository := newStallRepository(fixture.work)
			runner := &fakeRemoteRunner{
				softwareWorker: func() (string, int, bool) {
					if tc.soft {
						return "w1", 4, true
					}
					return "", 0, false
				},
				start: func(ctx context.Context, job remotetranscode.Job) (*hardwarestall.Command, error) {
					encodeCtx, cancelEncode := context.WithCancel(ctx)
					inner, err := runFakeRemoteEncode(encodeCtx, fixture.ffmpeg, job, true)
					if err != nil {
						cancelEncode()
						return nil, err
					}
					outer := hardwarestall.NewCommand(0, "remote:"+job.Worker)
					go func() {
						defer cancelEncode()
						// Wait for the first publication, then simulate a mid-stream worker drop.
						select {
						case <-repository.published:
							cancelEncode()
							_, _ = inner.Wait(encodeCtx)
							outer.Finish(errors.New("connection to the worker w1 lost"))
						case <-ctx.Done():
							cancelEncode()
							_, _ = inner.Wait(encodeCtx)
							outer.Finish(ctx.Err())
						case <-inner.Exited():
							outer.Finish(errors.New("connection to the worker w1 lost"))
						}
					}()
					return outer, nil
				},
			}
			service := fixture.service(t, repository, DeliveryConfig{
				HardwareStall: hardwarestall.New(0),
				GraphBuild:    cpuScaleBuild,
				Remote:        runner,
			})

			if err := service.Start(context.Background(), "remote-midstream-fail"); err != nil {
				t.Fatal(err)
			}
			code := awaitFailure(t, repository, 30*time.Second)
			if code != RestartRequiredCode {
				t.Fatalf("failure code = %q, want %q", code, RestartRequiredCode)
			}
		})
	}
}

func TestRemoteSoftwareRunsOnWorkerAndRetriesLocallyOnPrePublicationFailure(t *testing.T) {
	t.Run("runs remotely with worker threads", func(t *testing.T) {
		fixture := newStallFixture(t, "exit 99")
		fixture.work.Session.Executor = "software"
		fixture.work.Session.ExecutorDevice = ""

		repository := newStallRepository(fixture.work)
		runner := &fakeRemoteRunner{
			softwareWorker: func() (string, int, bool) { return "w1", 10, true },
			start: func(ctx context.Context, job remotetranscode.Job) (*hardwarestall.Command, error) {
				return runFakeRemoteEncode(ctx, fixture.ffmpeg, job, false)
			},
		}
		service := fixture.service(t, repository, DeliveryConfig{
			HardwareStall:   hardwarestall.New(0),
			SoftwareThreads: 2,
			Remote:          runner,
		})

		if err := service.Start(context.Background(), "remote-sw-session"); err != nil {
			t.Fatal(err)
		}
		awaitPackage(t, repository, 30*time.Second)

		jobs := runner.recorded()
		if len(jobs) != 1 || jobs[0].Worker != "w1" {
			t.Fatalf("remote jobs = %+v, want 1 job on w1", jobs)
		}
		joined := strings.Join(jobs[0].Arguments, " ")
		// splitSoftwareThreads(10) -> decode 6, encode 4.
		if !strings.Contains(joined, "-threads 6") || !strings.Contains(joined, "-threads 4") {
			t.Fatalf("remote software threads did not come from worker (10 -> 6/4): %q", joined)
		}
		if hardware, software := fixture.runs(t); hardware != 0 || software != 0 {
			t.Fatalf("local runs = %d hardware, %d software; want 0", hardware, software)
		}
	})

	t.Run("retries locally once when remote software fails before publication", func(t *testing.T) {
		fixture := newStallFixture(t, "exit 99")
		fixture.work.Session.Executor = "software"
		fixture.work.Session.ExecutorDevice = ""

		repository := newStallRepository(fixture.work)
		runner := &fakeRemoteRunner{
			softwareWorker: func() (string, int, bool) { return "w1", 8, true },
			start: func(context.Context, remotetranscode.Job) (*hardwarestall.Command, error) {
				return nil, errors.New("worker w1 unreachable")
			},
		}
		service := fixture.service(t, repository, DeliveryConfig{
			HardwareStall: hardwarestall.New(0),
			Remote:        runner,
		})

		if err := service.Start(context.Background(), "remote-sw-retry"); err != nil {
			t.Fatal(err)
		}
		awaitPackage(t, repository, 30*time.Second)

		if len(runner.recorded()) != 1 {
			t.Fatalf("remote software attempts = %d, want 1", len(runner.recorded()))
		}
		if hardware, software := fixture.runs(t); hardware != 0 || software != 1 {
			t.Fatalf("local runs = %d hardware, %d software; want 0 hardware, 1 software", hardware, software)
		}
	})

	t.Run("copy-only plan stays local", func(t *testing.T) {
		fixture := newStallFixture(t, "exit 99")
		plan, _ := json.Marshal(transcode.Plan{
			Intent:             transcode.IntentRemux,
			Video:              transcode.Stream{Action: transcode.ActionCopy, SourceCodec: "h264", OutputCodec: "h264"},
			Audio:              transcode.Stream{Action: transcode.ActionOmit},
			Subtitle:           transcode.Stream{Action: transcode.ActionOmit},
			ExpectedDurationMS: 8000,
		})
		fixture.work.Session.Intent = string(IntentRemux)
		fixture.work.Session.Executor = "none"
		fixture.work.Session.ExecutorDevice = ""
		fixture.work.Session.StreamPlanJSON = string(plan)

		repository := newStallRepository(fixture.work)
		runner := &fakeRemoteRunner{
			softwareWorker: func() (string, int, bool) { return "w1", 8, true },
			start: func(context.Context, remotetranscode.Job) (*hardwarestall.Command, error) {
				t.Error("copy-only session was sent to remote runner")
				return nil, errors.New("unexpected remote call")
			},
		}
		service := fixture.service(t, repository, DeliveryConfig{
			HardwareStall: hardwarestall.New(0),
			Remote:        runner,
		})

		if err := service.Start(context.Background(), "copy-local-session"); err != nil {
			t.Fatal(err)
		}
		awaitPackage(t, repository, 30*time.Second)
		if len(runner.recorded()) != 0 {
			t.Fatalf("copy-only session invoked remote runner %d times", len(runner.recorded()))
		}
	})
}
