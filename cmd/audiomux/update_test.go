package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	ordered := []string{"0.9.9", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-rc.2", "1.0.0-rc.10", "1.0.0", "1.0.1", "1.10.0", "2.0.0-rc.1"}
	for i, a := range ordered {
		for j, b := range ordered {
			if got, want := compareVersions(a, b), min(max(i-j, -1), 1); got != want {
				t.Errorf("compareVersions(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
	for _, bad := range []string{"dev", "1.0", "1.0.0.0", "1.0.0-", "v1.0.0", "1.-1.0", "1.+1.0"} {
		if _, _, ok := parseVersion(bad); ok {
			t.Errorf("parseVersion accepted %q", bad)
		}
	}
}

func TestNewestReleasePerChannel(t *testing.T) {
	list := []release{{"latest", true, nil}, {"v1.2.0", true, nil}, {"v1.1.0-rc.1", true, nil}, {"v1.0.0", false, nil}, {"v1.0.0-rc.1", true, nil}, {"nightly-2", false, nil}, {"v0.9.0", false, nil}}
	if got := newestRelease(list, false); got != "v1.0.0" {
		t.Errorf("stable channel picked %q", got)
	}
	if got := newestRelease(list, true); got != "v1.2.0" {
		t.Errorf("preview channel picked %q", got)
	}
	if got := newestRelease([]release{{"latest", true, nil}}, true); got != "" {
		t.Errorf("picked the rolling build %q", got)
	}
}

func TestUpdateCheckAndChannel(t *testing.T) {
	oldDir, oldVersion, oldAPI := configDir, version, releasesAPI
	configDir, version = t.TempDir(), "1.0.0"
	var calls atomic.Int32
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte(`[{"tag_name":"latest","prerelease":true},{"tag_name":"v1.1.0-rc.1","prerelease":true},{"tag_name":"v1.0.0"}]`))
	}))
	releasesAPI = gh.URL
	resetCache := func() { releaseCache.list, releaseCache.next, releaseCache.err = nil, time.Time{}, nil }
	resetCache()
	t.Cleanup(func() {
		gh.Close()
		configDir, version, releasesAPI = oldDir, oldVersion, oldAPI
		resetCache()
	})

	srv := handler(newHeadset("", false))
	check := func(want updateInfo) {
		t.Helper()
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/update", nil))
		var got updateInfo
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != want {
			t.Fatalf("got %s, want %+v", w.Body, want)
		}
	}
	post := func(a cmdArgs) int {
		t.Helper()
		body, _ := json.Marshal(a)
		r := httptest.NewRequest("POST", "http://127.0.0.1/api/command", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w.Code
	}

	check(updateInfo{Version: "1.0.0", Channel: "stable"})
	if post(cmdArgs{Action: "update_channel", Channel: "nightly"}) != 400 {
		t.Fatal("accepted an unknown channel")
	}
	if post(cmdArgs{Action: "update_channel", Channel: "preview"}) != 200 {
		t.Fatal("couldn't choose the preview channel")
	}
	check(updateInfo{Version: "1.0.0", Channel: "preview", Latest: "1.1.0-rc.1"})
	if calls.Load() != 1 {
		t.Fatalf("asked GitHub %d times, want 1 cached answer", calls.Load())
	}
	srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://127.0.0.1/api/update?check", nil))
	if calls.Load() != 2 {
		t.Fatalf("Check now asked GitHub %d times in total, want 2", calls.Load())
	}
	post(cmdArgs{Action: "theme", Theme: "dark"})
	if c := loadConfig(); c.UpdateChannel != "preview" || c.Theme != "dark" {
		t.Fatalf("saved channel %q, theme %q", c.UpdateChannel, c.Theme)
	}

	version = "dev"
	check(updateInfo{Version: "dev", Channel: "preview"})
}

func TestUpdateCheckReportsRateLimit(t *testing.T) {
	oldVersion, oldAPI := version, releasesAPI
	version = "1.0.0"
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1797347408")
		w.WriteHeader(http.StatusForbidden)
	}))
	releasesAPI = gh.URL
	t.Cleanup(func() {
		gh.Close()
		version, releasesAPI = oldVersion, oldAPI
		releaseCache.list, releaseCache.next, releaseCache.err = nil, time.Time{}, nil
	})

	got := checkUpdate("stable", true)
	if !strings.Contains(got.Error, "limit") || got.RetryAt != 1797347408000 {
		t.Fatalf("got %+v", got)
	}
}

func TestDownloadUpdateChecksDigest(t *testing.T) {
	oldDir, oldAPI := configDir, releasesAPI
	configDir = t.TempDir()
	pkg := []byte("new build")
	sum := sha256.Sum256(pkg)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pkg" {
			w.Write(pkg)
			return
		}
		json.NewEncoder(w).Encode([]release{
			{Tag: "v1.1.0", Assets: []asset{{Name: "audiomux-other.bin", URL: srv.URL + "/wrong"}, {Name: "audiomux-1.1.0" + updateAsset(), URL: srv.URL + "/pkg", Digest: digest}}},
			{Tag: "v1.2.0", Assets: []asset{{Name: "audiomux-1.2.0" + updateAsset(), URL: srv.URL + "/pkg", Digest: "sha256:00"}}},
		})
	}))
	releasesAPI = srv.URL
	releaseCache.next = time.Time{}
	t.Cleanup(func() {
		srv.Close()
		configDir, releasesAPI, releaseCache.list, releaseCache.next = oldDir, oldAPI, nil, time.Time{}
	})

	path, err := downloadUpdate("v1.1.0")
	if got, _ := os.ReadFile(path); err != nil || !bytes.Equal(got, pkg) {
		t.Fatalf("downloaded %q, %v", got, err)
	}
	if _, err := downloadUpdate("v1.2.0"); err == nil {
		t.Fatal("installed a package that didn't match its digest")
	}
}

func TestPrereleaseBuildsDefaultToPreview(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	for v, want := range map[string]string{"1.0.0-rc.1": "preview", "1.0.0": "stable", "dev": "stable"} {
		version = v
		if got := updateChannel(""); got != want {
			t.Errorf("version %s defaults to %s, want %s", v, got, want)
		}
	}
	if updateChannel("stable") != "stable" {
		t.Error("a saved channel didn't win")
	}
}
