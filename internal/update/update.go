// Package update asks GitHub whether there is a newer release than this
// build. It only tells: nothing is downloaded.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const (
	Repo        = "jnmoyne/jetris"
	ReleasesURL = "https://github.com/" + Repo + "/releases/latest"
)

// latestURL leaves out drafts and pre-releases.
var latestURL = "https://api.github.com/repos/" + Repo + "/releases/latest"

// Release is a release's tag ("v0.5.1") and page.
type Release struct {
	Tag string
	URL string
}

// Check returns the latest release and whether it is newer than current, this
// build's version. It does not ask for a build without a release tag ("dev").
func Check(ctx context.Context, current string) (rel Release, newer bool, err error) {
	if _, ok := parseVersion(current); !ok {
		return Release{}, false, nil
	}
	rel, err = Latest(ctx)
	if err != nil {
		return Release{}, false, err
	}
	return rel, Newer(current, rel.Tag), nil
}

func Latest(ctx context.Context) (Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "jetris-update-check")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Release{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("GET %s: %s", latestURL, resp.Status)
	}
	var body struct {
		Tag string `json:"tag_name"`
		URL string `json:"html_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return Release{}, fmt.Errorf("decoding %s: %w", latestURL, err)
	}
	if body.Tag == "" {
		return Release{}, errors.New("release has no tag")
	}
	if body.URL == "" {
		body.URL = ReleasesURL
	}
	return Release{Tag: body.Tag, URL: body.URL}, nil
}

// Newer reports whether latest is a higher version than current; false if
// either is not a version.
func Newer(current, latest string) bool {
	c, ok := parseVersion(current)
	l, lok := parseVersion(latest)
	if !ok || !lok {
		return false
	}
	if d := slices.Compare(l.nums[:], c.nums[:]); d != 0 {
		return d > 0
	}
	// A release is newer than its pre-releases.
	return c.pre != "" && l.pre == ""
}

// version is a release tag; pre is "rc1" in "v1.2.0-rc1".
type version struct {
	nums [3]int
	pre  string
}

// parseVersion takes "v1.2.3-rc1", without the "v", the suffix or trailing
// numbers (0) too, and ignores build metadata ("+...").
func parseVersion(s string) (v version, ok bool) {
	s, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimSpace(s), "v"), "+")
	s, v.pre, _ = strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if len(parts) > 3 {
		return version{}, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return version{}, false
		}
		v.nums[i] = n
	}
	return v, true
}
