package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IUCLabs/g10kng/internal/config"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd("1.2.3")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r10k.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVersion(t *testing.T) {
	out, err := run(t, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "1.2.3") {
		t.Errorf("version output = %q", out)
	}
}

func TestConfigFlagDefault(t *testing.T) {
	f := NewRootCmd("dev").PersistentFlags().Lookup("config")
	if f == nil || f.DefValue != config.DefaultPath {
		t.Fatalf("--config default = %v, want %s", f, config.DefaultPath)
	}
}

func TestStubsLoadConfigThenFail(t *testing.T) {
	good := writeConfig(t, "sources:\n  p:\n    remote: https://git.example.com/p.git\n")
	bad := writeConfig(t, "cachedir: /x\n")
	for _, sub := range []string{"deploy", "status", "gc"} {
		t.Run(sub, func(t *testing.T) {
			_, err := run(t, sub, "--config", good)
			if !errors.Is(err, ErrNotImplemented) {
				t.Errorf("valid config: err = %v, want ErrNotImplemented", err)
			}
			_, err = run(t, sub, "--config", bad)
			if err == nil || errors.Is(err, ErrNotImplemented) || !strings.Contains(err.Error(), "source") {
				t.Errorf("invalid config: err = %v, want config error", err)
			}
		})
	}
}

func TestArgs(t *testing.T) {
	good := writeConfig(t, "sources:\n  p:\n    remote: r\n")
	if _, err := run(t, "deploy", "production", "benvin_x", "--config", good); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("deploy with envs: err = %v", err)
	}
	if _, err := run(t, "status", "extra", "--config", good); err == nil || errors.Is(err, ErrNotImplemented) {
		t.Errorf("status with args: err = %v, want arg error", err)
	}
}
