package bootstrap

import (
	"archive/zip"
	"bytes"
	"context"
	"hash/crc32"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestEnsureRuntimeDownloadsPinnedVersionWithoutDigest(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("automatic runtime setup only supports Linux amd64 and arm64")
	}
	packageBytes, err := os.ReadFile(writeRuntimeZip(t, runtimeMembers()))
	if err != nil {
		t.Fatal(err)
	}
	previous := http.DefaultTransport
	requests := 0
	http.DefaultTransport = assetTestTransport(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.String() != runtimePackageURL {
			t.Fatalf("unexpected package URL: %s", request.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(packageBytes)), Request: request}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	destination := t.TempDir()
	// Old, unversioned packages must not satisfy this version's cache lookup.
	if err := os.WriteFile(filepath.Join(destination, "upstream.nupkg"), []byte("older package"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRuntime(context.Background(), destination); err != nil {
		t.Fatal("runtime setup unexpectedly required a package digest:", err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "onnxruntime-"+ORTVersion+".nupkg"))
	if err != nil || !bytes.Equal(got, packageBytes) {
		t.Fatalf("pinned package missing from versioned cache: %v", err)
	}
	if _, err := os.Stat(RuntimeLibrary(destination)); err != nil {
		t.Fatal("runtime library not installed:", err)
	}
	if err := EnsureRuntime(context.Background(), destination); err != nil {
		t.Fatal("cached setup failed:", err)
	}
	if requests != 1 {
		t.Fatalf("expected one download across two setup calls, got %d", requests)
	}
}

type runtimeTestMember struct {
	header zip.FileHeader
	body   []byte
}

func runtimeMember(name, body string) runtimeTestMember {
	data := []byte(body)
	header := zip.FileHeader{Name: name, Method: zip.Store, CRC32: crc32.ChecksumIEEE(data), CompressedSize64: uint64(len(data)), UncompressedSize64: uint64(len(data))}
	header.SetMode(0644)
	return runtimeTestMember{header: header, body: data}
}

func runtimeMembers() []runtimeTestMember {
	return []runtimeTestMember{
		runtimeMember("runtimes/linux-x64/native/libonnxruntime.so", "x64 runtime"),
		runtimeMember("runtimes/linux-x64/native/libonnxruntime_providers_shared.so", "x64 providers"),
		runtimeMember("runtimes/linux-arm64/native/libonnxruntime.so", "arm64 runtime"),
		runtimeMember("runtimes/linux-arm64/native/libonnxruntime_providers_shared.so", "arm64 providers"),
		runtimeMember("LICENSE", "Runtime license\r\n"),
		runtimeMember("ThirdPartyNotices.txt", "Third party notices\r\n"),
	}
}

func writeRuntimeZip(t *testing.T, members []runtimeTestMember) string {
	t.Helper()
	var contents bytes.Buffer
	w := zip.NewWriter(&contents)
	for _, member := range members {
		entry, err := w.CreateRaw(&member.header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(member.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "runtime.nupkg")
	if err := os.WriteFile(archive, contents.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return archive
}

func runtimeFiles(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			paths = append(paths, relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	return paths
}

func TestRuntimePackageSelectsOnlyMatchingLibrariesAndNotices(t *testing.T) {
	for _, architecture := range []string{"amd64", "arm64"} {
		t.Run(architecture, func(t *testing.T) {
			root := t.TempDir()
			destination := filepath.Join(root, "runtime")
			members := append(runtimeMembers(),
				runtimeMember("../escaped", "must not be installed"),
				runtimeMember(filepath.Join(root, "absolute"), "must not be installed"),
				runtimeMember("runtimes/linux-x64/native/../../escaped", "must not be installed"),
				runtimeMember("runtimes/linux-x64/native/extra-library.so", "not a required library"),
				runtimeMember("runtimes/win-x64/native/onnxruntime.dll", "another platform"),
				runtimeMember("lib/net8.0/Microsoft.ML.OnnxRuntime.dll", "managed assembly"),
			)
			if err := extractRuntimePackage(writeRuntimeZip(t, members), destination, architecture); err != nil {
				t.Fatal(err)
			}
			prefix := map[string]string{"amd64": "x64", "arm64": "arm64"}[architecture]
			want := map[string]string{
				filepath.Join("lib", "libonnxruntime.so."+ORTVersion):      prefix + " runtime",
				filepath.Join("lib", "libonnxruntime_providers_shared.so"): prefix + " providers",
				"LICENSE": "Runtime license\r\n", "ThirdPartyNotices.txt": "Third party notices\r\n",
			}
			var wantPaths []string
			for relative, content := range want {
				path := filepath.Join(destination, relative)
				body, err := os.ReadFile(path)
				if err != nil || string(body) != content {
					t.Fatalf("%s: got %q, %v; want %q", relative, body, err, content)
				}
				info, err := os.Stat(path)
				if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0644 {
					t.Fatalf("installed file has wrong mode: %s: %v, %v", relative, info, err)
				}
				wantPaths = append(wantPaths, filepath.Join("runtime", relative))
			}
			sort.Strings(wantPaths)
			if got := runtimeFiles(t, root); !reflect.DeepEqual(got, wantPaths) {
				t.Fatalf("unexpected installed paths: %v; want %v", got, wantPaths)
			}
		})
	}
}

func TestRuntimePackageRejectsInvalidMembersBeforeReplacingFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]runtimeTestMember) []runtimeTestMember
	}{
		{"missing notices", func(m []runtimeTestMember) []runtimeTestMember { return m[:len(m)-1] }},
		{"noncanonical library path", func(m []runtimeTestMember) []runtimeTestMember {
			m[0].header.Name = "runtimes/linux-x64/native/../native/libonnxruntime.so"
			return m
		}},
		{"duplicate library", func(m []runtimeTestMember) []runtimeTestMember { return append(m, m[0]) }},
		{"symlink", func(m []runtimeTestMember) []runtimeTestMember { m[0].header.SetMode(os.ModeSymlink | 0777); return m }},
		{"directory", func(m []runtimeTestMember) []runtimeTestMember { m[0].header.SetMode(os.ModeDir | 0755); return m }},
		{"empty member", func(m []runtimeTestMember) []runtimeTestMember { m[0].header.UncompressedSize64 = 0; return m }},
		{"oversized member", func(m []runtimeTestMember) []runtimeTestMember {
			m[0].header.UncompressedSize64 = 128*1024*1024 + 1
			return m
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destination := t.TempDir()
			oldLibrary := RuntimeLibrary(destination)
			if err := os.MkdirAll(filepath.Dir(oldLibrary), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(oldLibrary, []byte("installed runtime"), 0644); err != nil {
				t.Fatal(err)
			}
			err := extractRuntimePackage(writeRuntimeZip(t, tc.change(runtimeMembers())), destination, "amd64")
			if err == nil {
				t.Fatal("invalid package accepted")
			}
			body, readErr := os.ReadFile(oldLibrary)
			if readErr != nil || string(body) != "installed runtime" {
				t.Fatalf("invalid package changed existing runtime: %q, %v", body, readErr)
			}
			if got := runtimeFiles(t, destination); !reflect.DeepEqual(got, []string{filepath.Join("lib", "libonnxruntime.so."+ORTVersion)}) {
				t.Fatalf("invalid package left files behind: %v", got)
			}
		})
	}
}

func TestRuntimePackageChecksCRCBeforeReplacingLibrary(t *testing.T) {
	destination := t.TempDir()
	library := RuntimeLibrary(destination)
	if err := os.MkdirAll(filepath.Dir(library), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(library, []byte("installed runtime"), 0644); err != nil {
		t.Fatal(err)
	}
	members := runtimeMembers()
	members[0].header.CRC32 ^= 1
	err := extractRuntimePackage(writeRuntimeZip(t, members), destination, "amd64")
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("bad ZIP checksum accepted: %v", err)
	}
	body, err := os.ReadFile(library)
	if err != nil || string(body) != "installed runtime" {
		t.Fatalf("corrupt library replaced the installed file: %q, %v", body, err)
	}
	if got := runtimeFiles(t, destination); len(got) != 1 || got[0] != filepath.Join("lib", "libonnxruntime.so."+ORTVersion) {
		t.Fatalf("corrupt extraction left temporary files behind: %v", got)
	}
}

func TestRuntimePackageRejectsUnsupportedArchitecture(t *testing.T) {
	destination := t.TempDir()
	if err := extractRuntimePackage(writeRuntimeZip(t, runtimeMembers()), destination, "386"); err == nil {
		t.Fatal("unsupported architecture accepted")
	}
	if got := runtimeFiles(t, destination); len(got) != 0 {
		t.Fatalf("unsupported architecture installed files: %v", got)
	}
}
