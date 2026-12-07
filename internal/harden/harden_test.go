package harden

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
)

type fakeFiles struct {
	files map[string][]byte
	modes map[string]fs.FileMode
}

func newFiles(entries map[string]string) *fakeFiles {
	files := &fakeFiles{files: map[string][]byte{}, modes: map[string]fs.FileMode{}}
	for name, content := range entries {
		files.files[name] = []byte(content)
	}
	return files
}

func (f *fakeFiles) ReadFile(name string) ([]byte, error) {
	data, ok := f.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

func (f *fakeFiles) WriteFile(name string, data []byte, mode fs.FileMode) error {
	f.files[name] = data
	f.modes[name] = mode
	return nil
}

func (f *fakeFiles) Remove(name string) error {
	delete(f.files, name)
	return nil
}

type call struct {
	name string
	args []string
}

type fakeRunner struct {
	protectHome string
	paths       map[string]bool
	calls       []call
	response    func(name string, args []string) (string, error)
}

func newRunner(paths ...string) *fakeRunner {
	runner := &fakeRunner{paths: map[string]bool{}}
	for _, name := range paths {
		runner.paths[name] = true
	}
	return runner
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	if f.paths[name] {
		return "/usr/bin/" + name, nil
	}
	return "", errors.New("not found")
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{name: name, args: args})
	if name == "systemctl" && len(args) == 5 && args[2] == "ProtectHome" {
		if f.protectHome != "" {
			return []byte(f.protectHome), nil
		}
		return []byte("no"), nil
	}
	if f.response == nil {
		return nil, nil
	}
	out, err := f.response(name, args)
	return []byte(out), err
}

func (f *fakeRunner) ran(name string, args ...string) bool {
	for _, current := range f.calls {
		if current.name != name || len(current.args) != len(args) {
			continue
		}
		match := true
		for index := range args {
			if current.args[index] != args[index] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

const validTestKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f test\n"

const sshdHostKeys = "port 2222\npermitrootlogin yes\npasswordauthentication yes\nkbdinteractiveauthentication yes\npubkeyauthentication yes\n"

func linuxOptions(files *fakeFiles, runner *fakeRunner) Options {
	return Options{OS: "linux", Files: files, Runner: runner, Paths: DefaultPaths()}
}

func findItem(t *testing.T, report Report, id string) Item {
	t.Helper()
	for _, current := range report.Items {
		if current.ID == id {
			return current
		}
	}
	t.Fatalf("missing item %q in %v", id, report.Items)
	return Item{}
}

func TestInspectReportsRiskySSHAndMissingHardening(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "timedatectl", "systemctl")
	runner.response = func(name string, args []string) (string, error) {
		switch name {
		case "sshd":
			return sshdHostKeys, nil
		case "getent":
			return "root:x:0:0:root:/root:/bin/bash\n", nil
		case "timedatectl":
			return "no", nil
		}
		return "", nil
	}
	files := newFiles(map[string]string{"/root/.ssh/authorized_keys": validTestKey})
	report := New(linuxOptions(files, runner)).Inspect(context.Background())
	if !report.Supported {
		t.Fatal("expected a supported report")
	}
	if report.SSH.Port != 2222 || !report.SSH.PasswordAuth || report.SSH.KeyUsers != 1 {
		t.Fatalf("unexpected audit: %+v", report.SSH)
	}
	for id, want := range map[string]string{
		"harden_ssh_password": LevelWarn,
		"harden_ssh_root":     LevelWarn,
		"harden_ssh_keys":     LevelOK,
		"harden_updates":      LevelWarn,
		"harden_clock":        LevelWarn,
		"harden_journald":     LevelWarn,
		"harden_sysctl":       LevelWarn,
		"harden_fail2ban":     LevelWarn,
	} {
		if got := findItem(t, report, id).Level; got != want {
			t.Errorf("%s = %s, want %s", id, got, want)
		}
	}
}

func TestInspectFlagsPasswordLoginWithoutKeys(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "timedatectl", "systemctl")
	runner.response = func(name string, args []string) (string, error) {
		if name == "sshd" {
			return sshdHostKeys, nil
		}
		if name == "getent" {
			return "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n", nil
		}
		return "", nil
	}
	report := New(linuxOptions(newFiles(nil), runner)).Inspect(context.Background())
	if item := findItem(t, report, "harden_ssh_keys"); item.Level != LevelError {
		t.Fatalf("keys item = %s, want error", item.Level)
	}
}

func TestInspectApprovesHardenedHost(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "timedatectl", "systemctl", "fail2ban-client")
	runner.response = func(name string, args []string) (string, error) {
		switch name {
		case "sshd":
			return "port 22\npermitrootlogin prohibit-password\npasswordauthentication no\nkbdinteractiveauthentication no\npubkeyauthentication yes\n", nil
		case "getent":
			return "root:x:0:0:root:/root:/bin/bash\n", nil
		case "timedatectl":
			return "yes", nil
		}
		return "", nil
	}
	files := newFiles(map[string]string{
		"/root/.ssh/authorized_keys":                    validTestKey,
		"/etc/apt/apt.conf.d/20auto-upgrades":           "APT::Periodic::Unattended-Upgrade \"1\";\n",
		"/etc/systemd/journald.conf.d/50-boxpanel.conf": "Storage=persistent\n",
		"/proc/sys/kernel/dmesg_restrict":               "1\n",
		"/proc/sys/kernel/kptr_restrict":                "2\n",
		"/proc/sys/kernel/yama/ptrace_scope":            "1\n",
		"/proc/sys/fs/protected_hardlinks":              "1\n",
		"/proc/sys/fs/protected_symlinks":               "1\n",
		"/proc/sys/net/ipv4/tcp_syncookies":             "1\n",
		"/etc/systemd/system/boxpanel.service":          "NoNewPrivileges=yes\nPrivateTmp=yes\nProtectSystem=full\n",
	})
	report := New(linuxOptions(files, runner)).Inspect(context.Background())
	for _, current := range report.Items {
		if current.Level != LevelOK {
			t.Errorf("%s = %s (%s)", current.ID, current.Level, current.Title)
		}
	}
}

