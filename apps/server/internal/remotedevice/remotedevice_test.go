package remotedevice

import (
	"strings"
	"testing"
)

func TestValidWorkerName(t *testing.T) {
	valid := []string{
		"a",
		"0",
		"gpu1",
		"gpu-host-01",
		"a" + strings.Repeat("b", 31),
	}
	for _, name := range valid {
		if !ValidWorkerName(name) {
			t.Errorf("ValidWorkerName(%q) = false, want true", name)
		}
	}
	invalid := []string{
		"",
		"-gpu1",
		"GPU1",
		"gpu_1",
		"gpu.1",
		"gpu 1",
		"gpu:1",
		"a" + strings.Repeat("b", 32),
	}
	for _, name := range invalid {
		if ValidWorkerName(name) {
			t.Errorf("ValidWorkerName(%q) = true, want false", name)
		}
	}
}

func TestSelectorRoundTrip(t *testing.T) {
	for _, item := range []struct {
		worker, local string
	}{
		{"gpu1", "/dev/dri/renderD128"},
		{"gpu-2", "0"},
		{"mac1", ""},
		{"win-node", "pci:0000:01:00.0"},
	} {
		selector := Selector(item.worker, item.local)
		worker, local, ok := Split(selector)
		if !ok || worker != item.worker || local != item.local {
			t.Errorf("Split(%q) = (%q, %q, %v), want (%q, %q, true)",
				selector, worker, local, ok, item.worker, item.local)
		}
	}
}

func TestSplitRejectsMalformedSelectors(t *testing.T) {
	for _, selector := range []string{
		"",
		"/dev/dri/renderD128",
		"0",
		"remote:",
		"remote:gpu1",
		"remote::/dev/dri/renderD128",
		"remote:-gpu1:/dev/dri/renderD128",
		"remote:GPU1:/dev/dri/renderD128",
		"remote:gpu_1:/dev/dri/renderD128",
		"remote:" + strings.Repeat("a", 33) + ":/dev/dri/renderD128",
		"local:gpu1:/dev/dri/renderD128",
		"remote:gpu1:/dev/dri/renderD128\n",
		"remote:gpu1:/dev/dri/renderD128\x00",
	} {
		if worker, local, ok := Split(selector); ok {
			t.Errorf("Split(%q) = (%q, %q, true), want false", selector, worker, local)
		}
	}
}
