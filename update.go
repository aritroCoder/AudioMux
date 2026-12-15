package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// version is the release tag this binary was built from, without its "v"; build.sh sets it.
// Untagged builds stay "dev" and don't check for updates.
var version = "dev"

const releasesPage = "https://github.com/aritroCoder/AudioMux/releases/tag/"

var releasesAPI = "https://api.github.com/repos/aritroCoder/AudioMux/releases?per_page=50"

type updateInfo struct {
	Version string `json:"version"`
	Channel string `json:"channel"`          // "stable", or "preview" to include prereleases
	Latest  string `json:"latest,omitempty"` // a newer release on the channel
	URL     string `json:"url,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Unauthenticated GitHub API calls are limited to 60 an hour per IP address, shared by every app on it.
var releaseCache struct {
	sync.Mutex
	list []release
	next time.Time
	err  error
}

type release struct {
	Tag        string `json:"tag_name"`
	Prerelease bool   `json:"prerelease"`
}

// force skips the cache, for the user's own "Check now".
func releases(force bool) ([]release, error) {
	c := &releaseCache
	c.Lock()
	defer c.Unlock()
	if !force && time.Now().Before(c.next) {
		return c.list, c.err
	}
	list, err := fetchReleases()
	if err != nil {
		c.next, c.err = time.Now().Add(30*time.Minute), err
		return c.list, err
	}
	c.list, c.next, c.err = list, time.Now().Add(6*time.Hour), nil
	return list, nil
}

func fetchReleases() ([]release, error) {
	req, err := http.NewRequest("GET", releasesAPI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", appID+"/"+version)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var list []release
	err = json.NewDecoder(resp.Body).Decode(&list)
	return list, err
}

// A saved channel wins; otherwise prerelease builds follow prereleases.
func updateChannel(saved string) string {
	if saved != "" {
		return saved
	}
	if _, pre, _ := parseVersion(version); pre != "" {
		return "preview"
	}
	return "stable"
}

func checkUpdate(channel string, force bool) updateInfo {
	info := updateInfo{Version: version, Channel: channel}
	if _, _, ok := parseVersion(version); !ok {
		return info
	}
	list, err := releases(force)
	if tag := newestRelease(list, channel == "preview"); tag != "" && compareVersions(tag[1:], version) > 0 {
		info.Latest, info.URL = tag[1:], releasesPage+tag
	} else if err != nil {
		info.Error = "Couldn't check for updates."
	}
	return info
}

// newestRelease ignores tags that aren't vMAJOR.MINOR.PATCH[-PRERELEASE], such as the rolling "latest" build.
// A release marked as a prerelease on GitHub stays off the stable channel even without a suffix.
func newestRelease(list []release, prereleases bool) (newest string) {
	for _, r := range list {
		v, ok := strings.CutPrefix(r.Tag, "v")
		_, pre, valid := parseVersion(v)
		if ok && valid && (prereleases || pre == "" && !r.Prerelease) && (newest == "" || compareVersions(v, newest[1:]) > 0) {
			newest = r.Tag
		}
	}
	return newest
}

func parseVersion(s string) (nums [3]int, pre string, ok bool) {
	s, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if len(parts) != 3 || hasPre && pre == "" {
		return nums, "", false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p[0] == '+' {
			return nums, "", false
		}
		nums[i] = n
	}
	return nums, pre, true
}

// compareVersions orders versions by semver precedence: 1.0.0-rc.2 < 1.0.0-rc.10 < 1.0.0.
func compareVersions(a, b string) int {
	na, pa, _ := parseVersion(a)
	nb, pb, _ := parseVersion(b)
	if c := slices.Compare(na[:], nb[:]); c != 0 || pa == pb {
		return c
	}
	switch { // a release outranks its prereleases
	case pa == "":
		return 1
	case pb == "":
		return -1
	}
	return slices.CompareFunc(strings.Split(pa, "."), strings.Split(pb, "."), func(x, y string) int {
		nx, ex := strconv.Atoi(x)
		ny, ey := strconv.Atoi(y)
		switch { // numeric identifiers rank below words
		case ex == nil && ey == nil:
			return cmp.Compare(nx, ny)
		case ex == nil:
			return -1
		case ey == nil:
			return 1
		}
		return strings.Compare(x, y)
	})
}

func (g *headsetGroup) updateInfo(force bool) updateInfo {
	g.edit.Lock()
	channel := updateChannel(g.cfg.UpdateChannel)
	g.edit.Unlock()
	return checkUpdate(channel, force)
}

func (g *headsetGroup) openUpdate() error {
	info := g.updateInfo(false)
	if info.URL == "" {
		return errors.New("no update is available")
	}
	openBrowser(info.URL)
	return nil
}
