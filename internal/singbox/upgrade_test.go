package singbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/revfanc/boxpanel/internal/db"
)

func TestRecommendedByStableVersionAndFullSevenDays(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	boundary := now.Add(-7 * 24 * time.Hour)
	var requested []string
	i := Installer{Now: func() time.Time { return now }, Client: testClient(func(r *http.Request) (*http.Response, error) {
		var body string
		code := 200
		if strings.Contains(r.URL.Path, "matching-refs") {
			body = `[{"ref":"refs/tags/v1.9.1"},{"ref":"refs/tags/v2.0.0-rc.1"},{"ref":"refs/tags/v1.10.1"},{"ref":"refs/tags/v1.10.2"},{"ref":"refs/tags/v1.10.3"},{"ref":"refs/tags/v1.10.4"},{"ref":"refs/tags/v1.10.5"}]`
		} else {
			tag := filepath.Base(r.URL.Path)
			requested = append(requested, tag)
			rel := release{Tag: tag, Published: boundary}
			switch tag {
			case "v1.10.5":
				code = 404
			case "v1.10.4":
				rel.Draft = true
			case "v1.10.3":
				rel.Prerelease = true
			case "v1.10.2":
				rel.Published = boundary.Add(time.Second)
			}
			data, _ := json.Marshal(rel)
			body = string(data)
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	got, err := i.Recommended(t.Context())
	if err != nil || got != "1.10.1" || !slices.Equal(requested, []string{"v1.10.5", "v1.10.4", "v1.10.3", "v1.10.2", "v1.10.1"}) {
		t.Fatalf("recommended=%s requests=%v err=%v", got, requested, err)
	}
}

func coreFixture(t *testing.T) (*applyFixture, CoreUpgrade, int64) {
	t.Helper()
	f := newApplyFixture(t)
	ctx := t.Context()
	for path, data := range map[string]string{f.m.binary: "1.14.4", f.path: "existing configuration with credentials"} {
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := db.LocalServerID(ctx, f.conn)
	if err != nil {
		t.Fatal(err)
	}
	job, err := QueueCoreUpgrade(ctx, f.conn, owner, "1.14.6", "")
	if err != nil {
		t.Fatal(err)
	}
	f.m.runner = testRunner(func(ctx context.Context, binary string, args ...string) ([]byte, error) {
		switch args[0] {
		case "version":
			b, err := os.ReadFile(binary)
			return append([]byte("sing-box version "), b...), err
		case "check":
			if binary != filepath.Join(f.m.coreStage(job.ID), "candidate") || !slices.Equal(args, []string{"check", "-c", f.path}) {
				t.Fatalf("wrong config check %s %v", binary, args)
			}
			if string(readFile(t, f.m.binary)) != "1.14.4" {
				t.Fatal("live kernel changed before check")
			}
		}
		return f.r.Run(ctx, binary, args...)
	})
	return f, *job, owner
}

func TestCoreUpgradeHostOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name, state, reason, version string
		restarts                     int
	}{
		{"compatible", "succeeded", "", "1.14.6", 1},
		{"incompatible", "failed", "check", "1.14.4", 0},
		{"bad download", "failed", "download", "1.14.4", 0},
		{"start failed", "rolled_back", "start", "1.14.4", 2},
		{"early exit", "rolled_back", "start", "1.14.4", 2},
		{"recovery failed", "recovery_failed", "start", "1.14.4", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, job, owner := coreFixture(t)
			f.r.checkFail = tt.name == "incompatible"
			if tt.name == "early exit" {
				// The first is-active succeeds. The new service dies before the
				// end of the observation window, after systemctl restart returned.
				checks := 0
				f.r.hook = func(_ context.Context, command string, args []string) {
					if command == "systemctl" && args[0] == "is-active" && f.r.restarts == 1 {
						checks++
						f.r.unhealthy = checks > 1
					}
				}
			}
			if tt.name == "start failed" {
				f.r.restartFails = 1
			} else if tt.name == "recovery failed" {
				f.r.restartFails = 2
			}
			install := func(ctx context.Context, dst, version string) error {
				if tt.name == "bad download" {
					return errors.New("simulated verification error")
				}
				return os.WriteFile(dst, []byte(version), 0700)
			}
			ctx := t.Context()
			err := f.m.runCoreUpgrade(ctx, nil, install)
			if (err != nil) != (tt.state == "recovery_failed") {
				t.Fatal(err)
			}
			got, err := CurrentCoreUpgrade(ctx, f.conn, owner)
			if err != nil || got.ID != job.ID || got.State != tt.state || got.Error != tt.reason || f.r.restarts != tt.restarts {
				t.Fatalf("result=%+v restarts=%d err=%v", got, f.r.restarts, err)
			}
			if string(readFile(t, f.m.binary)) != tt.version || string(readFile(t, f.path)) != "existing configuration with credentials" || len(f.fw.calls) != 0 {
				t.Fatal("unexpected live kernel, config or firewall")
			}
			if tt.state == "succeeded" || tt.state == "rolled_back" {
				got, err := db.GetSetting(ctx, f.conn, db.SingboxVersion)
				if got != tt.version || err != nil {
					t.Fatalf("recorded version: %q %v", got, err)
				}
			}
			if tt.state == "recovery_failed" {
				if string(readFile(t, filepath.Join(f.m.coreStage(job.ID), "previous"))) != "1.14.4" {
					t.Fatal("lost previous kernel")
				}
				if err := f.m.withCoreLock(ctx, func() error { return f.m.recoverCoreUpgrade(ctx) }); err != nil {
					t.Fatal(err)
				}
				recovered, err := CurrentCoreUpgrade(ctx, f.conn, owner)
				if err != nil || recovered.State != "rolled_back" {
					t.Fatal(recovered, err)
				}
			}
			assertMissing(t, f.m.coreStage(job.ID))
		})
	}
}

func TestInterruptedCoreSwitchRestoresSavedBinary(t *testing.T) {
	f, job, owner := coreFixture(t)
	ctx := t.Context()
	stage := f.m.coreStage(job.ID)
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.m.binary, filepath.Join(stage, "previous")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.m.binary, []byte(job.Target), 0700); err != nil {
		t.Fatal(err)
	}
	job.Previous, job.State = "1.14.4", "switching"
	if err := saveCoreJob(ctx, f.conn, owner, job); err != nil {
		t.Fatal(err)
	}
	if err := f.m.runCoreUpgrade(ctx, nil, func(context.Context, string, string) error { t.Fatal("redownload during recovery"); return nil }); err != nil {
		t.Fatal(err)
	}
	got, err := CurrentCoreUpgrade(ctx, f.conn, owner)
	if err != nil || got.State != "rolled_back" || got.Error != "interrupted" || string(readFile(t, f.m.binary)) != job.Previous || f.r.restarts != 1 {
		t.Fatal(got, err)
	}
	assertMissing(t, stage)
}
