package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// version is the release tag this binary was built from, without its "v"; build.sh sets it.
// Untagged builds stay "dev" and don't check for updates.
var version = "dev"

var releasesAPI = "https://api.github.com/repos/aritroCoder/AudioMux/releases?per_page=50"

const releasesPage = "https://github.com/aritroCoder/AudioMux/releases"

// releaseNotesURL is this build's release page, or the list of releases for a dev build.
func releaseNotesURL() string {
	if _, _, ok := parseVersion(version); ok {
		return releasesPage + "/tag/v" + version
	}
	return releasesPage
}

type updateInfo struct {
	Version string `json:"version"`
	Channel string `json:"channel"`          // "stable", or "preview" to include prereleases
	Latest  string `json:"latest,omitempty"` // a newer release on the channel
	Error   string `json:"error,omitempty"`
	RetryAt int64  `json:"retry_at,omitempty"` // Unix milliseconds when GitHub accepts checks again
}

// rateLimitError is GitHub refusing checks until reset, once this network's hourly quota is used up.
type rateLimitError struct{ reset time.Time }

func (e rateLimitError) Error() string { return "GitHub's rate limit was reached" }

// Unauthenticated GitHub API calls are limited to 60 an hour per IP address, shared by every app on it.
var releaseCache struct {
	sync.Mutex
	list []release
	next time.Time
	err  error
}

type release struct {
	Tag        string  `json:"tag_name"`
	Prerelease bool    `json:"prerelease"`
	Assets     []asset `json:"assets"`
}

type asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"` // "sha256:<hex>"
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
	if (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) && resp.Header.Get("X-RateLimit-Remaining") == "0" {
		reset, _ := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
		return nil, rateLimitError{time.Unix(reset, 0)}
	}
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
		info.Latest = tag[1:]
	} else if limit, ok := errors.AsType[rateLimitError](err); ok {
		info.Error = "Couldn't check for updates: GitHub's hourly limit for your network was reached."
		info.RetryAt = limit.reset.UnixMilli()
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

var installing sync.Mutex

// installUpdate downloads this platform's package from the newest release and installs it.
// Desktop apps then quit and reopen as the new version; Android asks Java to show its installer.
func (g *headsetGroup) installUpdate() error {
	if !installing.TryLock() {
		return errors.New("the update is already downloading")
	}
	defer installing.Unlock()
	info := g.updateInfo(false)
	if info.Latest == "" {
		return errors.New("no update is available")
	}
	path, err := downloadUpdate("v" + info.Latest)
	if err != nil {
		return err
	}
	restart, err := applyUpdate(path)
	if err != nil || restart == nil {
		return err
	}
	go func() {
		time.Sleep(300 * time.Millisecond) // let the dashboard hear that the update started
		prepareShutdown()
		if err := restart(); err != nil {
			log.Print("couldn't reopen after the update: ", err)
		}
		os.Exit(0)
	}()
	return nil
}

// updateAsset is the end of this platform's package name; build.sh names the packages.
func updateAsset() string {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	switch runtime.GOOS {
	case "windows":
		return "-" + arch + ".exe"
	case "darwin":
		return "-macos-" + arch + ".zip"
	case "android":
		return "-android.apk"
	}
	return "_" + runtime.GOARCH + ".deb"
}

// downloadUpdate saves the release's package for this platform, checked against GitHub's digest.
func downloadUpdate(tag string) (string, error) {
	list, _ := releases(false)
	i := slices.IndexFunc(list, func(r release) bool { return r.Tag == tag })
	if i < 0 {
		return "", errors.New("couldn't find the update; check for updates again")
	}
	assets := list[i].Assets
	j := slices.IndexFunc(assets, func(a asset) bool { return strings.HasSuffix(a.Name, updateAsset()) })
	if j < 0 {
		return "", errors.New("this release has no package for your device")
	}
	a := assets[j]
	want, ok := strings.CutPrefix(a.Digest, "sha256:")
	if !ok {
		return "", errors.New("this release's package has no checksum")
	}
	dir := filepath.Join(cmp.Or(configDir, os.TempDir()), appID+"-update")
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Get(a.URL)
	if err != nil {
		return "", fmt.Errorf("couldn't download the update: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("couldn't download the update: GitHub answered %s", resp.Status)
	}
	path := filepath.Join(dir, filepath.Base(a.Name))
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, sum), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("couldn't download the update: %w", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		os.Remove(path)
		return "", errors.New("the downloaded update was damaged; try again")
	}
	return path, nil
}
