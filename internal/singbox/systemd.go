package singbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/revfanc/boxpanel/internal/host"
)

const PanelUnit = "boxpanel.service"
const SingboxUnit = "boxpanel-singbox.service"
const DefaultBinary = "/usr/local/share/boxpanel/sing-box"
const DefaultUnitDir = "/etc/systemd/system"

type ServiceState struct {
	Running bool
	Uptime  int64
}

// Controller only accepts the two managed unit names, never shell commands.
type Controller interface {
	Reload(context.Context) error
	Enable(context.Context, string) error
	Start(context.Context, string) error
	Stop(context.Context, string) error
	Restart(context.Context, string) error
	State(context.Context, string) (ServiceState, error)
}

// errNoMonotonic selects the /proc/uptime fallback (tests and non-Linux).
var errNoMonotonic = errors.New("monotonic clock unavailable")

type SystemdOptions struct {
	OS     string
	Dev    bool
	Runner host.Runner
	Files  host.Files
	// Monotonic overrides the CLOCK_MONOTONIC source (tests). Returning
	// errNoMonotonic selects the /proc/uptime fallback.
	Monotonic func() (float64, error)
}

type systemd struct {
	runner host.Runner
	files  host.Files
	mock   bool
	// monotonic returns CLOCK_MONOTONIC seconds, the clock systemd uses for
	// *TimestampMonotonic. /proc/uptime is virtualised by LXCFS inside LXC/LXD
	// containers (common on cheap VPS), which made service uptime negative.
	monotonic func() (float64, error)
}

func NewSystemd(opts SystemdOptions) Controller {
	if opts.OS == "" {
		opts.OS = runtime.GOOS
	}
	if opts.Runner == nil {
		opts.Runner = host.Native{}
	}
	monotonic := opts.Monotonic
	if monotonic == nil {
		monotonic = monotonicSeconds
	}
	if opts.Files == nil {
		opts.Files = host.Native{}
	}
	return &systemd{runner: opts.Runner, files: opts.Files, mock: opts.Dev || opts.OS != "linux", monotonic: monotonic}
}

func managedUnit(unit string) error {
	if unit != PanelUnit && unit != SingboxUnit {
		return fmt.Errorf("refusing unmanaged systemd unit")
	}
	return nil
}

func (s *systemd) Reload(ctx context.Context) error {
	if s.mock {
		return nil
	}
	if _, err := s.runner.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd units: %w", err)
	}
	return nil
}

func (s *systemd) command(ctx context.Context, command, unit string) error {
	if err := managedUnit(unit); err != nil {
		return err
	}
	if s.mock {
		return nil
	}
	if _, err := s.runner.Run(ctx, "systemctl", command, "--", unit); err != nil {
		return fmt.Errorf("systemctl %s %s: %w", command, unit, err)
	}
	return nil
}
func (s *systemd) Enable(ctx context.Context, unit string) error {
	return s.command(ctx, "enable", unit)
}
func (s *systemd) Start(ctx context.Context, unit string) error { return s.command(ctx, "start", unit) }
func (s *systemd) Stop(ctx context.Context, unit string) error  { return s.command(ctx, "stop", unit) }
func (s *systemd) Restart(ctx context.Context, unit string) error {
	return s.command(ctx, "restart", unit)
}

