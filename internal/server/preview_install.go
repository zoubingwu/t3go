package server

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// The shell and its checksums are pinned by T3 Code 0.1.15.
const previewChromeVersion = "158.0.8127.88"

type chromeArchive struct {
	platform string
	bytes    int64
	sum      string
}

func previewArchive() (chromeArchive, error) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/arm64":
		return chromeArchive{"mac-arm64", 105060087, "69320f6869c4defbbdac8b8fa83aef65dc63975e83bbd06899b75dbea5c464b3"}, nil
	case "darwin/amd64":
		return chromeArchive{"mac-x64", 112314759, "dc1ac31965cb2ec7794aed8c66127aceea304ae15353cd56fc4b8bde44091548"}, nil
	case "linux/arm64":
		return chromeArchive{"linux-arm64", 129942265, "9f89b7ef6574e4bbf6ddda9f17f1fab5626e93d6f7d852653232d0d3554df975"}, nil
	case "linux/amd64":
		return chromeArchive{"linux64", 132091593, "63401333cc587645bfaeea7f0c90958b327d249251e23954a47f30112ca23d5b"}, nil
	case "windows/386":
		return chromeArchive{"win32", 122509314, "936ad5e7f530bdd66b7261d0a2ceed76b057d429cf31b770a95fd903a7969856"}, nil
	case "windows/arm64", "windows/amd64":
		return chromeArchive{"win64", 127879225, "e935ea2d4633495b5e9ab7bc66bcd982806329c0ee9ecbafc1ac9596a3b34cdb"}, nil
	}
	return chromeArchive{}, errors.New("unsupported preview browser platform")
}

func (a chromeArchive) download(ctx context.Context, path string) error {
	url := "https://storage.googleapis.com/chrome-for-testing-public/" + previewChromeVersion + "/" + a.platform + "/chrome-headless-shell-" + a.platform + ".zip"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading Chrome: %s", resp.Status)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	sum := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, sum), io.LimitReader(resp.Body, a.bytes+1))
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if n != a.bytes || hex.EncodeToString(sum.Sum(nil)) != a.sum {
		return errors.New("Chrome archive failed size or SHA-256 check")
	}
	return nil
}

func unpackPreviewChrome(ctx context.Context, path, dest, platform string) error {
	z, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer z.Close()
	prefix := "chrome-headless-shell-" + platform + "/"
	for _, f := range z.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, ok := strings.CutPrefix(f.Name, prefix)
		if ok && rel == "" && f.FileInfo().IsDir() {
			continue
		}
		rel = strings.TrimSuffix(rel, "/")
		local, err := filepath.Localize(rel)
		if !ok || err != nil || local == "." || (!f.Mode().IsRegular() && !f.Mode().IsDir()) {
			return errors.New("invalid Chrome archive entry")
		}
		target := filepath.Join(dest, local)
		if f.Mode().IsDir() {
			if err = os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err = unpackChromeFile(f, target); err != nil {
			return err
		}
	}
	return nil
}

func unpackChromeFile(f *zip.File, target string) error {
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644|(f.Mode().Perm()&0111))
	if err != nil {
		return err
	}
	_, err = io.Copy(out, r)
	return errors.Join(err, out.Close())
}

func previewExecutable(ctx context.Context, base string) (string, error) {
	a, err := previewArchive()
	if err != nil {
		return "", err
	}
	root := filepath.Join(base, "tools", "chrome-headless-shell", a.platform)
	bin := "chrome-headless-shell"
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	dest := filepath.Join(root, previewChromeVersion)
	valid := func(path string) bool {
		f, e := os.Stat(path)
		return e == nil && f.Mode().IsRegular() && (runtime.GOOS == "windows" || f.Mode().Perm()&0111 != 0)
	}
	path := filepath.Join(dest, bin)
	if valid(path) {
		return path, nil
	}
	if err = os.MkdirAll(root, 0755); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	archive := filepath.Join(stage, "download.zip")
	if err = a.download(ctx, archive); err != nil {
		return "", err
	}
	out := filepath.Join(stage, "extracted")
	if err = unpackPreviewChrome(ctx, archive, out, a.platform); err != nil {
		return "", err
	}
	if !valid(filepath.Join(out, bin)) {
		return "", errors.New("Chrome executable missing from archive")
	}
	if err = os.Rename(out, dest); err != nil && !valid(path) {
		return "", err
	}
	return path, nil
}
