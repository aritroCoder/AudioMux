package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	list := []release{{"latest", true}, {"v1.2.0", true}, {"v1.1.0-rc.1", true}, {"v1.0.0", false}, {"v1.0.0-rc.1", true}, {"nightly-2", false}, {"v0.9.0", false}}
	if got := newestRelease(list, false); got != "v1.0.0" {
		t.Errorf("stable channel picked %q", got)
	}
	if got := newestRelease(list, true); got != "v1.2.0" {
		t.Errorf("preview channel picked %q", got)
	}
	if got := newestRelease([]release{{"latest", true}}, true); got != "" {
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
	check(updateInfo{Version: "1.0.0", Channel: "preview", Latest: "1.1.0-rc.1", URL: releasesPage + "v1.1.0-rc.1"})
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
