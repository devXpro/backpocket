package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// Backpocket's repository: the REST API (beta checks) and the web address
// whose download links serve release assets outside the API's quota.
const (
	DefaultAPI = "https://api.github.com/repos/devXpro/backpocket"
	DefaultWeb = "https://github.com/devXpro/backpocket"
)

// errNotFound is a 404: on a download link, a release or an asset that is
// not there.
var errNotFound = errors.New("404 Not Found")

// GitHubRelease is a release as the GitHub REST API lists it.
type GitHubRelease struct {
	Tag        string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	HTMLURL    string  `json:"html_url"`
	Published  string  `json:"published_at"`
	Assets     []Asset `json:"assets"`
}

// Asset is a file of a release.
type Asset struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"browser_download_url"`
}

// Asset returns the release's asset by name.
func (r *GitHubRelease) Asset(name string) (Asset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return Asset{}, false
}

// Pick returns the newest release of the channel, by version: on stable the
// newest that is not a pre-release, on beta the newest of all. Drafts, tags
// that are not versions and releases without all four assets are skipped.
func Pick(releases []GitHubRelease, channel string) (*GitHubRelease, Version, bool) {
	var (
		best    *GitHubRelease
		bestVer Version
	)
	for i := range releases {
		r := &releases[i]
		if r.Draft || r.Prerelease && channel != Beta {
			continue
		}
		v, err := ParseVersion(r.Tag)
		if err != nil {
			continue
		}
		complete := true
		for _, name := range []string{BinaryAsset, LauncherAsset, ManifestAsset, SignatureAsset} {
			if _, ok := r.Asset(name); !ok {
				complete = false
			}
		}
		if complete && (best == nil || v.Compare(bestVer) > 0) {
			best, bestVer = r, v
		}
	}
	return best, bestVer, best != nil
}

// RateLimitError is GitHub's answer when the hourly quota of unauthenticated
// requests (60 per address, shared behind a carrier's NAT) is used up.
type RateLimitError struct{ Reset time.Time }

func (e RateLimitError) Error() string {
	if e.Reset.IsZero() {
		return "GitHub's request limit is reached; try again later"
	}
	return "GitHub's request limit is reached until " + e.Reset.UTC().Format("15:04 UTC")
}

// get fetches url with a size limit. GitHub's JSON API wants its own headers.
func (u *Updater) get(ctx context.Context, url string, limit int64, api bool) ([]byte, error) {
	resp, err := u.do(ctx, url, api)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: larger than %d bytes", url, limit)
	}
	return b, nil
}

// do sends a GET and returns a 200 response; any other status is an error.
func (u *Updater) do(ctx context.Context, url string, api bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "backpocket/"+u.Current)
	if api {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	resp, err := u.Client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	_ = resp.Body.Close()
	if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		resp.Header.Get("X-RateLimit-Remaining") == "0" {
		var reset time.Time
		if s, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			reset = time.Unix(s, 0)
		}
		return nil, RateLimitError{Reset: reset}
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s: %w", url, errNotFound)
	}
	return nil, fmt.Errorf("%s: %s", url, resp.Status)
}

// releases lists the newest releases.
func (u *Updater) releases(ctx context.Context) ([]GitHubRelease, error) {
	b, err := u.get(ctx, u.API+"/releases?per_page=20", 4<<20, true)
	if err != nil {
		return nil, err
	}
	var list []GitHubRelease
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("GitHub's release list: %w", err)
	}
	return list, nil
}
