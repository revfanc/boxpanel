package httpapi

import (
	"net/http"

	"github.com/revfanc/boxpanel/internal/agent"
	"github.com/revfanc/boxpanel/internal/singbox"
)

func (a *api) canUpgradeCore(s serverRecord, status serverStatusView) bool {
	return a.opts.CoreRelease != nil && status.Core != nil && status.Core.Installed && (s.IsLocal || s.Protocol >= agent.CoreUpgradeProtocol)
}

func (a *api) serverCoreUpgrade(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	server, err := a.loadServer(r)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	status, err := a.readServerStatus(ctx, server)
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if !a.canUpgradeCore(server, status) {
		writeError(w, 409, "core_upgrade_unavailable", "此服务器目前无法升级内核", "请确认已安装 sing-box，并将主控和节点的 boxpanel 升级后等待一次心跳。")
		return
	}
	var input struct {
		Version string `json:"version"`
	}
	if r.Method == http.MethodPost && !decodeResource(w, r, &input) {
		return
	}
	if input.Version == "" {
		input.Version, err = a.opts.CoreRelease(ctx)
		if err != nil {
			writeError(w, 502, "core_release_unavailable", "无法获取符合条件的官方版本", "请检查主控到 GitHub 的连接及 API 限额后重试。")
			return
		}
	}
	target, err := singbox.NormalizeVersion(input.Version)
	if err != nil {
		a.resourceError(w, invalid("version", "请输入稳定版的完整版本号，例如 1.14.4。"))
		return
	}
	newer := singbox.NewerStable(target, status.Core.Version)
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, map[string]any{"version": target, "newer": newer})
		return
	}
	if !newer {
		writeError(w, 409, "core_not_newer", "所选版本未高于当前内核版本", "请刷新服务器状态，选择更高的稳定版。")
		return
	}
	conn, err := a.writeDB()
	if err != nil {
		a.resourceError(w, err)
		return
	}
	job, err := singbox.QueueCoreUpgrade(ctx, conn, server.ID, target, "")
	if err != nil {
		a.resourceError(w, err)
		return
	}
	if job.Target != target || job.State == "recovery_failed" {
		writeError(w, 409, "core_upgrade_busy", "该服务器已有升级任务", "请刷新内核状态，等待当前任务完成或按提示修复回滚。")
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}
