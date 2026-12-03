package remotetranscode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A generation job's FFmpeg asks the relay for bounded ranges
// (mediaexec's remote source options: -request_size), on demand, so what it
// asks for is what it reads, as a local FFmpeg reads a file. Passed through
// as they come, those ranges read the source exactly but cost one source
// request per 32 KiB of a long sequential read. So once a stream of ranges
// that follow one another has read relayReadAheadAfter, the relay reads
// ahead along it, in proportion to what FFmpeg has read on it: a range that
// does not continue an earlier one, or continues a stream still within its
// first relayReadAheadAfter, is fetched exactly as asked; past that, a
// continuing range is served from the stream's source window, and when the
// window is spent the next one is a sixteenth of what the stream has read
// (relayReadAheadShare), at least the range asked for and at most
// relayMaxWindow. Stills, scene covers and the other short reads are read
// exactly. A long stream FFmpeg leaves (it seeks, or it is done) leaves at
// most the unread rest of one window: what the source server reads for it is
// at most a sixteenth more than FFmpeg read past its first
// relayReadAheadAfter.
const (
	relayMaxWindow = 4 << 20
	// relayReadAheadAfter is what a stream reads exactly, range by range,
	// before the relay reads ahead along it.
	relayReadAheadAfter = 4 << 20
	// relayReadAheadShare is the share of a stream's reads its next window
	// reads ahead: one in sixteen.
	relayReadAheadShare = 16
	// relayMaxStreams bounds the sequential streams a job keeps open: one
	// per FFmpeg input reading at once (a preview batch opens a few).
	relayMaxStreams = 4
)

// readStream is a source window still open for a job: its body yields
// offset next onward, up to end. start is where the stream began.
type readStream struct {
	body             io.ReadCloser
	start, next, end int64
	total            int64
	contentType      string
	busy             bool
	used             time.Time
}

func (stream *readStream) close() {
	if stream.body != nil {
		_ = stream.body.Close()
		stream.body = nil
	}
}

// readStreams are a windowed job's open streams. Their windows are fetched
// under ctx, the job's, not under the FFmpeg request that asked first: a
// window outlives that request, and ctx ends when the job is unregistered.
type readStreams struct {
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	streams []*readStream
	closed  bool
}

func newReadStreams() *readStreams {
	ctx, cancel := context.WithCancel(context.Background())
	return &readStreams{ctx: ctx, cancel: cancel}
}

// take claims the idle stream whose next offset is start, if any.
func (streams *readStreams) take(start int64) *readStream {
	streams.mu.Lock()
	defer streams.mu.Unlock()
	for _, stream := range streams.streams {
		if !stream.busy && stream.next == start {
			stream.busy = true
			return stream
		}
	}
	return nil
}

// add keeps a new stream, claimed, closing the least recently used idle one
// beyond relayMaxStreams; false once the job has ended.
func (streams *readStreams) add(stream *readStream) bool {
	streams.mu.Lock()
	defer streams.mu.Unlock()
	if streams.closed {
		return false
	}
	stream.busy = true
	streams.streams = append(streams.streams, stream)
	streams.trimLocked()
	return true
}

// trimLocked closes the least recently used idle streams beyond
// relayMaxStreams. Busy ones are left to the release that frees them.
func (streams *readStreams) trimLocked() {
	for len(streams.streams) > relayMaxStreams {
		oldest := -1
		for index, candidate := range streams.streams {
			if !candidate.busy && (oldest < 0 || candidate.used.Before(streams.streams[oldest].used)) {
				oldest = index
			}
		}
		if oldest < 0 {
			return
		}
		streams.streams[oldest].close()
		streams.streams = append(streams.streams[:oldest], streams.streams[oldest+1:]...)
	}
}

