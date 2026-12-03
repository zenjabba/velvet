package playback

import (
	"context"
	"regexp"

	"github.com/Velvet-Project/velvet-server/internal/hardwarestall"
	"github.com/Velvet-Project/velvet-server/internal/remotetranscode"
)

// RemoteRunner offloads playback FFmpeg runs to a remote transcode worker.
// *remotetranscode.Pool implements this interface; a nil RemoteRunner keeps
// every playback transcode local.
type RemoteRunner interface {
	Start(ctx context.Context, job remotetranscode.Job) (*hardwarestall.Command, error)
	SoftwareWorker() (worker string, threads int, ok bool)
}

var _ RemoteRunner = (*remotetranscode.Pool)(nil)

// remoteRun carries the remote worker target and local source path for one
// supervised playback transcode.
type remoteRun struct {
	worker   string
	executor string
	source   string
}

var playbackRemoteOutputs = regexp.MustCompile(`^(media\.m3u8|init\.mp4|segment-[0-9]{6,}\.m4s)$`)