func TestApplyWritesDropInsAndKeepsSSH(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "sysctl", "timedatectl", "systemctl")
	files := newFiles(nil)
	result := New(linuxOptions(files, runner)).Apply(context.Background())
	if result.Failed() {
		t.Fatalf("unexpected failure: %+v", result.Items)
	}
	for _, name := range []string{
		"/etc/apt/apt.conf.d/20auto-upgrades",
		"/etc/systemd/journald.conf.d/50-boxpanel.conf",
		"/etc/sysctl.d/60-boxpanel-hardening.conf",
		"/etc/fail2ban/jail.d/boxpanel.local",
	} {
		if _, ok := files.files[name]; !ok {
			t.Errorf("missing %s", name)
		}
	}
	if _, ok := files.files["/etc/ssh/sshd_config.d/99-boxpanel-hardening.conf"]; ok {
		t.Fatal("default hardening must not touch SSH")
	}
	if !runner.ran("sysctl", "-w", "kernel.dmesg_restrict=1") {
		t.Error("sysctl was not applied")
	}
	if !runner.ran("apt-get", "-o", "DPkg::Lock::Timeout=120", "install", "-y", "--no-install-recommends", "unattended-upgrades") {
		t.Error("unattended-upgrades was not installed")
	}
	if !runner.ran("systemctl", "enable", "--now", "fail2ban") {
		t.Error("fail2ban was not enabled")
	}
}

func TestApplySSHRefusesWithoutAuthorizedKeys(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent")
	runner.response = func(name string, args []string) (string, error) {
		if name == "sshd" {
			return sshdHostKeys, nil
		}
		if name == "getent" {
			return "root:x:0:0:root:/root:/bin/bash\n", nil
		}
		return "", nil
	}
	files := newFiles(map[string]string{"/etc/ssh/sshd_config": "Include /etc/ssh/sshd_config.d/*.conf\n"})
	result := New(linuxOptions(files, runner)).ApplySSH(context.Background())
	if !result.Failed() {
		t.Fatal("expected a refusal")
	}
	if _, ok := files.files["/etc/ssh/sshd_config.d/99-boxpanel-hardening.conf"]; ok {
		t.Fatal("drop-in must not be written without a key")
	}
	if runner.ran("systemctl", "reload", "ssh") {
		t.Fatal("sshd must not be reloaded")
	}
}

