package remotetranscodeconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testWorkerKeyA = "0123456789abcdef0123456789abcdef0123456789abcdef"
	testWorkerKeyB = "fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestServerConfigRejectsSharedKeys(t *testing.T) {
	cfg := ServerConfig{Workers: []WorkerEndpoint{
		{Name: "gpu1", URL: "http://192.0.2.20:8090", Key: []byte(testWorkerKeyA)},
		{Name: "gpu2", URL: "http://192.0.2.21:8090", Key: []byte(testWorkerKeyA)},
	}}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "share a key") {
		t.Fatalf("shared key error = %v", err)
	}
	if strings.Contains(err.Error(), testWorkerKeyA) {
		t.Fatal("shared key error includes the key")
	}
	cfg.Workers[1].Key = []byte(testWorkerKeyB)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("distinct keys rejected: %v", err)
	}
}

func clearServerRemoteEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"VELVET_REMOTE_TRANSCODE_WORKERS",
		"VELVET_REMOTE_TRANSCODE_KEYS",
		"VELVET_REMOTE_TRANSCODE_KEYS_FILE",
		"VELVET_REMOTE_TRANSCODE_SOURCE_ADDR",
		"VELVET_REMOTE_TRANSCODE_SOURCE_TLS_CERT_FILE",
		"VELVET_REMOTE_TRANSCODE_SOURCE_TLS_KEY_FILE",
		"VELVET_REMOTE_TRANSCODE_CA_FILE",
		"VELVET_REMOTE_TRANSCODE_SOFTWARE",
	} {
		t.Setenv(name, "")
	}
}

func clearWorkerEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"VELVET_TRANSCODE_WORKER_NAME",
		"VELVET_TRANSCODE_WORKER_KEY",
		"VELVET_TRANSCODE_WORKER_KEY_FILE",
		"VELVET_TRANSCODE_WORKER_ADDR",
		"VELVET_TRANSCODE_WORKER_SERVER_URL",
		"VELVET_TRANSCODE_WORKER_SCRATCH_DIR",
		"VELVET_TRANSCODE_WORKER_MAX_JOBS",
		"VELVET_TRANSCODE_WORKER_TLS_CERT_FILE",
		"VELVET_TRANSCODE_WORKER_TLS_KEY_FILE",
		"VELVET_TRANSCODE_WORKER_CA_FILE",
		"VELVET_HARDWARE_DEVICES",
		"VELVET_PLAYBACK_SOFTWARE_THREADS",
		"VELVET_LOG_LEVEL",
	} {
		t.Setenv(name, "")
	}
}

func TestLoadServerConfig(t *testing.T) {
	t.Run("disabled when empty", func(t *testing.T) {
		clearServerRemoteEnv(t)
		cfg, err := LoadServerConfigFromEnv()
		if err != nil {
			t.Fatalf("empty config failed: %v", err)
		}
		if cfg.Enabled() || cfg.SourceAddr != DefaultSourceAddr {
			t.Fatalf("unexpected disabled config: %+v", cfg)
		}
	})

	t.Run("valid with env keys including base64 padding", func(t *testing.T) {
		clearServerRemoteEnv(t)
		key1 := testWorkerKeyA + "=="
		key2 := testWorkerKeyB + "="
		t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090/,gpu2=https://gpu-host.example:8090")
		t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+key1+",gpu2="+key2)
		t.Setenv("VELVET_REMOTE_TRANSCODE_SOFTWARE", "true")
		cfg, err := LoadServerConfigFromEnv()
		if err != nil {
			t.Fatalf("valid config failed: %v", err)
		}
		if !cfg.Enabled() || !cfg.Software || len(cfg.Workers) != 2 {
			t.Fatalf("unexpected config: %+v", cfg)
		}
		if cfg.Workers[0].URL != "http://192.0.2.20:8090" || string(cfg.Workers[0].Key) != key1 {
			t.Fatalf("worker 0 mismatch: url=%q", cfg.Workers[0].URL)
		}
		if cfg.Workers[1].URL != "https://gpu-host.example:8090" || string(cfg.Workers[1].Key) != key2 {
			t.Fatalf("worker 1 mismatch: url=%q", cfg.Workers[1].URL)
		}
	})

	t.Run("valid with keys file comments and blanks", func(t *testing.T) {
		clearServerRemoteEnv(t)
		keysPath := filepath.Join(t.TempDir(), "worker.keys")
		body := "# worker keys\n\ngpu1=" + testWorkerKeyA + "=\n"
		if err := os.WriteFile(keysPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090")
		t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS_FILE", keysPath)
		cfg, err := LoadServerConfigFromEnv()
		if err != nil {
			t.Fatalf("valid keys file failed: %v", err)
		}
		if len(cfg.Workers) != 1 || string(cfg.Workers[0].Key) != testWorkerKeyA+"=" {
			t.Fatalf("unexpected worker config: %+v", cfg)
		}
	})

	for name, setup := range map[string]func(t *testing.T){
		"worker without key": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090,gpu2=http://192.0.2.21:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
		},
		"unknown worker key": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA+",gpu2="+testWorkerKeyB)
		},
		"short key": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1=too-short-secret")
		},
		"both env and file": func(t *testing.T) {
			keysPath := filepath.Join(t.TempDir(), "keys")
			_ = os.WriteFile(keysPath, []byte("gpu1="+testWorkerKeyA+"\n"), 0o600)
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS_FILE", keysPath)
		},
		"bad URL with path": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090/extra")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
		},
		"bad URL with userinfo": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://u:p@192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
		},
		"bad URL scheme": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=ftp://192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
		},
		"duplicate names": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090,gpu1=http://192.0.2.21:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
		},
		"bad worker name": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "GPU_1=http://192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "GPU_1="+testWorkerKeyA)
		},
		"half TLS pair": func(t *testing.T) {
			t.Setenv("VELVET_REMOTE_TRANSCODE_WORKERS", "gpu1=http://192.0.2.20:8090")
			t.Setenv("VELVET_REMOTE_TRANSCODE_KEYS", "gpu1="+testWorkerKeyA)
			t.Setenv("VELVET_REMOTE_TRANSCODE_SOURCE_TLS_CERT_FILE", "/tmp/cert.pem")
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearServerRemoteEnv(t)
			setup(t)
			_, err := LoadServerConfigFromEnv()
			if err == nil {
				t.Fatalf("%s: expected error", name)
			}
			if strings.Contains(err.Error(), "too-short-secret") || strings.Contains(err.Error(), testWorkerKeyA) {
				t.Fatalf("%s: error leaked secret value: %v", name, err)
			}
		})
	}
}