func (s *systemd) State(ctx context.Context, unit string) (ServiceState, error) {
	var state ServiceState
	if err := managedUnit(unit); err != nil {
		return state, err
	}
	if s.mock {
		return state, nil
	}
	output, err := s.runner.Run(ctx, "systemctl", "show", "--property=LoadState,ActiveState,ActiveEnterTimestampMonotonic", "--", unit)
	if err != nil {
		return state, fmt.Errorf("inspect systemd service: %w", err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return state, fmt.Errorf("invalid systemctl show output")
		}
		if _, exists := values[key]; exists {
			return state, fmt.Errorf("duplicate systemctl property")
		}
		values[key] = value
	}
	if values["LoadState"] == "not-found" {
		return state, nil
	}
	if values["LoadState"] != "loaded" && values["LoadState"] != "masked" {
		return state, fmt.Errorf("systemd unit is not loaded; inspect the unit and run daemon-reload")
	}
	switch values["ActiveState"] {
	case "inactive", "failed", "activating", "deactivating":
		return state, nil
	case "active", "reloading":
		state.Running = true
	default:
		return state, fmt.Errorf("unknown systemd active state")
	}
	started, err := strconv.ParseUint(values["ActiveEnterTimestampMonotonic"], 10, 64)
	if err != nil || started == 0 {
		return ServiceState{}, fmt.Errorf("invalid systemd start timestamp")
	}
	uptime, err := s.monotonic()
	if errors.Is(err, errNoMonotonic) {
		data, readErr := s.files.ReadFile("/proc/uptime")
		if readErr != nil {
			return ServiceState{}, fmt.Errorf("read service uptime: %w", readErr)
		}
		fields := strings.Fields(string(data))
		if len(fields) == 0 {
			return ServiceState{}, fmt.Errorf("missing system uptime")
		}
		uptime, err = strconv.ParseFloat(fields[0], 64)
	}
	elapsed := uptime - float64(started)/1e6
	if err != nil || math.IsNaN(elapsed) || math.IsInf(elapsed, 0) || elapsed < 0 || elapsed >= math.MaxInt64 {
		return ServiceState{}, fmt.Errorf("invalid service uptime")
	}
	state.Uptime = int64(elapsed)
	return state, nil
}

type UnitPaths struct {
	DataDir       string
	ACMEDirectory string
	PanelBinary   string
	Binary        string
	Config        string
	Database      string
	CertFile      string
	KeyFile       string
	// UnitDir defaults to DefaultUnitDir. The panel rewrites these unit files
	// during node installation, so it must stay writable inside its sandbox.
	UnitDir string
}

// absoluteSystemdPath accepts POSIX paths (the only form systemd sees) and, on
// a Windows development host, native paths used by tests.
func absoluteSystemdPath(value string) bool {
	return path.IsAbs(value) || filepath.IsAbs(value)
}

// parentDir and cleanSystemdPath follow the convention of the input: runtime
// paths are POSIX, while the test suite on Windows passes native temp paths.
func parentDir(value string) string {
	if path.IsAbs(value) {
		return path.Dir(value)
	}
	return filepath.Dir(value)
}

func cleanSystemdPath(value string) string {
	if path.IsAbs(value) {
		return path.Clean(value)
	}
	return filepath.Clean(value)
}

// outsideHome reports whether a systemd ProtectHome=yes sandbox can still see
// every path. Custom --data-dir installs may legitimately live under /home or
// /root; overmounting those directories would break them.
func outsideHome(paths []string) bool {
	for _, value := range paths {
		clean := cleanSystemdPath(value)
		if clean == "/root" || strings.HasPrefix(clean, "/root/") ||
			clean == "/home" || strings.HasPrefix(clean, "/home/") ||
			strings.HasPrefix(clean, "/run/user/") {
			return false
		}
	}
	return true
}

