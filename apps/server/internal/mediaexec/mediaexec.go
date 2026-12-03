// Package mediaexec builds every ffmpeg and ffprobe command Velvet runs.
//
// The packaged FFmpeg has network protocols compiled in (TLS, SSH, SRT, HTTP), and local Velvet
// operations never need network input: they read local media files, the crypto protocol a local
// encrypted HLS playlist uses, and data: URIs. So every local input is opened under
// -protocol_whitelist file,crypto,data, and a URL nested in a local HLS, DASH or concat file is
// held to the same list. Outputs are local paths or stdout that Velvet chooses, and are not
// restricted.
//
// Only a remote transcode worker's job widens the whitelist, through RemoteFFmpeg /
// RemoteFFmpegArgs, and only for the one loopback HTTP URL its local source relay serves: it opens
// that single input under -protocol_whitelist http,tcp and -format_whitelist restricted to
// single-file media demuxers so no manifest input can make FFmpeg fetch other URLs. A remote
// generation job runs Velvet's own asset generators on the worker with a context from
// WithRemoteSource: FFmpeg and FFprobe then open each RemoteSourceInput input as that one relay URL
// under the same two lists, and every other input (frame tiles, preview parts) stays local.
//
// Build every ffmpeg and ffprobe command with FFmpeg, FFprobe or RemoteFFmpeg (or, when a wrapper
// such as nice runs the tool, with FFmpegArgs, FFprobeArgs or RemoteFFmpegArgs); a contract test
// fails on a command built any other way.
package mediaexec

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

const BackgroundThreadCap = 4

type threadLimitKey struct{}

// WithThreadLimit carries the admitted per-process allotment through child
// commands. Playback and interactive work keep the zero-value tool defaults.
func WithThreadLimit(ctx context.Context, threads int) context.Context {
	return context.WithValue(ctx, threadLimitKey{}, max(1, min(BackgroundThreadCap, threads)))
}

func ThreadLimit(ctx context.Context) int {
	threads, _ := ctx.Value(threadLimitKey{}).(int)
	return threads
}

// ProtocolWhitelist is every protocol a local ffmpeg or ffprobe input may open.
const ProtocolWhitelist = "file,crypto,data"

// RemoteSourceInput is the placeholder input Velvet Server sends in a remote
// transcode job's argument list; the worker replaces it with its loopback
// source relay URL via RemoteFFmpegArgs.
const RemoteSourceInput = "velvet-remote-source:"

// RemoteSourceProtocols is the protocol whitelist for a worker's single
// loopback relay input.
const RemoteSourceProtocols = "http,tcp"

// RemoteSourceFormats restricts a worker's remote input to single-file media
// demuxers so a playlist or concat manifest cannot make FFmpeg open other URLs.
const RemoteSourceFormats = "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,asf,flv,mpegts,mpeg,mpegvideo,ogg,mxf,rm,dv,h264,hevc,m4v,nut,wtv"

// informational are the flags of a call that opens no input (it prints the build's version,
// configuration or components), which take no whitelist.
var informational = []string{"-version", "-buildconf", "-formats", "-demuxers", "-muxers", "-devices",
	"-codecs", "-decoders", "-encoders", "-bsfs", "-protocols", "-filters", "-pix_fmts", "-layouts",
	"-sample_fmts", "-colors", "-hwaccels", "-L", "-h", "-help", "--help"}

func isInformational(arguments []string) bool {
	for _, argument := range arguments {
		if slices.Contains(informational, argument) {
			return true
		}
	}
	return false
}

// FFmpegArgs returns arguments with -protocol_whitelist before every -i: an ffmpeg input option
// applies to the next input only.
func FFmpegArgs(arguments []string, limits ...int) []string {
	if len(limits) != 0 && limits[0] > 0 && slices.Contains(arguments, "-i") {
		arguments = cappedFFmpegArgs(arguments, limits[0])
	}
	result := make([]string, 0, len(arguments)+4)
	for _, argument := range arguments {
		if argument == "-i" {
			result = append(result, "-protocol_whitelist", ProtocolWhitelist)
		}
		result = append(result, argument)
	}
	return result
}

