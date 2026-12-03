package remotetranscode

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxPlaylistBytes bounds a playlist a worker sends. The playback publisher
// refuses a larger one anyway; refusing it at placement keeps a broken worker
// from making the server buffer up to MaxFileFrameBytes.
const MaxPlaylistBytes = 8 << 20

// playlistTags are the tags FFmpeg's HLS muxer writes in an fMP4 media
// playlist, matched by prefix. None carries a URI: EXT-X-MAP, the one tag
// that does, is checked on its own.
var playlistTags = []string{
	"#EXTM3U",
	"#EXT-X-VERSION:",
	"#EXT-X-TARGETDURATION:",
	"#EXT-X-MEDIA-SEQUENCE:",
	"#EXT-X-DISCONTINUITY-SEQUENCE:",
	"#EXT-X-PLAYLIST-TYPE:",
	"#EXT-X-INDEPENDENT-SEGMENTS",
	"#EXT-X-PROGRAM-DATE-TIME:",
	"#EXT-X-DISCONTINUITY",
	"#EXTINF:",
	"#EXT-X-ENDLIST",
}

var playlistMapTag = regexp.MustCompile(`^#EXT-X-MAP:URI="([^"]*)"$`)

// validateRemotePlaylist checks a media playlist a worker sent, before the
// server places it. With local FFmpeg the server wrote the playlist itself; a
// worker on another host is trusted with its output files only. The playlist
// may therefore name only this job's own outputs (no other playlist) and carry
// only the tags FFmpeg's HLS muxer writes, so no URI a worker chose reaches a
// viewer's player or the server's own FFprobe.
func validateRemotePlaylist(body []byte, outputs *regexp.Regexp) error {
	if len(body) > MaxPlaylistBytes {
		return fmt.Errorf("playlist exceeds %d bytes", MaxPlaylistBytes)
	}
	if !utf8.Valid(body) || strings.ContainsAny(string(body), "\r\x00") {
		return errors.New("playlist is not plain UTF-8 text with LF line endings")
	}
	lines := strings.Split(string(body), "\n")
	if lines[0] != "#EXTM3U" {
		return errors.New("playlist does not start with #EXTM3U")
	}
	validURI := func(name string) bool {
		return ValidOutputName(name) && !strings.HasSuffix(name, ".m3u8") &&
			(outputs == nil || outputs.MatchString(name))
	}
	for number, line := range lines {
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			match := playlistMapTag.FindStringSubmatch(line)
			if match == nil || !validURI(match[1]) {
				return fmt.Errorf("line %d: EXT-X-MAP must name one of this job's output files", number+1)
			}
		case strings.HasPrefix(line, "#"):
			if !knownPlaylistTag(line) {
				return fmt.Errorf("line %d: tag not written by FFmpeg's HLS muxer", number+1)
			}
		default:
			if !validURI(line) {
				return fmt.Errorf("line %d: segment URI must name one of this job's output files", number+1)
			}
		}
	}
	return nil
}

func knownPlaylistTag(line string) bool {
	for _, tag := range playlistTags {
		if strings.HasSuffix(tag, ":") {
			if strings.HasPrefix(line, tag) {
				return true
			}
		} else if line == tag {
			return true
		}
	}
	return false
}
