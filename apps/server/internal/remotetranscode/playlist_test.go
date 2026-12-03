package remotetranscode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var testPlaybackOutputs = regexp.MustCompile(`^(media\.m3u8|init\.mp4|segment-[0-9]{6,}\.m4s)$`)

// What FFmpeg's HLS muxer writes for a playback run (fMP4, event playlist).
const testFFmpegPlaylist = "#EXTM3U\n" +
	"#EXT-X-VERSION:7\n" +
	"#EXT-X-TARGETDURATION:2\n" +
	"#EXT-X-MEDIA-SEQUENCE:0\n" +
	"#EXT-X-PLAYLIST-TYPE:EVENT\n" +
	"#EXT-X-INDEPENDENT-SEGMENTS\n" +
	"#EXT-X-MAP:URI=\"init.mp4\"\n" +
	"#EXTINF:2.000000,\n" +
	"segment-000000.m4s\n" +
	"#EXTINF:2.000000,\n" +
	"segment-000001.m4s\n" +
	"#EXT-X-ENDLIST\n"

func TestValidateRemotePlaylist(t *testing.T) {
	if err := validateRemotePlaylist([]byte(testFFmpegPlaylist), testPlaybackOutputs); err != nil {
		t.Fatalf("FFmpeg playlist rejected: %v", err)
	}
	bad := map[string]string{
		"key URI":           strings.Replace(testFFmpegPlaylist, "#EXT-X-INDEPENDENT-SEGMENTS\n", "#EXT-X-KEY:METHOD=AES-128,URI=\"https://198.51.100.7/k\"\n", 1),
		"media URI":         strings.Replace(testFFmpegPlaylist, "#EXT-X-INDEPENDENT-SEGMENTS\n", "#EXT-X-MEDIA:TYPE=AUDIO,URI=\"/etc/passwd\"\n", 1),
		"absolute segment":  strings.Replace(testFFmpegPlaylist, "segment-000001.m4s", "/var/lib/velvet/data.db", 1),
		"remote segment":    strings.Replace(testFFmpegPlaylist, "segment-000001.m4s", "http://198.51.100.7/s.m4s", 1),
		"unlisted output":   strings.Replace(testFFmpegPlaylist, "segment-000001.m4s", "captions.vtt", 1),
		"nested playlist":   strings.Replace(testFFmpegPlaylist, "segment-000001.m4s", "media.m3u8", 1),
		"map elsewhere":     strings.Replace(testFFmpegPlaylist, `URI="init.mp4"`, `URI="file:/etc/hosts"`, 1),
		"map byte range":    strings.Replace(testFFmpegPlaylist, `URI="init.mp4"`, `URI="init.mp4",BYTERANGE="10@0"`, 1),
		"carriage returns":  strings.ReplaceAll(testFFmpegPlaylist, "\n", "\r\n"),
		"not a playlist":    "segment-000000.m4s\n",
		"unknown tag":       strings.Replace(testFFmpegPlaylist, "#EXT-X-ENDLIST", "#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"x\"", 1),
		"plain comment":     strings.Replace(testFFmpegPlaylist, "#EXT-X-ENDLIST", "# note", 1),
		"tag prefix abused": strings.Replace(testFFmpegPlaylist, "#EXT-X-ENDLIST", "#EXT-X-ENDLISTX", 1),
	}
	for name, playlist := range bad {
		if err := validateRemotePlaylist([]byte(playlist), testPlaybackOutputs); err == nil {
			t.Errorf("%s: playlist accepted", name)
		}
	}
}

func TestPlaceFileRejectsUnsafePlaylist(t *testing.T) {
	dir := t.TempDir()
	unsafe := strings.Replace(testFFmpegPlaylist, "#EXT-X-INDEPENDENT-SEGMENTS\n",
		"#EXT-X-KEY:METHOD=AES-128,URI=\"https://198.51.100.7/k\"\n", 1)
	err := placeFile(context.Background(), dir, "media.m3u8", testPlaybackOutputs, int64(len(unsafe)),
		strings.NewReader(unsafe), nil)
	if !errors.Is(err, errPlacementRejected) {
		t.Fatalf("unsafe playlist error = %v, want a placement rejection", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("rejected playlist left %d files behind", len(entries))
	}

	if err := placeFile(context.Background(), dir, "media.m3u8", testPlaybackOutputs, int64(len(testFFmpegPlaylist)),
		strings.NewReader(testFFmpegPlaylist), nil); err != nil {
		t.Fatalf("FFmpeg playlist placement: %v", err)
	}
	placed, err := os.ReadFile(filepath.Join(dir, "media.m3u8"))
	if err != nil || string(placed) != testFFmpegPlaylist {
		t.Fatalf("placed playlist = %q, %v", placed, err)
	}

	err = placeFile(context.Background(), dir, "media.m3u8", testPlaybackOutputs, MaxPlaylistBytes+1,
		strings.NewReader(""), nil)
	if !errors.Is(err, errPlacementRejected) {
		t.Fatalf("oversized playlist error = %v, want a placement rejection", err)
	}
}
