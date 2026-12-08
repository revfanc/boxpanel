package httpapi

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/auth"
	"github.com/revfanc/boxpanel/internal/db"
	"github.com/revfanc/boxpanel/internal/singbox"
	"github.com/revfanc/boxpanel/internal/sysinfo"
)

type coreTestSystem struct{ fakeSystem }

func (s *coreTestSystem) Monitor(context.Context) sysinfo.Monitoring {
	return sysinfo.Monitoring{Core: &sysinfo.Singbox{Installed: true, Running: true, Version: "1.14.4"}}
}

func TestCoreUpgradePanelAndSignedAgent(t *testing.T) {
	ctx := t.Context()
	f, master, _ := newServerPanelTest(t)
	service, err := auth.New(f.conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.h = New(service, Options{DB: f.conn, Agents: master, Applier: f.apply, System: &coreTestSystem{},
		CoreRelease: func(context.Context) (string, error) { return "1.14.6", nil }})
	client, url, pin := panelNodeClient(t, f.h)
	edge, paths := joinTestNode(t, master, client, url, pin, "edge", "8.8.8.8")
	other, _ := joinTestNode(t, master, client, url, pin, "other", "8.8.4.4")
	edge.Manager, err = singbox.NewManager(edge.Writer, singbox.ApplyOptions{OS: "linux", Config: filepath.Join(paths.DataDir, "sing-box.json"), Runner: &resourceRunner{}, Firewall: &resourceFirewall{}})
	if err != nil {
		t.Fatal(err)
	}
	const local, remote = "servers/1/core-upgrade", "servers/2/core-upgrade"
	requireStatus(t, request(t, f.h, "POST", "https://example.test/api/v1/"+local, `{}`, nil, nil), http.StatusUnauthorized)
	f.call(t, "HEAD", local, "", 200)
	f.call(t, "GET", local, "", 200)
	if j, err := singbox.CurrentCoreUpgrade(ctx, f.conn, 1); err != nil || j != nil {
		t.Fatal("reading upgrade information queued a job", j, err)
	}
	f.call(t, "POST", local, `{"version":"1.15.0-rc.1"}`, 400)
	f.call(t, "POST", local, `{"version":"1.14.4"}`, 409)
	localJob := decodeResult[singbox.CoreUpgrade](t, f.call(t, "POST", local, `{}`, 202))
	if localJob.Target != "1.14.6" || localJob.State != "queued" {
		t.Fatal(localJob)
	}
	beat := panelHeartbeat()
	beat.Protocol = agent.CoreUpgradeProtocol - 1
	if _, err := client.SyncHeartbeat(ctx, edge.Master.ServerID, edge.Key, beat); err != nil {
		t.Fatal(err)
	}
	f.call(t, "POST", remote, `{}`, 409)
	beat.Protocol = agent.CoreUpgradeProtocol
	sync := func() {
		t.Helper()
		if err := edge.Sync(ctx, beat, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	getJob := func() singbox.CoreUpgrade {
		t.Helper()
		return decodeResult[singbox.CoreUpgrade](t, f.call(t, "POST", remote, `{"version":"v1.14.6"}`, 202))
	}
	job := getJob()
	if again := getJob(); job != again || job.ID == localJob.ID {
		t.Fatal("commands not scoped or deduplicated", job, again)
	}
	f.call(t, "POST", remote, `{"version":"1.14.9"}`, 409)
	foreign := job
	foreign.State, foreign.Error = "failed", "download"
	otherBeat := beat
	otherBeat.CoreUpgrade = &foreign
	if _, err := client.SyncHeartbeat(ctx, other.Master.ServerID, other.Key, otherBeat); err != nil {
		t.Fatal(err)
	}
	if j, err := singbox.CurrentCoreUpgrade(ctx, f.conn, edge.Master.ServerID); err != nil || j.State != "queued" {
		t.Fatal("foreign report applied", j, err)
	}
	sync()
	id, err := db.LocalServerID(ctx, edge.Reader)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := singbox.CurrentCoreUpgrade(ctx, edge.Reader, id)
	if err != nil || accepted == nil || *accepted != job {
		t.Fatal("node failed to persist command", accepted, err)
	}
	accepted.State, accepted.Error, accepted.Previous = "rolled_back", "start", "1.14.4"
	if err := singbox.RecordCoreReport(ctx, edge.Writer, id, *accepted); err != nil {
		t.Fatal(err)
	}
	sync()
	view := decodeResult[serverStatusView](t, f.call(t, "GET", "servers/2/status", "", 200))
	if !view.CanUpgradeCore || view.CoreUpgrade == nil || *view.CoreUpgrade != *accepted {
		t.Fatal("missing node outcome", view)
	}
	if replay, err := singbox.QueueCoreUpgrade(ctx, edge.Writer, id, job.Target, job.ID); err != nil || replay.State != "rolled_back" {
		t.Fatal("replayed terminal command", replay, err)
	}
}
