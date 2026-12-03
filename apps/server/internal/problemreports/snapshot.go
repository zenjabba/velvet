package problemreports

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Velvet-Project/velvet-server/internal/remotedevice"
)

// The server snapshot is typed as it is built: every string Core
// writes there is an enum value or in a format, and no redaction rule, the
// server's own names included, would change it. A value that is neither is
// left out (or, where the snapshot schema requires the field, "" or
// "unknown"); nothing is ever rewritten.

// HealthStates are what a component health probe answers.
var HealthStates = []string{"disabled", "not_configured", "ready", "unavailable"}

// HealthComponents are the components the snapshot reports.
var HealthComponents = []string{"accelerators", "catalog", "database", "media_runtime", "scanner"}

// Executors are what serves a playback session: a hardware backend, software,
// or nothing yet.
var Executors = []string{"amf", "none", "nvidia", "qsv", "software", "v4l2m2m", "vaapi", "videotoolbox"}

// SessionStatuses are a playback session's states.
var SessionStatuses = []string{"cancelled", "completed", "expired", "failed", "pending", "ready", "revoked", "running"}

// ProcessingModes are the job queue's processing policies.
var ProcessingModes = []string{"high", "low", "standard"}

// JobStatuses are the job states the snapshot counts.
var JobStatuses = []string{"cancelling", "queued", "running"}

var commitValue = regexp.MustCompile(`^[0-9a-f]{40}$`)

func inSet(values []string, value string) bool {
	for _, allowed := range values {
		if value == allowed {
			return true
		}
	}
	return false
}

func enumOr(values []string, value, fallback string) string {
	if inSet(values, value) {
		return value
	}
	return fallback
}

// TypedServerSection is the build and component health as the snapshot holds
// them: a numeric version (or "dev"), the build's own commit (40 hex digits)
// or none, and each known component's health as a state.
func TypedServerSection(version, commit string, health map[string]string, paused int, names *ServerNames) *ServerSection {
	section := &ServerSection{Version: SanitizeAppVersion(version, names), Health: map[string]string{},
		PausedHardwareDevices: max(0, paused)}
	if commitValue.MatchString(commit) {
		section.Commit = commit
	}
	for _, component := range HealthComponents {
		if state, ok := health[component]; ok {
			section.Health[component] = enumOr(HealthStates, state, "unknown")
		}
	}
	return section
}

// TypedJobs holds the job queue section to its types: job types and failure
// codes are codes, statuses and the mode are known, and resource names are
// codes; anything else is left out ("other" for a failure code).
func TypedJobs(jobs JobsSection, names *ServerNames) *JobsSection {
	typed := &JobsSection{Paused: jobs.Paused, Mode: enumOr(ProcessingModes, jobs.Mode, "unknown"),
		Counts: []JobCount{}, FailedLastHour: []JobFailure{}, OldestQueuedSecond: max(0, jobs.OldestQueuedSecond)}
	for _, count := range jobs.Counts {
		if jobType := TypedString("code", count.Type, names); jobType != "" && inSet(JobStatuses, count.Status) {
			typed.Counts = append(typed.Counts, JobCount{Type: jobType, Status: count.Status, Count: max(0, count.Count)})
		}
	}
	for _, failure := range jobs.FailedLastHour {
		jobType := TypedString("code", failure.Type, names)
		if jobType == "" {
			continue
		}
		// A failure code Core's own packages write, else "other" (an extension's
		// own code, or one carrying anything else).
		code := listedOr("jobFailureCodes", failure.Code, "other")
		if code == "" {
			code = "other"
		}
		typed.FailedLastHour = append(typed.FailedLastHour, JobFailure{Type: jobType, Code: code, Count: max(0, failure.Count)})
	}
	for resource, value := range jobs.ResourcePressure {
		if name := TypedString("code", resource, names); name != "" {
			if typed.ResourcePressure == nil {
				typed.ResourcePressure = map[string]int64{}
			}
			typed.ResourcePressure[name] = value
		}
	}
	return typed
}

// TypedServerErrors holds the snapshot's server errors to the rules a
// client's errors part follows: the route is one of the server's own patterns
// (else ""), the code is an API error code Core answers (else "other"), and
// the request id, Core's own diagnostic id for the request, is kept only in
// its format (else "").
func TypedServerErrors(entries []ServerError, names *ServerNames, routes *RouteSet) []ServerError {
	typed := make([]ServerError, 0, len(entries))
	for _, entry := range entries {
		entry.RequestID = TypedString("requestId", entry.RequestID, names)
		entry.Code = listedOr("apiErrorCodes", entry.Code, "other")
		if route, ok := routes.Canonical(entry.Route); ok {
			entry.Route = route
		} else {
			entry.Route = ""
		}
		typed = append(typed, entry)
	}
	return typed
}

// TypedSession holds one session section to its types. The executor device
// becomes the backend and the device's index ("vaapi#0"), never a path or a
// model name.
func TypedSession(session SessionSection, names *ServerNames) SessionSection {
	session.SessionID = TypedString("uuid", session.SessionID, names)
	session.Status = enumOr(SessionStatuses, session.Status, "")
	session.Intent = enumOr(Intents, session.Intent, "")
	session.Executor = enumOr(Executors, session.Executor, "")
	session.ExecutorDevice = DeviceLabel(session.Executor, session.ExecutorDevice)
	session.FailureCode = listedOr("sessionFailureCodes", session.FailureCode, "other")
	session.Width = clamp(session.Width, 0, 16384)
	session.Height = clamp(session.Height, 0, 16384)
	session.Bitrate = clamp(session.Bitrate, 0, 1e10)
	return session
}

func clamp(value, minimum, maximum int64) int64 { return min(max(value, minimum), maximum) }

var trailingNumber = regexp.MustCompile(`([0-9]{1,6})$`)

// DeviceLabel names a hardware device by its backend and index: a render node
// counts from renderD128 (renderD129 is #1), any other device by the number
// it ends in (/dev/dri/card1, CUDA 0). Software, no executor, or a device
// with no index has no label beyond the backend, or none.
func DeviceLabel(executor, selector string) string {
	if executor == "" || executor == "software" || executor == "none" || !inSet(Executors, executor) {
		return ""
	}
	if _, local, ok := remotedevice.Split(selector); ok {
		selector = local
	}
	match := trailingNumber.FindString(selector)
	if match == "" {
		return executor
	}
	index, _ := strconv.Atoi(match)
	if strings.Contains(selector, "renderD") {
		index -= 128
	}
	if index < 0 || index > 63 {
		return executor
	}
	return fmt.Sprintf("%s#%d", executor, index)
}
