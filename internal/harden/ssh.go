package harden

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

// sshd -T emits one directive per line. Multi-valued directives may repeat.
type sshConfig map[string][]string

func sshDirectives(output string) sshConfig {
	config := sshConfig{}
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 {
			config[fields[0]] = append(config[fields[0]], fields[1:]...)
		}
	}
	return config
}

func (c sshConfig) first(key string) string {
	if values := c[key]; len(values) > 0 {
		return values[0]
	}
	return ""
}

func parseSSHAudit(output string) SSHAudit {
	c := sshDirectives(output)
	port, err := strconv.Atoi(c.first("port"))
	if err != nil || port < 1 || port > 65535 {
		port = 22
	}
	root := c.first("permitrootlogin")
	if root == "" {
		root = "unknown"
	}
	return SSHAudit{Port: port, RootLogin: root, PasswordAuth: c.first("passwordauthentication") != "no" || c.first("kbdinteractiveauthentication") == "yes", PubkeyAuth: c.first("pubkeyauthentication") == "yes"}
}

// Use the operator's connection when available so sshd evaluates Match blocks.
func sshConnection(user string) string {
	spec := "user=" + user
	fields := strings.Fields(os.Getenv("SSH_CONNECTION"))
	if len(fields) == 4 && net.ParseIP(fields[0]) != nil && net.ParseIP(fields[2]) != nil {
		if port, err := strconv.ParseUint(fields[3], 10, 16); err == nil && port != 0 {
			return spec + ",addr=" + fields[0] + ",host=" + fields[0] + ",laddr=" + fields[2] + ",lport=" + fields[3]
		}
	}
	return spec
}

func matchesSSHName(patterns, names []string) bool {
	for _, pattern := range patterns {
		for _, name := range names {
			if match, _ := path.Match(pattern, name); match {
				return true
			}
		}
	}
	return false
}

func (s *Service) allowsKeyLogin(ctx context.Context, c sshConfig, user string, root bool) bool {
	if c.first("pubkeyauthentication") != "yes" || root && !matchesSSHName([]string{"yes", "prohibit-password", "without-password"}, c["permitrootlogin"]) {
		return false
	}
	if methods := c["authenticationmethods"]; len(methods) > 0 && !matchesSSHName([]string{"any", "publickey"}, methods) {
		return false
	}
	if revoked := c.first("revokedkeys"); revoked != "" && revoked != "none" {
		return false
	}
	if command := c.first("forcecommand"); command != "" && command != "none" {
		return false
	}
	// Host-qualified and negated access patterns need DNS/peer matching. Do
	// not use such an account as proof that it is safe to disable passwords.
	for _, key := range []string{"allowusers", "denyusers", "allowgroups", "denygroups"} {
		for _, pattern := range c[key] {
			if strings.ContainsAny(pattern, "@!,") {
				return false
			}
		}
	}
	names := []string{user}
	if matchesSSHName(c["denyusers"], names) || len(c["allowusers"]) > 0 && !matchesSSHName(c["allowusers"], names) {
		return false
	}
	if len(c["allowgroups"])+len(c["denygroups"]) == 0 {
		return true
	}
	out, err := s.run(ctx, "id", "-nG", "--", user)
	groups := strings.Fields(out)
	return err == nil && !matchesSSHName(c["denygroups"], groups) && (len(c["allowgroups"]) == 0 || matchesSSHName(c["allowgroups"], groups))
}

func keyAccepted(data []byte, algorithms []string) bool {
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		key, _, options, _, err := ssh.ParseAuthorizedKey(line)
		if err != nil || len(options) > 0 {
			continue
		}
		if _, cert := key.(*ssh.Certificate); cert {
			continue
		}
		if len(algorithms) == 0 {
			return true
		}
		kinds := []string{key.Type()}
		if key.Type() == ssh.KeyAlgoRSA {
			kinds = append(kinds, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512)
		}
		if matchesSSHName(strings.Split(algorithms[0], ","), kinds) {
			return true
		}
	}
	return false
}

// Count only accounts for which the effective policy accepts a standalone key.
// An incomplete inspection is represented separately from a verified zero.
func (s *Service) keyUsers(ctx context.Context, passwordDisabled bool) (count int, known bool) {
	out, err := s.run(ctx, "getent", "passwd")
	if err != nil || out == "" {
		return 0, false
	}
	known = true
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, ":")
		if len(f) != 7 || !path.IsAbs(f[5]) || strings.ContainsAny(f[0], ",=") {
			continue
		}
		uid, err := strconv.Atoi(f[2])
		if err != nil || uid != 0 && (uid < 1000 || uid >= 65534) || path.Base(f[6]) == "nologin" || path.Base(f[6]) == "false" {
			continue
		}
		effective, err := s.run(ctx, "sshd", "-T", "-C", sshConnection(f[0]))
		if err != nil || effective == "" {
			known = false
			continue
		}
		c := sshDirectives(effective)
		if !s.allowsKeyLogin(ctx, c, f[0], uid == 0) || passwordDisabled && parseSSHAudit(effective).PasswordAuth {
			continue
		}
		files := c["authorizedkeysfile"]
		if len(files) == 0 {
			files = []string{".ssh/authorized_keys"}
		}
		expand := strings.NewReplacer("%%", "%", "%u", f[0], "%U", f[2], "%h", f[5])
		for _, file := range files {
			if file == "none" {
				continue
			}
			file = expand.Replace(file)
			if !path.IsAbs(file) {
				file = path.Join(f[5], file)
			}
			data, err := s.readKeys(file, f[5], uid)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					known = false
				}
				continue
			}
			if keyAccepted(data, c["pubkeyacceptedalgorithms"]) {
				if uid != 0 {
					if _, err := s.run(ctx, "runuser", "-u", f[0], "--", "test", "-r", file); err != nil {
						known = false
						continue
					}
				}
				count++
				break
			}
		}
	}
	return count, known
}
