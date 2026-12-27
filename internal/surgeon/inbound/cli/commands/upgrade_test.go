package commands

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/datapointchris/goselfupdate"
)

func TestNewPinnedSourceRejectsEmptyTag(t *testing.T) {
	if _, err := newPinnedSource("JLugagne", "go-surgeon", "   "); err == nil {
		t.Fatal("expected an error for an empty tag")
	}
}

func TestPinnedSourceLatestRelease(t *testing.T) {
	var base string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/JLugagne/go-surgeon/releases/tags/v1.2.7" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"tag_name":"v1.2.7","assets":[{"name":"go-surgeon_linux_amd64.tar.gz","browser_download_url":%q,"size":42}]}`, base+"/asset")
	}))
	defer server.Close()
	base = server.URL
	t.Setenv("GITHUB_API_URL", server.URL)

	src, err := newPinnedSource("JLugagne", "go-surgeon", "v1.2.7")
	if err != nil {
		t.Fatalf("newPinnedSource: %v", err)
	}
	release, err := src.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if release.Tag != "v1.2.7" {
		t.Fatalf("tag = %q, want v1.2.7", release.Tag)
	}
	if len(release.Assets) != 1 || release.Assets[0].Name != "go-surgeon_linux_amd64.tar.gz" {
		t.Fatalf("unexpected assets: %+v", release.Assets)
	}
	if release.Assets[0].URL != base+"/asset" {
		t.Fatalf("asset URL = %q, want %q", release.Assets[0].URL, base+"/asset")
	}
}

func TestPinnedSourceAddsVPrefix(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/repos/JLugagne/go-surgeon/releases/tags/v1.2.7" {
			_, _ = w.Write([]byte(`{"tag_name":"v1.2.7"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)

	src, err := newPinnedSource("JLugagne", "go-surgeon", "1.2.7")
	if err != nil {
		t.Fatalf("newPinnedSource: %v", err)
	}
	release, err := src.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if release.Tag != "v1.2.7" {
		t.Fatalf("tag = %q, want v1.2.7", release.Tag)
	}
	want := []string{
		"/repos/JLugagne/go-surgeon/releases/tags/1.2.7",
		"/repos/JLugagne/go-surgeon/releases/tags/v1.2.7",
	}
	if len(paths) != len(want) {
		t.Fatalf("requested paths = %v, want %v", paths, want)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("paths = %v, want %v", paths, want)
		}
	}
}

func TestPinnedSourceDownload(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/asset" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("binary-bytes"))
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)
	t.Setenv("GITHUB_TOKEN", "secret-token")

	src, err := newPinnedSource("JLugagne", "go-surgeon", "v1.2.7")
	if err != nil {
		t.Fatalf("newPinnedSource: %v", err)
	}
	data, err := src.Download(context.Background(), goselfupdate.Asset{Name: "go-surgeon_linux_amd64.tar.gz", URL: server.URL + "/asset"})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if string(data) != "binary-bytes" {
		t.Fatalf("data = %q, want binary-bytes", data)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("Authorization = %q, want Bearer token for trusted API host", gotAuth)
	}
}

func TestPinnedSourceDownloadDoesNotSendTokenToUntrustedHost(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer apiServer.Close()

	var gotAuth string
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/asset" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("binary-bytes"))
	}))
	defer assetServer.Close()
	t.Setenv("GITHUB_API_URL", apiServer.URL)
	t.Setenv("GITHUB_TOKEN", "secret-token")

	src, err := newPinnedSource("JLugagne", "go-surgeon", "v1.2.7")
	if err != nil {
		t.Fatalf("newPinnedSource: %v", err)
	}
	data, err := src.Download(context.Background(), goselfupdate.Asset{
		Name: "go-surgeon_linux_amd64.tar.gz",
		URL:  assetServer.URL + "/asset",
	})
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if string(data) != "binary-bytes" {
		t.Fatalf("data = %q, want binary-bytes", data)
	}
	if gotAuth != "" {
		t.Fatalf("Authorization header leaked to untrusted host: %q", gotAuth)
	}
}

func TestPinnedSourceDownloadRejectsOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789abcdefX"))
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)

	src, err := newPinnedSource("JLugagne", "go-surgeon", "v1.2.7")
	if err != nil {
		t.Fatalf("newPinnedSource: %v", err)
	}
	src.maxDownloadBytes = 16
	if _, err := src.Download(context.Background(), goselfupdate.Asset{Name: "asset", URL: server.URL + "/asset"}); err == nil {
		t.Fatal("expected oversized download to be rejected")
	}
}

func TestTrustedDownloadHost(t *testing.T) {
	cases := []struct {
		name     string
		apiBase  string
		assetURL string
		want     bool
	}{
		{"api host", "https://api.github.com", "https://api.github.com/repos/x/y/assets/1", true},
		{"github.com", "https://api.github.com", "https://github.com/o/r/releases/download/v1/a.tar.gz", true},
		{"custom api host", "https://ghe.example.com/api", "https://ghe.example.com/assets/a.tar.gz", true},
		{"foreign host", "https://api.github.com", "https://evil.example.com/a.tar.gz", false},
		{"spoofed github suffix", "https://api.github.com", "https://github.com.evil.example.com/a.tar.gz", false},
		{"non-http scheme", "https://api.github.com", "file:///tmp/a.tar.gz", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trustedDownloadHost(tc.apiBase, tc.assetURL); got != tc.want {
				t.Fatalf("trustedDownloadHost(%q, %q) = %v, want %v", tc.apiBase, tc.assetURL, got, tc.want)
			}
		})
	}
}

func TestRunPinnedUpgradeCheckOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/JLugagne/go-surgeon/releases/tags/v1.2.7" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"v1.2.7"}`))
	}))
	defer server.Close()
	t.Setenv("GITHUB_API_URL", server.URL)

	if err := runPinnedUpgrade(context.Background(), "1.2.6", "v1.2.7", true, goselfupdate.Config{}); err != nil {
		t.Fatalf("runPinnedUpgrade: %v", err)
	}
}