// GenerateUnits is pure. Installation/enabling belongs to its caller; neither
// template creates a configuration or starts a service without one.
func GenerateUnits(paths UnitPaths) (map[string][]byte, error) {
	escape := func(value string) string {
		return strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "$", "$$").Replace(value)
	}
	valid := func(value string) bool {
		return path.IsAbs(value) && !strings.ContainsAny(value, "\x00\r\n\t")
	}
	quote := func(value string) (string, error) {
		if !valid(value) {
			return "", fmt.Errorf("systemd paths must be absolute and contain no control characters")
		}
		return "\"" + escape(value) + "\"", nil
	}
	// quoteWritable keeps the '-' prefix inside the quotes: systemd strips the
	// prefix after unquoting, and "-"/path" would otherwise break on spaces.
	quoteWritable := func(value string) (string, error) {
		if !valid(value) {
			return "", fmt.Errorf("systemd paths must be absolute and contain no control characters")
		}
		return "\"-" + escape(value) + "\"", nil
	}
	values := make([]string, 6)
	for index, path := range []string{paths.PanelBinary, paths.Binary, paths.Config, paths.Database, paths.CertFile, paths.KeyFile} {
		value, err := quote(path)
		if err != nil {
			return nil, err
		}
		values[index] = value
	}
	panel := fmt.Sprintf("%s serve --db-path %s --cert-file %s --key-file %s --singbox-path %s --singbox-config %s", values[0], values[3], values[4], values[5], values[1], values[2])
	if paths.DataDir != "" {
		value, err := quote(paths.DataDir)
		if err != nil {
			return nil, err
		}
		panel += " --data-dir " + value
	}
	if paths.ACMEDirectory != "" {
		if strings.ContainsAny(paths.ACMEDirectory, "\x00\r\n\t") {
			return nil, fmt.Errorf("invalid ACME directory URL")
		}
		value := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "$", "$$").Replace(paths.ACMEDirectory)
		panel += " --acme-directory \"" + value + "\""
	}
	core := fmt.Sprintf("%s run -c %s", values[1], values[2])
	guard := fmt.Sprintf("ExecStartPre=%s system exit-guard --singbox-config %s\n", values[0], values[2])

	// Both services keep root (the panel runs nft, systemctl and modprobe; the
	// core needs CAP_NET_ADMIN), so a code-execution bug would otherwise own the
	// whole machine. Everything the panel writes is enumerated below; the rest
	// of /usr, /etc and /boot stays read-only. ProtectKernelTunables and
	// ProtectKernelModules must stay off for the panel because it applies BBR
	// through sysctl and modprobe.
	unitDir := paths.UnitDir
	if unitDir == "" {
		unitDir = DefaultUnitDir
	}
	writable := []string{parentDir(paths.Database), parentDir(paths.Config), parentDir(paths.CertFile), parentDir(paths.KeyFile), parentDir(paths.PanelBinary), parentDir(paths.Binary), unitDir, "/etc/sysctl.d", "/etc/ufw"}
	if paths.DataDir != "" {
		writable = append(writable, paths.DataDir)
	}
	seenDirs := make(map[string]bool, len(writable))
	writablePaths := make([]string, 0, len(writable))
	for _, dir := range writable {
		clean := cleanSystemdPath(dir)
		if seenDirs[clean] {
			continue
		}
		seenDirs[clean] = true
		// The '-' prefix tolerates paths that do not exist yet (for example
		// /usr/local/share/boxpanel before the core is installed).
		value, err := quoteWritable(clean)
		if err != nil {
			return nil, err
		}
		writablePaths = append(writablePaths, value)
	}
	panelSandbox := "NoNewPrivileges=yes\nPrivateTmp=yes\nProtectSystem=full\nReadWritePaths=" + strings.Join(writablePaths, " ") + "\n" +
		"ProtectKernelLogs=yes\nProtectControlGroups=yes\nRestrictSUIDSGID=yes\nRestrictRealtime=yes\nLockPersonality=yes\n"
	if outsideHome(append(append([]string{}, writable...), paths.Config, paths.PanelBinary, paths.Binary)) {
		panelSandbox += "ProtectHome=yes\n"
	}
	coreSandbox := "NoNewPrivileges=yes\nPrivateTmp=yes\nProtectSystem=strict\nProtectKernelTunables=yes\nProtectKernelModules=yes\nProtectKernelLogs=yes\nProtectControlGroups=yes\nRestrictSUIDSGID=yes\nRestrictRealtime=yes\nLockPersonality=yes\n"
	if outsideHome([]string{paths.Config, paths.Binary, paths.CertFile, paths.KeyFile}) {
		coreSandbox += "ProtectHome=yes\n"
	}

	template := "[Unit]\nDescription=%s\nAfter=network-online.target\nWants=network-online.target\n\n[Service]\nExecStart=%s\nRestart=on-failure\nRestartSec=3\nLimitNOFILE=%d\n%s\n[Install]\nWantedBy=multi-user.target\n"
	return map[string][]byte{
		PanelUnit:   []byte(fmt.Sprintf(template, "boxpanel web panel", panel, 65535, panelSandbox)),
		SingboxUnit: []byte(fmt.Sprintf(template, "sing-box managed by boxpanel", core, 1048576, guard+"CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW\nAmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE CAP_NET_RAW\n"+coreSandbox)),
	}, nil
}
