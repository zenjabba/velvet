package mediaexec_test

import (
	"context"
	"slices"
	"testing"

	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
)

func TestWithRemoteSourceOpensOnlyThePlaceholderAsTheRelay(t *testing.T) {
	sourceURL := "http://127.0.0.1:41234/jobs/job1/source"
	ctx, err := mediaexec.WithRemoteSource(context.Background(), sourceURL)
	if err != nil {
		t.Fatalf("WithRemoteSource: %v", err)
	}
	// A segmented preview opens the source once per segment; its concat join
	// reads a local list. Only the source inputs may use the network.
	command := mediaexec.FFmpeg(ctx, "ffmpeg", "-ss", "1", "-i", mediaexec.RemoteSourceInput,
		"-ss", "9", "-i", mediaexec.RemoteSourceInput, "-f", "concat", "-i", "parts.ffconcat", "out.mp4")
	want := []string{"ffmpeg", "-ss", "1",
		"-protocol_whitelist", mediaexec.RemoteSourceProtocols, "-format_whitelist", mediaexec.RemoteSourceFormats, "-multiple_requests", "1", "-initial_request_size", "32768", "-request_size", "32768", "-recv_buffer_size", "65536",
		"-i", sourceURL, "-ss", "9",
		"-protocol_whitelist", mediaexec.RemoteSourceProtocols, "-format_whitelist", mediaexec.RemoteSourceFormats, "-multiple_requests", "1", "-initial_request_size", "32768", "-request_size", "32768", "-recv_buffer_size", "65536",
		"-i", sourceURL, "-f", "concat",
		"-protocol_whitelist", mediaexec.ProtocolWhitelist, "-i", "parts.ffconcat", "out.mp4"}
	if !slices.Equal(command.Args, want) {
		t.Fatalf("FFmpeg args = %q, want %q", command.Args, want)
	}

	probe := mediaexec.FFprobe(ctx, "ffprobe", "-v", "error", "-show_streams", mediaexec.RemoteSourceInput)
	wantProbe := []string{"ffprobe", "-protocol_whitelist", mediaexec.RemoteSourceProtocols,
		"-format_whitelist", mediaexec.RemoteSourceFormats, "-multiple_requests", "1", "-initial_request_size", "32768", "-request_size", "32768", "-recv_buffer_size", "65536", "-v", "error", "-show_streams", sourceURL}
	if !slices.Equal(probe.Args, wantProbe) {
		t.Fatalf("FFprobe args = %q, want %q", probe.Args, wantProbe)
	}
	// A probe of a local output under the same context stays local.
	local := mediaexec.FFprobe(ctx, "ffprobe", "-v", "error", "out.mp4")
	if !slices.Equal(local.Args, []string{"ffprobe", "-protocol_whitelist", mediaexec.ProtocolWhitelist,
		"-v", "error", "out.mp4"}) {
		t.Fatalf("local FFprobe args = %q", local.Args)
	}
}

func TestRemoteSourcePlaceholderStaysClosedWithoutTheContext(t *testing.T) {
	command := mediaexec.FFmpeg(context.Background(), "ffmpeg", "-i", mediaexec.RemoteSourceInput, "out.jpg")
	want := []string{"ffmpeg", "-protocol_whitelist", mediaexec.ProtocolWhitelist, "-i",
		mediaexec.RemoteSourceInput, "out.jpg"}
	if !slices.Equal(command.Args, want) {
		t.Fatalf("FFmpeg args = %q, want %q", command.Args, want)
	}
	for _, bad := range []string{"", "http://192.0.2.10:8091/v1/source/x", "https://127.0.0.1/x", "file:///etc/passwd"} {
		if _, err := mediaexec.WithRemoteSource(context.Background(), bad); err == nil {
			t.Errorf("WithRemoteSource(%q) accepted a URL that is not a plain loopback http URL", bad)
		}
	}
}
