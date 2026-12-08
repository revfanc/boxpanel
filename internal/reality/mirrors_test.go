package reality

import (
	"slices"
	"testing"
	"testing/fstest"
)

func TestMirrorCandidatesFromEnabledNamedRepositories(t *testing.T) {
	files := fstest.MapFS{
		"apt/sources.list":                {Data: []byte("# deb http://unused.example stable main\ndeb [arch=amd64 signed-by=/etc/key] http://apt.example/path stable main\n")},
		"apt/sources.list.d/site.sources": {Data: []byte("Types: deb\nURIs: https://apt.example/\n https://site.example/mirror\nSuites: stable\n\nURIs: https://off.example\nEnabled: no\n")},
		"yum.repos.d/site.repo":           {Data: []byte("[old]\nbaseurl=https://skip.example\nenabled=0\n[site]\nbaseurl=https://rpm.example/releases/$basearch\n[private]\nbaseurl=https://user:pass@secret.example\n[local]\nbaseurl=http://127.0.0.1\n")},
	}
	if got := mirrorNames(files); !slices.Equal(got, []string{"apt.example", "site.example", "rpm.example"}) {
		t.Fatal(got)
	}
}
