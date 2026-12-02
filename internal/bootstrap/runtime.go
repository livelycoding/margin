package bootstrap

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

const ORTVersion = "1.31.1"

// Microsoft's NuGet distribution contains the same Linux libraries as the
// unavailable GitHub release archive. The URL and cache name pin the version.
const runtimePackageURL = "https://api.nuget.org/v3-flatcontainer/microsoft.ml.onnxruntime/" + ORTVersion + "/microsoft.ml.onnxruntime." + ORTVersion + ".nupkg"
const runtimePackageName = "onnxruntime-" + ORTVersion + ".nupkg"

func RuntimeLibrary(dir string) string {
	return filepath.Join(dir, "lib", "libonnxruntime.so."+ORTVersion)
}

func EnsureRuntime(ctx context.Context, dir string) error {
	if runtime.GOOS != "linux" {
		return errors.New("automatic ONNX Runtime setup currently supports Linux only; supply --ort-library for another platform")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return errors.New("automatic ONNX Runtime setup supports Linux amd64 and arm64")
	}
	archive := filepath.Join(dir, runtimePackageName)
	if err := downloadPinned(ctx, runtimePackageURL, archive, 192*1024*1024); err != nil {
		return err
	}
	return extractRuntimePackage(archive, dir, runtime.GOARCH)
}

func extractRuntimePackage(archive, dir, architecture string) error {
	platform := map[string]string{"amd64": "linux-x64", "arm64": "linux-arm64"}[architecture]
	if platform == "" {
		return errors.New("unsupported runtime architecture")
	}
	prefix := "runtimes/" + platform + "/native/"
	// Every output path is fixed here, never constructed from an archive path.
	members := []struct{ source, target string }{
		{prefix + "libonnxruntime.so", filepath.Join("lib", "libonnxruntime.so."+ORTVersion)},
		{prefix + "libonnxruntime_providers_shared.so", filepath.Join("lib", "libonnxruntime_providers_shared.so")},
		{"LICENSE", "LICENSE"},
		{"ThirdPartyNotices.txt", "ThirdPartyNotices.txt"},
	}
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("open runtime package: %w", err)
	}
	defer zr.Close()
	selected := make(map[string]*zip.File, len(members))
	// Validate all required members before writing anything. Ignore other
	// platforms, .NET assemblies, headers, and packaging metadata entirely.
	for _, entry := range zr.File {
		for _, member := range members {
			if entry.Name != member.source {
				continue
			}
			if selected[entry.Name] != nil || !entry.Mode().IsRegular() || entry.UncompressedSize64 == 0 || entry.UncompressedSize64 > 128*1024*1024 {
				return fmt.Errorf("invalid runtime package member: %s", entry.Name)
			}
			selected[entry.Name] = entry
		}
	}
	for _, member := range members {
		if selected[member.source] == nil {
			return fmt.Errorf("runtime package is missing %s", member.source)
		}
	}
	for _, member := range members {
		if err := installRuntimeMember(selected[member.source], filepath.Join(dir, member.target)); err != nil {
			return fmt.Errorf("extract runtime member %s: %w", member.source, err)
		}
	}
	return nil
}

func installRuntimeMember(entry *zip.File, target string) error {
	reader, err := entry.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".extract-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	defer f.Close()
	// Read through EOF to check the ZIP CRC, with a bound even for malformed ZIPs.
	n, err := io.Copy(f, io.LimitReader(reader, int64(entry.UncompressedSize64)+1))
	if err != nil {
		return err
	}
	if uint64(n) != entry.UncompressedSize64 {
		return errors.New("runtime member size mismatch")
	}
	if err := f.Chmod(0644); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
