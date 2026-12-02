package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCacheRequiresExactDigest(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "model")
	body := []byte("verified model bytes")
	sum := sha256.Sum256(body)
	expected := hex.EncodeToString(sum[:])
	if e := os.WriteFile(file, body, 0600); e != nil {
		t.Fatal(e)
	}
	if e := DownloadVerified(context.Background(), "not a URL", file, expected, 100); e != nil {
		t.Fatal("valid cache should need no network", e)
	}
	_ = os.WriteFile(file, []byte("changed"), 0600)
	if e := DownloadVerified(context.Background(), "not a URL", file, expected, 100); e == nil {
		t.Fatal("bad cache was trusted")
	}
}
func TestReleaseURLRestrictions(t *testing.T) {
	for _, address := range []string{"http://github.com/model", "https://evil.example/model", "https://user:pass@github.com/model", "https://github.com:8080/model", "http://api.nuget.org/package", "https://user:pass@api.nuget.org/package", "https://api.nuget.org:8443/package", "https://api.nuget.org.example/package", "https://nuget.org/package"} {
		r, e := http.NewRequest("GET", address, nil)
		if e == nil && validAssetURL(r) {
			t.Fatal("accepted", address)
		}
	}
	for _, host := range []string{"github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com", "api.nuget.org", "api.nuget.org:443"} {
		r, _ := http.NewRequest("GET", "https://"+host+"/model", nil)
		if !validAssetURL(r) {
			t.Fatal(host)
		}
	}
}

type assetTestTransport func(*http.Request) (*http.Response, error)

func (f assetTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func mockAssetResponse(t *testing.T, status int, body string) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = assetTestTransport(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestDownloadHTTPFailureIncludesPublicSourceAndStatus(t *testing.T) {
	mockAssetResponse(t, http.StatusNotFound, "missing package")
	source := "https://api.nuget.org/v3-flatcontainer/example/runtime.nupkg"
	target := filepath.Join(t.TempDir(), "upstream.nupkg")
	err := DownloadVerified(context.Background(), source+"?debug=discarded-query", target, strings.Repeat("0", 64), 100)
	if err == nil || !strings.Contains(err.Error(), source) || !strings.Contains(err.Error(), "HTTP 404") || strings.Contains(err.Error(), "discarded-query") {
		t.Fatalf("missing or unsafe download error context: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("HTTP failure installed a package: %v", err)
	}
}

func TestDownloadVerificationFailureDoesNotInstallOrOverwrite(t *testing.T) {
	body := "new package bytes"
	digest := sha256.Sum256([]byte(body))
	for _, existing := range []bool{false, true} {
		for _, kind := range []string{"checksum", "size limit"} {
			name := kind + "/new file"
			if existing {
				name = kind + "/existing file"
			}
			t.Run(name, func(t *testing.T) {
				mockAssetResponse(t, http.StatusOK, body)
				dir := t.TempDir()
				target := filepath.Join(dir, "upstream.nupkg")
				if existing {
					if err := os.WriteFile(target, []byte("previous package"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				expected, maximum := hex.EncodeToString(digest[:]), int64(len(body))
				if kind == "checksum" {
					expected = strings.Repeat("0", 64)
				} else {
					maximum--
				}
				err := DownloadVerified(context.Background(), runtimePackageURL, target, expected, maximum)
				if err == nil || !strings.Contains(err.Error(), kind) {
					t.Fatalf("verification failure not reported: %v", err)
				}
				got, readErr := os.ReadFile(target)
				if existing && (readErr != nil || string(got) != "previous package") {
					t.Fatalf("unverified bytes overwrote existing package: %q, %v", got, readErr)
				}
				if !existing && !os.IsNotExist(readErr) {
					t.Fatalf("unverified package was installed: %v", readErr)
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if entry.Name() != "upstream.nupkg" {
						t.Errorf("download left temporary file %q", entry.Name())
					}
				}
			})
		}
	}
}

func TestPinnedDownloadInstallsAndReusesBytesWithoutDigest(t *testing.T) {
	body := "package bytes with no expected hash"
	mockAssetResponse(t, http.StatusOK, body)
	target := filepath.Join(t.TempDir(), "upstream.nupkg")
	if err := downloadPinned(context.Background(), runtimePackageURL, target, int64(len(body))); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != body {
		t.Fatalf("pinned package not installed: %q, %v", got, err)
	}
	mockAssetResponse(t, http.StatusNotFound, "cached files should not need the network")
	if err := downloadPinned(context.Background(), runtimePackageURL, target, int64(len(body))); err != nil {
		t.Fatal("cached pinned download was not reused:", err)
	}
}

func TestRedirectTransportFailureKeepsCauseWithoutSignedURL(t *testing.T) {
	previous := http.DefaultTransport
	failure := errors.New("connection interrupted")
	calls := 0
	http.DefaultTransport = assetTestTransport(func(request *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://api.nuget.org/download?token=redirection-query"}}, Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
		}
		return nil, failure
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	target := filepath.Join(t.TempDir(), "upstream.nupkg")
	err := downloadPinned(context.Background(), runtimePackageURL, target, 100)
	if calls != 2 || !errors.Is(err, failure) || !strings.Contains(err.Error(), runtimePackageURL) || strings.Contains(err.Error(), "redirection-query") {
		t.Fatalf("redirect error leaked URL or lost source/cause: %v (requests %d)", err, calls)
	}
}
func TestPronunciationVerificationChecksEveryAsset(t *testing.T) {
	dir := t.TempDir()
	names := []string{"g2p-us.onnx", "g2p-us.json", "g2p-gb.onnx", "g2p-gb.json", "lexicon-us-en.txt.gz", "lexicon-gb-en.txt.gz", "tokens.txt"}
	assets := map[string]any{}
	for _, name := range names {
		body := []byte(name)
		sum := sha256.Sum256(body)
		assets[name] = map[string]any{"bytes": len(body), "sha256": hex.EncodeToString(sum[:])}
		_ = os.WriteFile(filepath.Join(dir, name), body, 0600)
	}
	manifest, _ := json.Marshal(map[string]any{"artifacts": assets})
	_ = os.WriteFile(filepath.Join(dir, "PROVENANCE.json"), manifest, 0600)
	if e := VerifyPronunciation(dir); e != nil {
		t.Fatal(e)
	}
	_ = os.WriteFile(filepath.Join(dir, "tokens.txt"), []byte("changed"), 0600)
	if e := VerifyPronunciation(dir); e == nil {
		t.Fatal("corrupt vocabulary accepted")
	}
}
