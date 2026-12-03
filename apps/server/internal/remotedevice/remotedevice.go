// Package remotedevice formats and parses runtime device selectors for remote
// transcode workers.
package remotedevice

import "strings"

const prefix = "remote:"

// ValidWorkerName reports whether name matches ^[a-z0-9][a-z0-9-]{0,31}$.
func ValidWorkerName(name string) bool {
	if len(name) < 1 || len(name) > 32 {
		return false
	}
	for index := 0; index < len(name); index++ {
		ch := name[index]
		if ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' {
			continue
		}
		if ch == '-' && index > 0 {
			continue
		}
		return false
	}
	return true
}

// Selector returns the remote runtime selector for a worker-local device
// selector, for example "remote:gpu1:/dev/dri/renderD128".
func Selector(worker, local string) string {
	return prefix + worker + ":" + local
}

// Split parses a remote runtime selector into its worker name and worker-local
// selector. ok is true only for a well-formed remote selector with a valid
// worker name.
func Split(selector string) (worker, local string, ok bool) {
	rest, found := strings.CutPrefix(selector, prefix)
	if !found {
		return "", "", false
	}
	worker, local, found = strings.Cut(rest, ":")
	if !found || !ValidWorkerName(worker) || strings.ContainsAny(local, "\x00\r\n") {
		return "", "", false
	}
	return worker, local, true
}
