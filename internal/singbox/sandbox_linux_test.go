package singbox

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/revfanc/boxpanel/internal/filelock"
)

// The CI runner executes this explicitly as root. No live firewall rules or
// installed service definitions are changed.
func TestPanelSystemdSandbox(t *testing.T) {
	if data := os.Getenv("BOXPANEL_SANDBOX_CHILD"); data != "" {
		for _, acquire := range []func(context.Context, string) (func(), error){filelock.AcquireShared, filelock.Acquire} {
			unlock, err := acquire(t.Context(), data+".migration.lock")
			if err != nil {
				t.Fatal(err)
			}
			unlock()
		}
		for _, writable := range []string{data, "/etc/ufw"} {
			stage, err := os.MkdirTemp(writable, ".boxpanel-restore-")
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(stage); err != nil {
				t.Fatal(err)
			}
		}
		if dir, err := os.MkdirTemp(filepath.Dir(data), "unexpected-write-"); !errors.Is(err, syscall.EROFS) {
			if err == nil {
				os.Remove(dir)
			}
			t.Fatalf("expected read-only parent, got %v", err)
		}
		return
	}
	if os.Getenv("BOXPANEL_SANDBOX_TEST") != "1" {
		t.Skip("requires a Linux systemd test host")
	}
	parent, err := os.MkdirTemp("/etc", "boxpanel-sandbox-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(parent)
	data := filepath.Join(parent, "data")
	if err = os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(data+".migration.lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir("/etc/ufw", 0755); err == nil {
		defer os.Remove("/etc/ufw")
	} else if !os.IsExist(err) {
		t.Fatal(err)
	}

	// PrivateTmp and ProtectHome hide CI's checkout and its test executable.
	run, err := os.MkdirTemp("/run", "boxpanel-sandbox-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(run)
	binary := filepath.Join(run, "check")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(binary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	closeErr := dst.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	units, err := GenerateUnits(UnitPaths{DataDir: data, Database: filepath.Join(data, "boxpanel.db"), Config: filepath.Join(data, "sing-box.json"), CertFile: filepath.Join(data, "certs/panel.crt"), KeyFile: filepath.Join(data, "certs/panel.key"), PanelBinary: "/usr/local/bin/boxpanel", Binary: DefaultBinary})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--wait", "--pipe", "--collect", "--quiet", "--setenv=BOXPANEL_SANDBOX_CHILD=" + data}
	settings := false
	for line := range strings.SplitSeq(string(units[PanelUnit]), "\n") {
		if line == "NoNewPrivileges=yes" {
			settings = true
		}
		if line == "" {
			settings = false
		}
		if settings {
			args = append(args, "--property="+line)
		}
	}
	args = append(args, "--", binary, "-test.run=^TestPanelSystemdSandbox$", "-test.v")
	if out, err := exec.CommandContext(t.Context(), "systemd-run", args...).CombinedOutput(); err != nil {
		t.Fatalf("sandbox: %v\n%s", err, out)
	}
}