// Generated media commands have one output, supplied as the last argument.
// The decoder limit is per input. An explicit lower decoder limit (such as
// pHash's one-thread variance pass) keeps its original value.
func cappedFFmpegArgs(arguments []string, limit int) []string {
	inputs := 0
	for index := 0; index < len(arguments)-1; index++ {
		if arguments[index] == "-i" {
			inputs++
			index++
		}
	}
	decodeLimit := max(1, limit/inputs)
	encoding := false
	result := make([]string, 0, len(arguments)+10)
	result = append(result, "-filter_threads", "1", "-filter_complex_threads", "1")
	explicit := false
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if (argument == "-threads" || strings.HasPrefix(argument, "-threads:")) && index+1 < len(arguments) {
			index++
			cap := decodeLimit
			if encoding {
				cap = limit
			}
			count, err := strconv.Atoi(arguments[index])
			if err != nil || count <= 0 || count > cap {
				count = cap
			}
			result = append(result, argument, strconv.Itoa(count))
			explicit = argument == "-threads"
			continue
		}
		if argument == "-i" && index+1 < len(arguments) {
			if !explicit {
				result = append(result, "-threads", strconv.Itoa(decodeLimit))
			}
			index++
			result = append(result, argument, arguments[index])
			explicit = false
			inputs--
			encoding = inputs == 0
			continue
		}
		if index == len(arguments)-1 && !explicit {
			result = append(result, "-threads", strconv.Itoa(limit))
		}
		result = append(result, argument)
	}
	return result
}

// FFprobeArgs returns arguments with -protocol_whitelist first (ffprobe's input is positional),
// unless the call is informational.
func FFprobeArgs(arguments []string, limits ...int) []string {
	if isInformational(arguments) {
		return slices.Clone(arguments)
	}
	options := []string{"-protocol_whitelist", ProtocolWhitelist}
	if len(limits) != 0 && limits[0] > 0 {
		options = append(options, "-threads", strconv.Itoa(limits[0]))
	}
	return append(options, arguments...)
}

// FFmpeg is exec.CommandContext for the ffmpeg at path, with every input whitelisted. Under
// WithRemoteSource each RemoteSourceInput input opens the relay URL instead.
func FFmpeg(ctx context.Context, path string, arguments ...string) *exec.Cmd {
	resolved := FFmpegArgs(arguments, ThreadLimit(ctx))
	if sourceURL := remoteSource(ctx); sourceURL != "" {
		resolved = remoteSourceInputs(resolved, sourceURL)
	}
	return exec.CommandContext(ctx, path, resolved...)
}

// FFprobe is exec.CommandContext for the ffprobe at path, with its input whitelisted. Under
// WithRemoteSource a RemoteSourceInput input opens the relay URL instead.
func FFprobe(ctx context.Context, path string, arguments ...string) *exec.Cmd {
	if sourceURL := remoteSource(ctx); sourceURL != "" && slices.Contains(arguments, RemoteSourceInput) &&
		!isInformational(arguments) {
		options := remoteSourceOptions()
		if limit := ThreadLimit(ctx); limit > 0 {
			options = append(options, "-threads", strconv.Itoa(limit))
		}
		resolved := append(options, arguments...)
		for index, argument := range resolved {
			if argument == RemoteSourceInput {
				resolved[index] = sourceURL
			}
		}
		return exec.CommandContext(ctx, path, resolved...)
	}
	return exec.CommandContext(ctx, path, FFprobeArgs(arguments, ThreadLimit(ctx))...)
}

type remoteSourceKey struct{}

// remoteSourceRequests are the HTTP options of a generation job's relay input. FFmpeg asks for
// bounded 32 KiB ranges on one kept-alive connection, each only when it has read the last: the
// blocks a local FFmpeg reads a file in, so what it asks for is what it would read locally. The
// relay reads ahead only along ranges that follow one another. Its socket buffer is bounded too,
// so little that it has not read is in flight when it seeks.
var remoteSourceRequests = []string{"-multiple_requests", "1", "-initial_request_size", "32768",
	"-request_size", "32768", "-recv_buffer_size", "65536"}

// remoteSourceOptions are the input options of a RemoteSourceInput input under WithRemoteSource.
func remoteSourceOptions() []string {
	return append([]string{"-protocol_whitelist", RemoteSourceProtocols, "-format_whitelist", RemoteSourceFormats},
		remoteSourceRequests...)
}

