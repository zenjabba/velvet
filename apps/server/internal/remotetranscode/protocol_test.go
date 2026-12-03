package remotetranscode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Velvet-Project/velvet-server/internal/generatedassets"
	"github.com/Velvet-Project/velvet-server/internal/mediaexec"
)

func TestFramesRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameStdout, []byte("out-chunk")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameStderr, []byte("err-chunk")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameHeartbeat, nil); err != nil {
		t.Fatal(err)
	}
	fileData := []byte("fmp4-bytes-0123456789")
	if err := WriteFileFrame(&buf, "init.mp4", int64(len(fileData)), bytes.NewReader(fileData)); err != nil {
		t.Fatal(err)
	}
	if err := WriteExitFrame(&buf, ExitPayload{ExitCode: 0}); err != nil {
		t.Fatal(err)
	}

	var gotOut, gotErr bytes.Buffer
	heartbeats := 0
	files := map[string][]byte{}
	var gotExit *ExitPayload

	handler := FrameHandler{
		OnStdout: func(b []byte) error { gotOut.Write(b); return nil },
		OnStderr: func(b []byte) error { gotErr.Write(b); return nil },
		OnHeartbeat: func() error {
			heartbeats++
			return nil
		},
		OnFile: func(name string, size int64, body io.Reader) error {
			data, err := io.ReadAll(body)
			if err != nil {
				return err
			}
			if int64(len(data)) != size {
				t.Fatalf("file %q read %d bytes, want %d", name, len(data), size)
			}
			files[name] = data
			return nil
		},
		OnExit: func(exit ExitPayload) error {
			copied := exit
			gotExit = &copied
			return nil
		},
	}

	for {
		_, err := ReadFrame(&buf, handler)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
	}

	if gotOut.String() != "out-chunk" || gotErr.String() != "err-chunk" || heartbeats != 1 {
		t.Fatalf("got stdout=%q stderr=%q heartbeats=%d", gotOut.String(), gotErr.String(), heartbeats)
	}
	if !bytes.Equal(files["init.mp4"], fileData) {
		t.Fatalf("file init.mp4 = %q, want %q", files["init.mp4"], fileData)
	}
	if gotExit == nil || gotExit.ExitCode != 0 || gotExit.Error != "" {
		t.Fatalf("exit = %+v, want exitCode 0", gotExit)
	}
}

func TestReadFrameRejectsMalformedStreams(t *testing.T) {
	makeHeader := func(frameType byte, length uint32) []byte {
		var h [5]byte
		h[0] = frameType
		binary.BigEndian.PutUint32(h[1:], length)
		return h[:]
	}

	cases := map[string][]byte{
		"unknown type":          makeHeader('Z', 0),
		"oversized stdout":      makeHeader(FrameStdout, MaxStreamChunkBytes+1),
		"oversized stderr":      makeHeader(FrameStderr, MaxStreamChunkBytes+1),
		"non-empty heartbeat":   append(makeHeader(FrameHeartbeat, 1), 'x'),
		"empty exit":            makeHeader(FrameExit, 0),
		"oversized exit":        makeHeader(FrameExit, MaxExitFrameBytes+1),
		"truncated header":      []byte{FrameStdout, 0, 0},
		"truncated payload":     append(makeHeader(FrameStdout, 10), []byte("short")...),
		"oversized file":        append(append(makeHeader(FrameFile, MaxFileFrameBytes+2+4+1), 0, 4), []byte("a.ts")...),
		"truncated file body":   append(append(makeHeader(FrameFile, 2+8+10), 0, 8), []byte("init.mp4123")...),
		"unsafe file frame":     append(append(makeHeader(FrameFile, 2+4+1), 0, 4), []byte("../x1")...),
		"tmp suffix file frame": append(append(makeHeader(FrameFile, 2+5+1), 0, 5), []byte("a.tmp1")...),
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ReadFrame(bytes.NewReader(raw), FrameHandler{})
			if err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("%s: err = %v, want non-EOF error", name, err)
			}
		})
	}
}