func TestLoadWorkerConfig(t *testing.T) {
	t.Run("valid with key file", func(t *testing.T) {
		clearWorkerEnv(t)
		keyPath := filepath.Join(t.TempDir(), "worker.key")
		if err := os.WriteFile(keyPath, []byte(testWorkerKeyA+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		scratch := filepath.Join(t.TempDir(), "scratch")
		t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
		t.Setenv("VELVET_TRANSCODE_WORKER_KEY_FILE", keyPath)
		t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091/")
		t.Setenv("VELVET_TRANSCODE_WORKER_SCRATCH_DIR", scratch)
		t.Setenv("VELVET_TRANSCODE_WORKER_MAX_JOBS", "8")
		t.Setenv("VELVET_PLAYBACK_SOFTWARE_THREADS", "6")
		cfg, err := LoadWorkerConfigFromEnv()
		if err != nil {
			t.Fatalf("valid worker config failed: %v", err)
		}
		if cfg.Name != "gpu1" || cfg.ServerURL != "http://192.0.2.10:8091" || cfg.MaxJobs != 8 || cfg.SoftwareThreads != 6 || cfg.Addr != DefaultWorkerAddr {
			t.Fatalf("unexpected worker config: %+v", cfg)
		}
	})

	for name, setup := range map[string]func(t *testing.T){
		"missing name": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
		},
		"bad name": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "-bad")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
		},
		"short key": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", "short-worker-secret")
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
		},
		"both key and file": func(t *testing.T) {
			keyPath := filepath.Join(t.TempDir(), "worker.key")
			_ = os.WriteFile(keyPath, []byte(testWorkerKeyA), 0o600)
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY_FILE", keyPath)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
		},
		"bad server URL": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091/path")
		},
		"root scratch dir": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
			t.Setenv("VELVET_TRANSCODE_WORKER_SCRATCH_DIR", "/")
		},
		"max jobs out of range": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
			t.Setenv("VELVET_TRANSCODE_WORKER_MAX_JOBS", "65")
		},
		"half TLS pair": func(t *testing.T) {
			t.Setenv("VELVET_TRANSCODE_WORKER_NAME", "gpu1")
			t.Setenv("VELVET_TRANSCODE_WORKER_KEY", testWorkerKeyA)
			t.Setenv("VELVET_TRANSCODE_WORKER_SERVER_URL", "http://192.0.2.10:8091")
			t.Setenv("VELVET_TRANSCODE_WORKER_TLS_CERT_FILE", "/tmp/cert.pem")
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearWorkerEnv(t)
			setup(t)
			_, err := LoadWorkerConfigFromEnv()
			if err == nil {
				t.Fatalf("%s: expected error", name)
			}
			if strings.Contains(err.Error(), "short-worker-secret") || strings.Contains(err.Error(), testWorkerKeyA) {
				t.Fatalf("%s: error leaked secret value: %v", name, err)
			}
		})
	}
}
