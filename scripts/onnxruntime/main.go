// Command onnxruntime fetches ONNX Runtime's shared library for every platform a release of nebu-hear is built for,
// from the wheels of its package on PyPI, each pinned by its SHA-256. A release's archives take what it writes under
// build/onnxruntime/<os>_<arch>, so an install of nebu-hear keeps the library beside its server.
package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"time"
)

const (
	// Where PyPI serves a wheel from, by the path its JSON API names for the file.
	packages = "https://files.pythonhosted.org/packages/"
	// What a platform with no published library is given in the library's place.
	absent = "No ONNX Runtime library is published for this platform.\n" +
		"Install ONNX Runtime 1.23 or later from the system's packages. nebu-hear finds it under /usr/local/lib,\n" +
		"or takes its path as --library, the library param of a launch.\n"
)

// One platform's library: the wheel that carries it, the wheel's SHA-256, the library's name under onnxruntime/capi
// in the wheel, and the name nebu-hear looks for beside its server. A platform without a wheel has none published.
type target struct {
	platform, wheel, sum, member, library string
}

// To move to another version, take each wheel's path and SHA-256 from https://pypi.org/pypi/onnxruntime/<version>/json.
// The library is the same in the wheel of every Python. macOS on Intel has had no wheel since 1.23.2, and FreeBSD
// never had one.
var targets = []target{
	{"linux_amd64", "a3/81/55845186c20cba59f614991f4065dea148e48eeb9749893768c85ce64327/onnxruntime-1.32.0-cp312-cp312-manylinux_2_28_x86_64.whl",
		"99e1074c4b2197accd5073052a465361be17b89c093b8ffb6e6bd8f986c52df8", "libonnxruntime.so.1.32.0", "libonnxruntime.so"},
	{"linux_arm64", "4a/8f/1e43fb994513c7c7a9c6965272ef89d963c1bd4080993a6267bf913701d1/onnxruntime-1.32.0-cp312-cp312-manylinux_2_28_aarch64.whl",
		"e36c187006e7a7c8b8d6d57f1a209dd63f52430dca6c282b177718ad6b841054", "libonnxruntime.so.1.32.0", "libonnxruntime.so"},
	{"darwin_arm64", "6f/a4/480cd367bc135dd9951c89d461cc6af6be9302cd2ce91e231f6cb0e7ee1b/onnxruntime-1.32.0-cp312-cp312-macosx_14_0_arm64.whl",
		"d52510bbbcc880c13b826f7d75cdf33ac5cf0bb864d960000fc29ce73f0cb83e", "libonnxruntime.1.32.0.dylib", "libonnxruntime.dylib"},
	{"darwin_amd64", "91/9d/a81aafd899b900101988ead7fb14974c8a58695338ab6a0f3d6b0100f30b/onnxruntime-1.23.2-cp312-cp312-macosx_13_0_x86_64.whl",
		"218295a8acae83905f6f1aed8cacb8e3eb3bd7513a13fe4ba3b2664a19fc4a6b", "libonnxruntime.1.23.2.dylib", "libonnxruntime.dylib"},
	{"windows_amd64", "a9/3e/27039badc39a1b01628b6b40b1ff1bf4a886e6dfb2f311c483606b7c86f7/onnxruntime-1.32.0-cp312-cp312-win_amd64.whl",
		"efe7456952c243a05a53d5b8732953625144642c2f3989094277f6217f0c0c40", "onnxruntime.dll", "onnxruntime.dll"},
	{"windows_arm64", "5d/e1/2ee4e15cebe7c2868e1d9ef391450db0951e6bbb2f01b2eb926722e19397/onnxruntime-1.32.0-cp312-cp312-win_arm64.whl",
		"64d394c69d561af3efd4d4f49dcac8f11d0ce135a20701c16d53b74056cd4cf8", "onnxruntime.dll", "onnxruntime.dll"},
	{platform: "freebsd_amd64"},
	{platform: "freebsd_arm64"},
}

func main() {
	out := flag.String("out", "build/onnxruntime", "directory the libraries are written under, one directory per platform")
	flag.Parse()
	client := &http.Client{Timeout: 10 * time.Minute}
	for _, t := range targets {
		if err := t.fetch(client, *out); err != nil {
			fmt.Fprintf(os.Stderr, "onnxruntime: %s: %v\n", t.platform, err)
			os.Exit(1)
		}
	}
}

// Writes the platform's directory anew: the library under the name nebu-hear looks for, with ONNX Runtime's license
// and notices, or a note where none is published.
func (t target) fetch(client *http.Client, out string) error {
	dir := filepath.Join(out, t.platform)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if t.wheel == "" {
		return os.WriteFile(filepath.Join(dir, "onnxruntime-README.txt"), []byte(absent), 0o644)
	}
	wheel, err := download(client, packages+t.wheel, t.sum, filepath.Join(out, "wheels"))
	if err != nil {
		return err
	}
	z, err := zip.OpenReader(wheel)
	if err != nil {
		return err
	}
	defer z.Close()
	for _, file := range []struct {
		member, name string
		mode         os.FileMode
	}{
		{"onnxruntime/capi/" + t.member, t.library, 0o755},
		{"onnxruntime/LICENSE", "onnxruntime-LICENSE", 0o644},
		{"onnxruntime/ThirdPartyNotices.txt", "onnxruntime-ThirdPartyNotices.txt", 0o644},
	} {
		if err := extract(&z.Reader, file.member, filepath.Join(dir, file.name), file.mode); err != nil {
			return fmt.Errorf("%s: %w", path.Base(t.wheel), err)
		}
	}
	fmt.Printf("%s: %s of %s\n", t.platform, t.library, path.Base(t.wheel))
	return nil
}

// Copies one file out of a wheel.
func extract(z *zip.Reader, member, to string, mode os.FileMode) error {
	from, err := z.Open(member)
	if err != nil {
		return err
	}
	defer from.Close()
	file, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, from); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// The wheel in dir, downloaded unless one of the pinned SHA-256 is already there. A download that hashes to anything
// else is dropped.
func download(client *http.Client, url, sum, dir string) (string, error) {
	at := filepath.Join(dir, path.Base(url))
	if got, err := hashOf(at); err == nil && got == sum {
		return at, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, resp.Status)
	}
	part, err := os.Create(at + ".part")
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(part, hash), resp.Body)
	if cerr := part.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if got := hex.EncodeToString(hash.Sum(nil)); got != sum {
			err = fmt.Errorf("%s hashes to %s, not the pinned %s", url, got, sum)
		}
	}
	if err != nil {
		os.Remove(part.Name())
		return "", err
	}
	return at, os.Rename(part.Name(), at)
}

func hashOf(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
