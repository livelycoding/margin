// Package bootstrap installs upstream assets without Python or pip.
package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const ModelBaseURL = "https://github.com/thewh1teagle/kokoro-onnx/releases/download/model-files-v1.1/"

var Models = map[string]string{
	"kokoro-v1.0.onnx": "beb0d1848dee9a49da392cc3df26958d46cfa35d321edf434f52949153f0df3a",
	"voices-v1.0.bin":  "bca610b8308e8d99f32e6fe4197e7ec01679264efed0cac9140fe9c29f1fbf7d",
}
var allowedHosts = map[string]bool{"github.com": true, "release-assets.githubusercontent.com": true, "objects.githubusercontent.com": true, "github-releases.githubusercontent.com": true, "api.nuget.org": true}

func Digest(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	hash := sha256.New()
	if _, e = io.Copy(hash, f); e != nil {
		return "", e
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
func validAssetURL(r *http.Request) bool {
	return r.URL.Scheme == "https" && allowedHosts[r.URL.Hostname()] && r.URL.User == nil && (r.URL.Port() == "" || r.URL.Port() == "443")
}
func assetClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !validAssetURL(req) {
			return errors.New("asset download redirected outside trusted HTTPS release hosts")
		}
		return nil
	}}
}
func DownloadVerified(ctx context.Context, address, target, expected string, maximum int64) error {
	if actual, e := Digest(target); e == nil && actual == expected {
		return nil
	}
	return downloadAsset(ctx, address, target, expected, maximum)
}

// downloadPinned reuses a completed download. Its caller must use a cache path
// specific to the pinned version
func downloadPinned(ctx context.Context, address, target string, maximum int64) error {
	if info, err := os.Lstat(target); err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maximum {
		return nil
	}
	return downloadAsset(ctx, address, target, "", maximum)
}

// An empty expected digest selects a version-pinned download without hashing.
func downloadAsset(ctx context.Context, address, target, expected string, maximum int64) (err error) {
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	req, e := http.NewRequestWithContext(ctx, "GET", address, nil)
	if e != nil {
		return e
	}
	if !validAssetURL(req) {
		return errors.New("invalid asset URL")
	}
	// Report the original public source, not a signed redirect URL.
	source := req.URL.Scheme + "://" + req.URL.Host + req.URL.EscapedPath()
	defer func() {
		if err != nil {
			err = fmt.Errorf("download %s: %w", source, err)
		}
	}()
	req.Header.Set("User-Agent", "Margin/2.0")
	log.Printf("Downloading %s from %s", filepath.Base(target), source)
	response, e := assetClient().Do(req)
	if e != nil {
		var urlErr *url.Error
		if errors.As(e, &urlErr) {
			// Redirect URLs can contain temporary signed credentials.
			return urlErr.Err
		}
		return e
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("asset server returned HTTP %d", response.StatusCode)
	}
	f, e := os.CreateTemp(filepath.Dir(target), ".download-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	defer f.Close()
	var h hash.Hash
	var destination io.Writer = f
	if expected != "" {
		h = sha256.New()
		destination = io.MultiWriter(f, h)
	}
	n, e := io.Copy(destination, io.LimitReader(response.Body, maximum+1))
	if e != nil {
		return e
	}
	if n > maximum {
		return errors.New("asset download exceeded size limit")
	}
	if h != nil && hex.EncodeToString(h.Sum(nil)) != expected {
		return fmt.Errorf("checksum mismatch for %s; download was not installed", filepath.Base(target))
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(tmp, target)
}
func EnsureModels(ctx context.Context, dir string) error {
	for _, name := range []string{"kokoro-v1.0.onnx", "voices-v1.0.bin"} {
		if e := DownloadVerified(ctx, ModelBaseURL+name, filepath.Join(dir, name), Models[name], 1024*1024*1024); e != nil {
			return e
		}
		log.Printf("Verified %s", name)
	}
	return nil
}

// VerifyPronunciation checks the seven bundled assets against pinned provenance.
func VerifyPronunciation(dir string) error {
	data, e := os.ReadFile(filepath.Join(dir, "PROVENANCE.json"))
	if e != nil {
		return e
	}
	var document map[string]json.RawMessage
	if e = json.Unmarshal(data, &document); e != nil {
		return e
	}
	var entries map[string]struct {
		SHA256 string `json:"sha256"`
		Bytes  int64  `json:"bytes"`
	}
	if e = json.Unmarshal(document["artifacts"], &entries); e != nil {
		return e
	}
	expected := []string{"g2p-us.onnx", "g2p-us.json", "g2p-gb.onnx", "g2p-gb.json", "lexicon-us-en.txt.gz", "lexicon-gb-en.txt.gz", "tokens.txt"}
	for _, name := range expected {
		entry, ok := entries[name]
		if !ok {
			return fmt.Errorf("missing asset provenance: %s", name)
		}
		file := filepath.Join(dir, name)
		sum, e := Digest(file)
		if e != nil || sum != entry.SHA256 {
			return fmt.Errorf("pronunciation asset missing or failed checksum: %s", name)
		}
		info, e := os.Stat(file)
		if e != nil || info.Size() != entry.Bytes {
			return fmt.Errorf("pronunciation asset size mismatch: %s", name)
		}
	}
	return nil
}
