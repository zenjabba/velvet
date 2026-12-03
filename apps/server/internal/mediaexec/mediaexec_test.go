package mediaexec_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
)

func TestTheWhitelistPrecedesEveryInput(t *testing.T) {
	whitelist := []string{"-protocol_whitelist", mediaexec.ProtocolWhitelist}
	for _, item := range []struct {
		name      string
		arguments []string
		ffmpeg    []string
		ffprobe   []string
	}{
		{"one input", []string{"-v", "error", "-i", "in.mp4", "-y", "out.jpg"},
			append(append([]string{"-v", "error"}, whitelist...), "-i", "in.mp4", "-y", "out.jpg"),
			append(append([]string{}, whitelist...), "-v", "error", "-i", "in.mp4", "-y", "out.jpg")},
		{"two inputs", []string{"-i", "a.mp4", "-i", "b.mp4", "out.mp4"},
			append(append(append(append([]string{}, whitelist...), "-i", "a.mp4"), whitelist...), "-i", "b.mp4", "out.mp4"), nil},
		{"positional ffprobe input", []string{"-v", "error", "-show_format", "in.mp4"}, nil,
			append(append([]string{}, whitelist...), "-v", "error", "-show_format", "in.mp4")},
		{"version", []string{"-hide_banner", "-version"}, []string{"-hide_banner", "-version"}, []string{"-hide_banner", "-version"}},
		{"encoders", []string{"-hide_banner", "-encoders"}, []string{"-hide_banner", "-encoders"}, []string{"-hide_banner", "-encoders"}},
	} {
		if item.ffmpeg != nil {
			if got := mediaexec.FFmpegArgs(item.arguments); !slices.Equal(got, item.ffmpeg) {
				t.Errorf("%s: ffmpeg %q, want %q", item.name, got, item.ffmpeg)
			}
		}
		if item.ffprobe != nil {
			if got := mediaexec.FFprobeArgs(item.arguments); !slices.Equal(got, item.ffprobe) {
				t.Errorf("%s: ffprobe %q, want %q", item.name, got, item.ffprobe)
			}
		}
	}
	if mediaexec.ProtocolWhitelist != "file,crypto,data" {
		t.Fatalf("whitelist %q: Velvet reads only local files", mediaexec.ProtocolWhitelist)
	}
}

// listener counts connections to a local port standing in for any network source.
func listener(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	socket, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = socket.Close() })
	var connections atomic.Int64
	go func() {
		for {
			connection, err := socket.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			_ = connection.Close()
		}
	}()
	return "http://" + socket.Addr().String(), &connections
}

func tool(t *testing.T, env, name string) string {
	t.Helper()
	if pinned := strings.TrimSpace(os.Getenv(env)); pinned != "" {
		path, err := exec.LookPath(pinned)
		if err != nil {
			t.Fatalf("pinned %s is missing: %v", name, err)
		}
		return path
	}
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s is not on PATH and %s is unset", name, env)
	}
	return path
}