// release returns a stream; one that broke off (body nil) is dropped, and
// the job is trimmed back to relayMaxStreams.
func (streams *readStreams) release(stream *readStream, now time.Time) {
	streams.mu.Lock()
	defer streams.mu.Unlock()
	stream.busy, stream.used = false, now
	if stream.body == nil || streams.closed {
		stream.close()
		for index, candidate := range streams.streams {
			if candidate == stream {
				streams.streams = append(streams.streams[:index], streams.streams[index+1:]...)
				break
			}
		}
	}
	streams.trimLocked()
}

// count is the job's open streams.
func (streams *readStreams) count() int {
	streams.mu.Lock()
	defer streams.mu.Unlock()
	return len(streams.streams)
}

// closeAll ends the job's streams, a read in flight included.
func (streams *readStreams) closeAll() {
	streams.cancel()
	streams.mu.Lock()
	defer streams.mu.Unlock()
	streams.closed = true
	for _, stream := range streams.streams {
		if !stream.busy {
			stream.close()
		}
	}
	streams.streams = nil
}

// RegisterWindowed is Register for a generation job: FFmpeg asks for bounded
// ranges, and the relay reads ahead only along sequential ones.
func (relay *Relay) RegisterWindowed(jobID, sourceID string) {
	relay.register(jobID, sourceID, true)
}

// parseBoundedRange parses "bytes=N-M".
func parseBoundedRange(header string) (start, end int64, ok bool) {
	spec, found := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	startText, endText, found := strings.Cut(spec, "-")
	if !found || startText == "" || endText == "" {
		return 0, 0, false
	}
	start, err1 := strconv.ParseInt(startText, 10, 64)
	end, err2 := strconv.ParseInt(endText, 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, false
	}
	return start, end, true
}

