package reality

import (
	"io/fs"
	"net/url"
	"path"
	"slices"
	"strings"
)

// Provider images often ship a regional package mirror. Only consider hostnames
// from configured repository URLs. No package metadata or URL paths are fetched.
func mirrorNames(etc fs.FS) []string {
	var names []string
	for _, pattern := range []string{"apt/sources.list", "apt/sources.list.d/*.sources", "apt/sources.list.d/*.list", "yum.repos.d/*.repo"} {
		files, _ := fs.Glob(etc, pattern)
		for _, file := range files[:min(len(files), 32)] {
			info, err := fs.Stat(etc, file)
			if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
				continue
			}
			data, err := fs.ReadFile(etc, file)
			if err != nil {
				continue
			}
			for _, raw := range repositoryURLs(string(data), path.Ext(file)) {
				u, err := url.Parse(raw)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Port() != "" && u.Port() != "443" {
					continue
				}
				name := strings.ToLower(u.Hostname())
				if ValidServerName(name) && !slices.Contains(names, name) {
					names = append(names, name)
					if len(names) == 8 {
						return names
					}
				}
			}
		}
	}
	return names
}

func repositoryURLs(data, ext string) []string {
	var result, stanza []string
	enabled := true
	continuation := false
	flush := func() {
		if enabled {
			result = append(result, stanza...)
		}
		stanza, enabled, continuation = nil, true, false
	}
	for _, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(raw)
		if before, _, found := strings.Cut(line, " #"); found {
			line = strings.TrimSpace(before)
		}
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if (ext == ".sources" && line == "") || (ext == ".repo" && strings.HasPrefix(line, "[")) {
			flush()
			continue
		}
		if line == "" {
			continue
		}
		switch ext {
		case ".list":
			kind, rest, _ := strings.Cut(strings.Join(strings.Fields(line), " "), " ")
			if kind != "deb" && kind != "deb-src" {
				continue
			}
			if strings.HasPrefix(rest, "[") {
				_, rest, _ = strings.Cut(rest, "]")
			}
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				result = append(result, fields[0])
			}
		case ".sources", ".repo":
			sep, field := ":", "uris"
			if ext == ".repo" {
				sep, field = "=", "baseurl"
			}
			if continuation && len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t') && (ext == ".sources" || !strings.Contains(line, "=")) {
				stanza = append(stanza, strings.Fields(line)...)
				continue
			}
			key, value, _ := strings.Cut(line, sep)
			key, value = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(value)
			continuation = key == field
			if continuation {
				stanza = append(stanza, strings.Fields(value)...)
			}
			if key == "enabled" {
				enabled = value != "0" && !strings.EqualFold(value, "no") && !strings.EqualFold(value, "false")
			}
		}
	}
	flush()
	return result
}