// An input that names the network fails closed and opens no connection (the
// packaged build has network protocols compiled in). Without the whitelist the same input does
// connect, which shows the fixture reaches the listener.
func TestNetworkInputFailsClosedWithoutConnecting(t *testing.T) {
	ffmpeg := tool(t, "VELVET_FFMPEG_PATH", "ffmpeg")
	ffprobe := tool(t, "VELVET_FFPROBE_PATH", "ffprobe")
	base, connections := listener(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(command *exec.Cmd) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		command = exec.CommandContext(ctx, command.Path, command.Args[1:]...)
		return command.Run()
	}
	ctx := context.Background()

	// Control: a network URL given directly, without the whitelist, connects.
	_ = run(exec.CommandContext(ctx, ffprobe, "-v", "error", "-rw_timeout", "2000000", base+"/control.mp4"))
	if connections.Load() == 0 {
		t.Fatal("control: ffprobe without the whitelist did not connect; the fixture does not reach the listener")
	}
	connections.Store(0)

	inputs := map[string]string{
		"direct URL":   base + "/direct.mp4",
		"local HLS":    write("list.m3u8", "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n"+base+"/seg.ts\n#EXT-X-ENDLIST\n"),
		"local DASH":   write("manifest.mpd", `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT2S" minBufferTime="PT1S" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011"><BaseURL>`+base+`/</BaseURL><Period><AdaptationSet mimeType="video/mp4"><Representation id="1" bandwidth="1000"><BaseURL>video.mp4</BaseURL></Representation></AdaptationSet></Period></MPD>`),
		"local concat": write("list.ffconcat", "ffconcat version 1.0\nfile '"+base+"/part.mp4'\n"),
	}
	for name, input := range inputs {
		probe := mediaexec.FFprobe(ctx, ffprobe, "-v", "error", "-show_format", input)
		if err := run(probe); err == nil {
			t.Errorf("%s: ffprobe read it", name)
		}
		read := mediaexec.FFmpeg(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", input, "-frames:v", "1", "-f", "null", "-")
		if err := run(read); err == nil {
			t.Errorf("%s: ffmpeg read it", name)
		}
		if got := connections.Load(); got != 0 {
			t.Fatalf("%s: %d connections reached the listener", name, got)
		}
	}
}

func TestRemoteFFmpegArgsPlacementAndRejections(t *testing.T) {
	sourceURL := "http://127.0.0.1:41234/jobs/job1/source"
	args := []string{"-nostdin", "-v", "error", "-i", mediaexec.RemoteSourceInput, "-c:v", "libx264", "media.m3u8"}
	got, err := mediaexec.RemoteFFmpegArgs(args, sourceURL)
	if err != nil {
		t.Fatalf("RemoteFFmpegArgs failed: %v", err)
	}
	want := []string{
		"-nostdin", "-v", "error",
		"-protocol_whitelist", mediaexec.RemoteSourceProtocols,
		"-format_whitelist", mediaexec.RemoteSourceFormats,
		"-i", sourceURL,
		"-c:v", "libx264", "media.m3u8",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RemoteFFmpegArgs = %q, want %q", got, want)
	}

	// Loopback IPv6 and localhost are also accepted.
	for _, validURL := range []string{
		"http://[::1]:8099/jobs/j/source",
		"http://localhost:8099/jobs/j/source",
	} {
		if _, err := mediaexec.RemoteFFmpegArgs(args, validURL); err != nil {
			t.Errorf("valid loopback URL %q rejected: %v", validURL, err)
		}
	}

	// Thread limit behaves as in FFmpegArgs.
	capped, err := mediaexec.RemoteFFmpegArgs(args, sourceURL, 2)
	if err != nil {
		t.Fatalf("RemoteFFmpegArgs with thread limit failed: %v", err)
	}
	if !slices.Contains(capped, "-filter_threads") || !slices.Contains(capped, "-protocol_whitelist") {
		t.Fatalf("capped RemoteFFmpegArgs missing thread limit or whitelist: %q", capped)
	}

	// Reject bad source URLs.
	for _, badURL := range []string{
		"",
		"https://127.0.0.1:8099/source",
		"http://192.0.2.10:8099/source",
		"http://gpu-host.example:8099/source",
		"http://user:pass@127.0.0.1:8099/source",
		"file:///etc/passwd",
		"http://127.0.0.1:8099/source\n",
	} {
		if _, err := mediaexec.RemoteFFmpegArgs(args, badURL); err == nil {
			t.Errorf("bad source URL %q was accepted", badURL)
		}
	}

	// Reject bad argument lists.
	for name, badArgs := range map[string][]string{
		"no input":              {"-nostdin", "media.m3u8"},
		"two inputs":            {"-i", mediaexec.RemoteSourceInput, "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
		"local path input":      {"-i", "/tmp/in.mp4", "media.m3u8"},
		"trailing -i":           {"-nostdin", "-i"},
		"protocol_whitelist":    {"-protocol_whitelist", "http,tcp,file", "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
		"protocol_blacklist":    {"-protocol_blacklist", "none", "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
		"format_whitelist":      {"-format_whitelist", "hls", "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
		"format_whitelist_eq":   {"-format_whitelist=hls", "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
		"protocol_whitelist_eq": {"-protocol_whitelist=all", "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
	} {
		if _, err := mediaexec.RemoteFFmpegArgs(badArgs, sourceURL); err == nil {
			t.Errorf("%s: bad arguments %q were accepted", name, badArgs)
		}
	}
}

func TestRemoteFFmpegDecodesLoopbackSourceAndBlocksNestedHLS(t *testing.T) {
	ffmpeg := tool(t, "VELVET_FFMPEG_PATH", "ffmpeg")
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.mp4")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	makeClip := mediaexec.FFmpeg(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"testsrc2=size=64x64:rate=10", "-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-y", clip)
	if output, err := makeClip.CombinedOutput(); err != nil {
		t.Fatalf("generate test clip: %v (%s)", err, strings.TrimSpace(string(output)))
	}

	sourceServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		file, err := os.Open(clip)
		if err != nil {
			http.Error(writer, "missing", http.StatusNotFound)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			http.Error(writer, "stat", http.StatusInternalServerError)
			return
		}
		http.ServeContent(writer, request, "clip.mp4", info.ModTime(), file)
	}))
	defer sourceServer.Close()

	decodeCmd, err := mediaexec.RemoteFFmpeg(ctx, ffmpeg, sourceServer.URL+"/clip.mp4",
		"-nostdin", "-v", "error", "-i", mediaexec.RemoteSourceInput, "-frames:v", "1", "-f", "null", "-")
	if err != nil {
		t.Fatalf("build RemoteFFmpeg: %v", err)
	}
	if output, err := decodeCmd.CombinedOutput(); err != nil {
		t.Fatalf("RemoteFFmpeg failed to decode loopback MP4: %v (%s)", err, strings.TrimSpace(string(output)))
	}

	// An HLS playlist served over loopback HTTP pointing to a second listener
	// must fail and make zero connections to the second listener.
	secondBase, connections := listener(t)
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\n" +
		secondBase + "/seg.ts\n#EXT-X-ENDLIST\n"
	manifestServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = writer.Write([]byte(playlist))
	}))
	defer manifestServer.Close()

	hlsCmd, err := mediaexec.RemoteFFmpeg(ctx, ffmpeg, manifestServer.URL+"/list.m3u8",
		"-nostdin", "-v", "error", "-i", mediaexec.RemoteSourceInput, "-frames:v", "1", "-f", "null", "-")
	if err != nil {
		t.Fatalf("build RemoteFFmpeg for HLS test: %v", err)
	}
	if err := hlsCmd.Run(); err == nil {
		t.Fatal("RemoteFFmpeg accepted an HLS playlist over loopback HTTP")
	}
	if got := connections.Load(); got != 0 {
		t.Fatalf("RemoteFFmpeg made %d connections to the nested HLS segment URL, want 0", got)
	}
}