func TestValidateJobRequest(t *testing.T) {
	validID := strings.Repeat("a", 32)
	valid := JobRequest{
		JobID:          validID,
		SourceID:       strings.Repeat("b", 43),
		Arguments:      []string{"-nostdin", "-i", mediaexec.RemoteSourceInput, "media.m3u8"},
		TimeoutSeconds: 600,
	}
	if err := ValidateJobRequest(valid); err != nil {
		t.Fatalf("valid job request rejected: %v", err)
	}

	tooMany := make([]string, MaxJobArguments+1)
	tooMany[0], tooMany[1] = "-i", mediaexec.RemoteSourceInput
	for index := 2; index < len(tooMany); index++ {
		tooMany[index] = "-y"
	}

	invalidCases := map[string]JobRequest{
		"short jobId":        {JobID: "short", SourceID: valid.SourceID, Arguments: valid.Arguments, TimeoutSeconds: 60},
		"bad sourceId":       {JobID: validID, SourceID: "bad/id", Arguments: valid.Arguments, TimeoutSeconds: 60},
		"zero timeout":       {JobID: validID, SourceID: valid.SourceID, Arguments: valid.Arguments, TimeoutSeconds: 0},
		"too many args":      {JobID: validID, SourceID: valid.SourceID, Arguments: tooMany, TimeoutSeconds: 60},
		"oversized arg":      {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-i", mediaexec.RemoteSourceInput, strings.Repeat("x", MaxJobArgumentBytes+1)}, TimeoutSeconds: 60},
		"no -i":              {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-nostdin", "media.m3u8"}, TimeoutSeconds: 60},
		"two -i":             {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-i", mediaexec.RemoteSourceInput, "-i", mediaexec.RemoteSourceInput, "media.m3u8"}, TimeoutSeconds: 60},
		"local -i":           {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-i", "/etc/passwd", "media.m3u8"}, TimeoutSeconds: 60},
		"protocol_whitelist": {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-protocol_whitelist", "file", "-i", mediaexec.RemoteSourceInput, "media.m3u8"}, TimeoutSeconds: 60},
		"protocol_blacklist": {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-protocol_blacklist", "none", "-i", mediaexec.RemoteSourceInput, "media.m3u8"}, TimeoutSeconds: 60},
		"format_whitelist":   {JobID: validID, SourceID: valid.SourceID, Arguments: []string{"-format_whitelist", "hls", "-i", mediaexec.RemoteSourceInput, "media.m3u8"}, TimeoutSeconds: 60},
	}
	for name, req := range invalidCases {
		t.Run(name, func(t *testing.T) {
			err := ValidateJobRequest(req)
			if err == nil {
				t.Fatalf("%s: expected validation error", name)
			}
			if req.SourceID != "" && strings.Contains(err.Error(), req.SourceID) {
				t.Fatalf("%s: validation error leaked sourceId: %v", name, err)
			}
		})
	}
}

func TestValidateGenerateRequest(t *testing.T) {
	still := generatedassets.RemoteJob{AssetType: "thumbnail",
		Params: generatedassets.RemoteParams{Width: 320, Height: 180, TimestampMS: 12_000}}
	valid := GenerateRequest{JobID: strings.Repeat("a", 32), SourceID: strings.Repeat("b", 43), TimeoutSeconds: 600,
		Backend: "vaapi", Selector: "/dev/dri/renderD128", Job: still}
	if err := ValidateGenerateRequest(valid); err != nil {
		t.Fatalf("valid generate request rejected: %v", err)
	}
	software := valid
	software.Backend, software.Selector = "software", ""
	if err := ValidateGenerateRequest(software); err != nil {
		t.Fatalf("valid software request rejected: %v", err)
	}
	for assetType, want := range map[string]string{"thumbnail": "generated.jpg", "sprite": "generated.jpg",
		"preview": "generated.mp4", "preview_stereo": "generated.mp4", "vtt": "", "transcoded_rendition": ""} {
		if name, limit := GeneratedOutput(assetType); name != want || (name != "") != (limit > 0) {
			t.Fatalf("GeneratedOutput(%q) = %q, %d; want %q", assetType, name, limit, want)
		}
	}
	change := func(edit func(*GenerateRequest)) GenerateRequest {
		request := valid
		edit(&request)
		return request
	}
	invalidCases := map[string]GenerateRequest{
		"short jobId":                       change(func(request *GenerateRequest) { request.JobID = "short" }),
		"bad sourceId":                      change(func(request *GenerateRequest) { request.SourceID = "bad/id" }),
		"zero timeout":                      change(func(request *GenerateRequest) { request.TimeoutSeconds = 0 }),
		"an asset type workers do not make": change(func(request *GenerateRequest) { request.Job.AssetType = "vtt" }),
		"a backend that cannot decode":      change(func(request *GenerateRequest) { request.Backend = "opencl" }),
		"a software selector":               change(func(request *GenerateRequest) { request.Backend = "software" }),
		"a selector with a newline": change(func(request *GenerateRequest) {
			request.Selector = "/dev/dri/renderD128\n-i"
		}),
		"a long selector":     change(func(request *GenerateRequest) { request.Selector = strings.Repeat("x", 257) }),
		"a job out of bounds": change(func(request *GenerateRequest) { request.Job.Params.Width = 20_000 }),
	}
	for name, request := range invalidCases {
		t.Run(name, func(t *testing.T) {
			err := ValidateGenerateRequest(request)
			if err == nil {
				t.Fatalf("%s: expected validation error", name)
			}
			if strings.Contains(err.Error(), valid.SourceID) {
				t.Fatalf("%s: validation error leaked sourceId: %v", name, err)
			}
		})
	}
}