func TestApplySSHWritesDropInAndReloads(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "systemctl")
	var files *fakeFiles
	runner.response = func(name string, args []string) (string, error) {
		switch name {
		case "sshd":
			// sshd -T re-reads the files on disk, so the drop-in already counts.
			if _, ok := files.files["/etc/ssh/sshd_config.d/99-boxpanel-hardening.conf"]; ok {
				return "port 22\npermitrootlogin prohibit-password\npasswordauthentication no\nkbdinteractiveauthentication no\npubkeyauthentication yes\n", nil
			}
			return sshdHostKeys, nil
		case "getent":
			return "root:x:0:0:root:/root:/bin/bash\n", nil
		case "systemctl":
			if len(args) > 0 && args[0] == "show" {
				return "loaded", nil
			}
		}
		return "", nil
	}
	files = newFiles(map[string]string{
		"/root/.ssh/authorized_keys": validTestKey,
		"/etc/ssh/sshd_config":       "Include /etc/ssh/sshd_config.d/*.conf\n",
	})
	result := New(linuxOptions(files, runner)).ApplySSH(context.Background())
	if result.Failed() {
		t.Fatalf("unexpected failure: %+v", result.Items)
	}
	dropIn := string(files.files["/etc/ssh/sshd_config.d/99-boxpanel-hardening.conf"])
	if !strings.Contains(dropIn, "PasswordAuthentication no") || strings.Contains(dropIn, "PermitRootLogin") {
		t.Fatalf("unexpected drop-in: %s", dropIn)
	}
	if !runner.ran("systemctl", "reload", "sshd") {
		t.Fatal("sshd was not reloaded")
	}
}

func TestApplySSHRollsBackWhenPolicyDoesNotApply(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "systemctl")
	runner.response = func(name string, args []string) (string, error) {
		switch name {
		case "sshd":
			// A later PasswordAuthentication wins only when it appears earlier;
			// here the effective value never changes.
			return sshdHostKeys, nil
		case "getent":
			return "root:x:0:0:root:/root:/bin/bash\n", nil
		}
		return "", nil
	}
	files := newFiles(map[string]string{
		"/root/.ssh/authorized_keys": validTestKey,
		"/etc/ssh/sshd_config":       "Include /etc/ssh/sshd_config.d/*.conf\n",
	})
	result := New(linuxOptions(files, runner)).ApplySSH(context.Background())
	if !result.Failed() {
		t.Fatal("expected a rollback")
	}
	if _, ok := files.files["/etc/ssh/sshd_config.d/99-boxpanel-hardening.conf"]; ok {
		t.Fatal("drop-in must be removed after a failed verification")
	}
	if runner.ran("systemctl", "reload", "sshd") {
		t.Fatal("sshd must not be reloaded")
	}
}

func TestApplySSHRequiresIncludeDirective(t *testing.T) {
	runner := newRunner("apt-get", "sshd", "getent", "systemctl")
	runner.response = func(name string, args []string) (string, error) {
		switch name {
		case "sshd":
			return sshdHostKeys, nil
		case "getent":
			return "root:x:0:0:root:/root:/bin/bash\n", nil
		}
		return "", nil
	}
	files := newFiles(map[string]string{
		"/root/.ssh/authorized_keys": validTestKey,
		"/etc/ssh/sshd_config":       "PasswordAuthentication yes\n",
	})
	result := New(linuxOptions(files, runner)).ApplySSH(context.Background())
	if !result.Failed() {
		t.Fatal("expected a refusal without Include")
	}
	if _, ok := files.files["/etc/ssh/sshd_config.d/99-boxpanel-hardening.conf"]; ok {
		t.Fatal("drop-in must not be written without Include")
	}
}