// serveWindowed answers a windowed job's GET of one bounded range. It
// returns false, answering nothing, for any other GET: an open-ended or
// multiple range, or one with If-Range, which a window shared between
// requests could not honour. The caller refuses those.
func (relay *Relay) serveWindowed(writer http.ResponseWriter, request *http.Request, sourceID string,
	usage *relayUsage) bool {
	start, end, ok := parseBoundedRange(request.Header.Get("Range"))
	if !ok || usage.streams == nil || request.Header.Get("If-Range") != "" {
		return false
	}
	// No range reads more than a window: a longer one is answered in part,
	// and FFmpeg asks for the rest. The source server refuses a larger one.
	end = min(end, start+relayMaxWindow-1)
	ctx, jobCtx := request.Context(), usage.streams.ctx
	const ifRange = ""
	stream := usage.streams.take(start)
	if stream == nil {
		// Not a continuation: fetch exactly what FFmpeg asked for.
		response, err := relay.fetchUpstream(jobCtx, http.MethodGet, sourceID, fmt.Sprintf("bytes=%d-%d", start, end), ifRange)
		if err != nil {
			writer.WriteHeader(http.StatusBadGateway)
			return true
		}
		if response.StatusCode != http.StatusPartialContent {
			// Past the end (416), a grant that ended (404), and the like:
			// the status and the source's size go back, without a body.
			_ = response.Body.Close()
			if value := response.Header.Get("Content-Range"); value != "" {
				writer.Header().Set("Content-Range", value)
			}
			writer.Header().Set("Content-Length", "0")
			writer.WriteHeader(response.StatusCode)
			return true
		}
		gotStart, gotEnd, total, parsed := parseContentRange(response.Header.Get("Content-Range"))
		if !parsed || gotStart != start || gotEnd > end {
			_ = response.Body.Close()
			writer.WriteHeader(http.StatusBadGateway)
			return true
		}
		stream = &readStream{body: response.Body, start: start, next: start, end: gotEnd, total: total,
			contentType: response.Header.Get("Content-Type")}
		if !usage.streams.add(stream) {
			stream.close()
			writer.WriteHeader(http.StatusNotFound)
			return true
		}
	}
	defer usage.streams.release(stream, relay.clock())
	end = min(end, stream.total-1)
	if start > end {
		writer.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", stream.total))
		writer.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return true
	}
	writer.Header().Set("Accept-Ranges", "bytes")
	if stream.contentType != "" {
		writer.Header().Set("Content-Type", stream.contentType)
	}
	writer.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	writer.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, stream.total))
	writer.WriteHeader(http.StatusPartialContent)

	buffer := make([]byte, 32<<10)
	resumes := 0
	var resumeDeadline time.Time
	for stream.next <= end {
		if stream.body == nil || stream.next > stream.end {
			// The window is spent and FFmpeg reads on: the next window covers
			// this range and, past the stream's first relayReadAheadAfter, a
			// share of what the stream has read.
			stream.close()
			size := end - stream.next + 1
			if read := stream.next - stream.start; read >= relayReadAheadAfter {
				size = max(size, min(read/relayReadAheadShare, relayMaxWindow))
			}
			windowEnd := min(stream.next+size-1, stream.total-1)
			body, err := relay.fetchWindow(jobCtx, sourceID, stream.next, windowEnd, stream.total, ifRange)
			if err != nil {
				if ctx.Err() != nil || jobCtx.Err() != nil {
					return true
				}
				if now := relay.clock(); resumeDeadline.IsZero() || now.After(resumeDeadline) {
					resumeDeadline, resumes = now.Add(relay.resumeWindow), 0
				}
				resumed, retried := relay.resumeUpstream(jobCtx, sourceID, stream.next, windowEnd, stream.total, true,
					ifRange, &resumes, resumeDeadline)
				if !resumed {
					panic(http.ErrAbortHandler)
				}
				body = retried
			}
			stream.body, stream.end = body, windowEnd
		}
		// A chunk ends with the range FFmpeg asked for or with the window,
		// whichever is first: the next window starts where this one ends.
		chunk := buffer[:min(int64(len(buffer)), end-stream.next+1, stream.end-stream.next+1)]
		n, readErr := io.ReadFull(stream.body, chunk)
		if n > 0 {
			usage.upstreamBytes.Add(int64(n))
			stream.next += int64(n)
			if _, err := writer.Write(chunk[:n]); err != nil {
				// FFmpeg left mid-range: it is seeking. The stream stays,
				// positioned after what was read, for a reader that continues.
				return true
			}
			usage.deliveredBytes.Add(int64(n))
		}
		if readErr != nil {
			if ctx.Err() != nil || jobCtx.Err() != nil {
				stream.close()
				return true
			}
			// The window broke off: fetch its rest, within the resume budget
			// of a burst of failures, as a pass-through read does.
			stream.close()
			if now := relay.clock(); resumeDeadline.IsZero() || now.After(resumeDeadline) {
				resumeDeadline, resumes = now.Add(relay.resumeWindow), 0
			}
			resumed, retried := relay.resumeUpstream(jobCtx, sourceID, stream.next, stream.end, stream.total, true,
				ifRange, &resumes, resumeDeadline)
			if !resumed {
				panic(http.ErrAbortHandler)
			}
			stream.body = retried
		}
	}
	return true
}

// fetchWindow fetches bytes from-to of a source of total bytes, and checks
// the answer is exactly that range.
func (relay *Relay) fetchWindow(ctx context.Context, sourceID string, from, to, total int64,
	ifRange string) (io.ReadCloser, error) {
	response, err := relay.fetchUpstream(ctx, http.MethodGet, sourceID, fmt.Sprintf("bytes=%d-%d", from, to), ifRange)
	if err != nil {
		return nil, err
	}
	gotStart, gotEnd, gotTotal, ok := parseContentRange(response.Header.Get("Content-Range"))
	if response.StatusCode != http.StatusPartialContent || !ok || gotStart != from || gotEnd != to || gotTotal != total {
		_ = response.Body.Close()
		return nil, errors.New("the source answered a window with another range")
	}
	return response.Body, nil
}
