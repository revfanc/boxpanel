package singbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var errReleaseNotFound = errors.New("official sing-box release or asset not found")

func (r release) eligible(version string, now time.Time) bool {
	return r.Tag == "v"+version && !r.Draft && !r.Prerelease && !r.Published.IsZero() && !now.Before(r.Published.Add(7*24*time.Hour))
}

func (i Installer) release(ctx context.Context, version string) (release, error) {
	var r release
	data, err := i.get(ctx, releaseAPI+"v"+version, 2<<20)
	if err != nil {
		return r, fmt.Errorf("read official sing-box release: %w", err)
	}
	if err = json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("decode official sing-box release: %w", err)
	}
	return r, nil
}

// Both inputs are normalized stable versions without leading zeroes.
func compareStable(a, b string) int {
	aa, bb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range aa {
		if c := cmp.Compare(len(aa[i]), len(bb[i])); c != 0 {
			return c
		}
		if c := strings.Compare(aa[i], bb[i]); c != 0 {
			return c
		}
	}
	return 0
}

// Enumerate compact tag refs rather than downloading every release's asset
// list. A backport published yesterday must not outrank a higher stable version.
func (i Installer) Recommended(ctx context.Context) (string, error) {
	i = i.defaults()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := i.get(ctx, "https://api.github.com/repos/SagerNet/sing-box/git/matching-refs/tags/v", 4<<20)
	if err != nil {
		return "", fmt.Errorf("list official sing-box tags: %w", err)
	}
	var refs []struct{ Ref string }
	if err = json.Unmarshal(data, &refs); err != nil {
		return "", fmt.Errorf("decode official tags: %w", err)
	}
	var versions []string
	for _, ref := range refs {
		tag, ok := strings.CutPrefix(ref.Ref, "refs/tags/v")
		if ok && stableVersion.MatchString(tag) && len(tag) <= 40 {
			versions = append(versions, tag)
		}
	}
	slices.SortFunc(versions, func(a, b string) int { return compareStable(b, a) })
	for _, v := range versions {
		r, err := i.release(ctx, v)
		if errors.Is(err, errReleaseNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		if r.eligible(v, i.Now()) {
			return v, nil
		}
	}
	return "", errors.New("no eligible stable sing-box release")
}

func NewerStable(target, current string) bool {
	a, err := NormalizeVersion(target)
	b, other := NormalizeVersion(current)
	return err == nil && other == nil && compareStable(a, b) > 0
}