func TestInspectSkipsDevelopmentHosts(t *testing.T) {
	report := New(Options{OS: "linux", Dev: true}).Inspect(context.Background())
	if report.Supported || len(report.Items) != 1 || report.Items[0].Level != LevelWarn {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestHiddenHomesAreUnknown(t *testing.T) {
	r := newRunner()
	r.protectHome = "yes"
	r.response = func(name string, _ []string) (string, error) {
		if name == "sshd" {
			return sshdHostKeys, nil
		}
		return "", nil
	}
	report := New(linuxOptions(newFiles(nil), r)).Inspect(t.Context())
	if report.SSH.KeyUsersKnown || findItem(t, report, "harden_ssh_keys").Level != LevelWarn || r.ran("getent", "passwd") {
		t.Fatal(report)
	}
}

func TestSSHRetainsPriorPolicyOnFailure(t *testing.T) {
	base := "port 22\npermitrootlogin yes\npasswordauthentication no\nkbdinteractiveauthentication no\npubkeyauthentication yes\n"
	for _, tc := range []struct {
		name, key, effective string
		failReload           bool
	}{
		{"malformed key", "invalid key", base, false},
		{"public keys disabled", validTestKey, strings.ReplaceAll(base, "pubkeyauthentication yes", "pubkeyauthentication no"), false},
		{"disallowed account", validTestKey, base + "denyusers root\n", false},
		{"root denied", validTestKey, strings.ReplaceAll(base, "permitrootlogin yes", "permitrootlogin no"), false},
		{"multi factor only", validTestKey, base + "authenticationmethods publickey,password\n", false},
		{"reload failure", validTestKey, base, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const old = "# existing policy\nPasswordAuthentication no\n"
			file := DefaultPaths().SSHPath()
			files := newFiles(map[string]string{file: old, "/etc/ssh/sshd_config": "Include /etc/ssh/sshd_config.d/*.conf\n", "/root/.ssh/authorized_keys": tc.key})
			r := newRunner("sshd", "getent", "apt-get")
			r.response = func(name string, args []string) (string, error) {
				switch name {
				case "sshd":
					if string(files.files[file]) == old {
						return sshdHostKeys, nil
					}
					return tc.effective, nil
				case "getent":
					return "root:x:0:0:root:/root:/bin/bash", nil
				case "systemctl":
					if tc.failReload && args[0] == "reload" {
						return "", errors.New("reload failed")
					}
				}
				return "", nil
			}
			result := New(linuxOptions(files, r)).ApplySSH(t.Context())
			if !result.Failed() || string(files.files[file]) != old || r.ran("systemctl", "reload", "ssh") != tc.failReload {
				t.Fatal(result, r.calls)
			}
		})
	}
}

func TestDNFSecurityOnlyAndJailReload(t *testing.T) {
	const other = "[emitters]\napply_updates = no"
	files := newFiles(map[string]string{dnfAutomaticFile: "[commands]\nupgrade_type = default\nreboot = when-changed\n" + other + "\n"})
	r := newRunner("dnf", "fail2ban-client")
	s := New(linuxOptions(files, r))
	if got := s.inspectUpdates(t.Context()); got.Level == LevelOK {
		t.Fatal(got)
	}
	for range 2 {
		if got := s.applyUpdates(t.Context()); got.Level != LevelOK {
			t.Fatal(got)
		}
		data := string(files.files[dnfAutomaticFile])
		if !strings.Contains(data, other) || strings.Count(data, "upgrade_type = security") != 1 || !securityUpdatesConfigured(data) {
			t.Fatal(data)
		}
	}
	if got := s.applyFail2ban(t.Context()); got.Level != LevelOK || !r.ran("fail2ban-client", "-t") || !r.ran("fail2ban-client", "reload") || !r.ran("fail2ban-client", "status", "sshd") {
		t.Fatal(got, r.calls)
	}
	r.response = func(name string, args []string) (string, error) {
		if name == "fail2ban-client" && args[0] == "status" {
			return "", errors.New("missing jail")
		}
		return "", nil
	}
	if got := s.applyFail2ban(t.Context()); got.Level != LevelError {
		t.Fatal(got)
	}
}