// WithRemoteSource returns ctx under which FFmpeg and FFprobe open every RemoteSourceInput input as
// sourceURL, a worker's loopback source relay, under RemoteSourceProtocols and RemoteSourceFormats.
// Every other input keeps ProtocolWhitelist. Without it RemoteSourceInput is passed through as it
// is, and FFmpeg has no protocol that opens it.
func WithRemoteSource(ctx context.Context, sourceURL string) (context.Context, error) {
	if err := validateLoopbackSourceURL(sourceURL); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, remoteSourceKey{}, sourceURL), nil
}

func remoteSource(ctx context.Context) string {
	sourceURL, _ := ctx.Value(remoteSourceKey{}).(string)
	return sourceURL
}

// remoteSourceInputs widens the whitelist FFmpegArgs placed before each RemoteSourceInput input,
// adds the single-file format list and puts sourceURL in its place.
func remoteSourceInputs(arguments []string, sourceURL string) []string {
	result := make([]string, 0, len(arguments)+4)
	for index := 0; index < len(arguments); index++ {
		if index+3 < len(arguments) && arguments[index] == "-protocol_whitelist" &&
			arguments[index+1] == ProtocolWhitelist && arguments[index+2] == "-i" && arguments[index+3] == RemoteSourceInput {
			result = append(append(result, remoteSourceOptions()...), "-i", sourceURL)
			index += 3
			continue
		}
		result = append(result, arguments[index])
	}
	return result
}

var forbiddenRemoteOptions = []string{"-protocol_whitelist", "-protocol_blacklist", "-format_whitelist"}

func isForbiddenRemoteOption(argument string) bool {
	for _, option := range forbiddenRemoteOptions {
		if argument == option || strings.HasPrefix(argument, option+"=") {
			return true
		}
	}
	return false
}

func validateLoopbackSourceURL(sourceURL string) error {
	if sourceURL == "" || strings.TrimSpace(sourceURL) != sourceURL || strings.ContainsAny(sourceURL, "\x00\r\n") {
		return errors.New("remote source URL is invalid")
	}
	parsed, err := url.Parse(sourceURL)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.Host == "" || parsed.Opaque != "" {
		return errors.New("remote source URL must be a plain loopback http URL")
	}
	host := parsed.Hostname()
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return errors.New("remote source URL must target a loopback host")
	}
	return nil
}

// RemoteFFmpegArgs validates a remote job's arguments, widens the whitelist for
// its single loopback sourceURL input, and replaces RemoteSourceInput with
// sourceURL. Thread limits behave as in FFmpegArgs.
func RemoteFFmpegArgs(arguments []string, sourceURL string, limits ...int) ([]string, error) {
	if err := validateLoopbackSourceURL(sourceURL); err != nil {
		return nil, err
	}
	inputs := 0
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if isForbiddenRemoteOption(argument) {
			return nil, fmt.Errorf("remote FFmpeg arguments must not include %s", argument)
		}
		if argument == "-i" {
			if index+1 >= len(arguments) {
				return nil, errors.New("remote FFmpeg -i flag is missing its input value")
			}
			inputs++
			if arguments[index+1] != RemoteSourceInput {
				return nil, errors.New("remote FFmpeg input must be the remote source placeholder")
			}
			index++
		}
	}
	if inputs != 1 {
		return nil, fmt.Errorf("remote FFmpeg arguments must contain exactly one -i input (got %d)", inputs)
	}
	if len(limits) != 0 && limits[0] > 0 {
		arguments = cappedFFmpegArgs(arguments, limits[0])
	}
	result := make([]string, 0, len(arguments)+4)
	for index := 0; index < len(arguments); index++ {
		if arguments[index] == "-i" && index+1 < len(arguments) {
			result = append(result,
				"-protocol_whitelist", RemoteSourceProtocols,
				"-format_whitelist", RemoteSourceFormats,
				"-i", sourceURL,
			)
			index++
			continue
		}
		result = append(result, arguments[index])
	}
	return result, nil
}

// RemoteFFmpeg is exec.CommandContext for a transcode worker's ffmpeg, opening
// only its loopback source relay URL under RemoteSourceProtocols and
// RemoteSourceFormats.
func RemoteFFmpeg(ctx context.Context, path, sourceURL string, arguments ...string) (*exec.Cmd, error) {
	resolved, err := RemoteFFmpegArgs(arguments, sourceURL, ThreadLimit(ctx))
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, path, resolved...), nil
}
