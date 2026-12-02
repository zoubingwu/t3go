package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type codexRelease struct {
	version, target, digest string
	size                    int64
}

func (r codexRelease) url() string {
	return "https://github.com/openai/codex/releases/download/rust-v" + r.version + "/codex-package-" + r.target + ".tar.gz"
}

var pinnedCodex = map[string]codexRelease{
	"darwin/arm64":  {"0.166.0", "aarch64-apple-darwin", "55a440cb579f970abe7c79ab181e54b0ea4c419be99f333bbd868eebac9c21f0", 165951869},
	"darwin/amd64":  {"0.166.0", "x86_64-apple-darwin", "1cb65690230be5982c654ba2655e3a3b594dce9c55b780e78bfdfeff829d7ad9", 180076524},
	"linux/arm64":   {"0.166.0", "aarch64-unknown-linux-musl", "7821b77dda2e6283fb1f63f3165177a271da8833e857cf673c6ca1c9db3bfcc6", 187370368},
	"linux/amd64":   {"0.166.0", "x86_64-unknown-linux-musl", "1d44b28bc4ac9937d7d3532264baa68a507ce364956a0d4ebb856f331cdee254", 199694962},
	"windows/arm64": {"0.166.0", "aarch64-pc-windows-msvc", "9383152a72f97bb5dd148493c8214e4fed38d805aa2c3297cb3739f7f130becf", 187024318},
	"windows/amd64": {"0.166.0", "x86_64-pc-windows-msvc", "d559bb88e74d471265857b93b7f19bc250dae527673b9191b33534478093f6bc", 202589789},
}

func hostCodexRelease() codexRelease { return pinnedCodex[runtime.GOOS+"/"+runtime.GOARCH] }

func downloadCodex(ctx context.Context, release codexRelease, file *os.File, progress func(int64)) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", release.url(), nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("The Codex download was interrupted. Check your internet connection, then retry installation.")
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("The Codex download server returned HTTP %d. Try again later.", res.StatusCode)
	}
	hash := sha256.New()
	writer := io.MultiWriter(file, hash)
	buf := make([]byte, 128<<10)
	limit := release.size
	if limit == 0 {
		limit = 1 << 30
	}
	var total int64
	last := time.Now()
	for {
		n, err := res.Body.Read(buf)
		total += int64(n)
		if total > limit {
			return errors.New("The Codex download exceeded the expected release size.")
		}
		if n > 0 {
			if _, e := writer.Write(buf[:n]); e != nil {
				return e
			}
			if time.Since(last) >= 250*time.Millisecond || total == release.size {
				progress(total)
				last = time.Now()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("The Codex download was interrupted. Check your internet connection, then retry installation.")
		}
	}
	if release.size != 0 && total != release.size || hex.EncodeToString(hash.Sum(nil)) != release.digest {
		return errors.New("The Codex download failed its size or SHA-256 check. Nothing was installed.")
	}
	return nil
}

func unpackCodex(ctx context.Context, archive io.Reader, dir string) error {
	z, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	ar := tar.NewReader(z)
	for entries := 0; ; entries++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := ar.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(h.Name, "/")
		if entries >= 10000 || !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, `\:`) || !filepath.IsLocal(name) {
			return errors.New("The Codex archive contains unsafe entries.")
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				return err
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(h.Mode)&0755)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, ar)
			closeErr := f.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return errors.New("The Codex archive contains unsafe entries.")
		}
	}
}

func validateCodex(ctx context.Context, bin, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return errors.New("The downloaded Codex runtime could not start.")
	}
	if strings.TrimSpace(string(out)) != "codex-cli "+version {
		return errors.New("The downloaded Codex executable has the wrong version.")
	}
	return nil
}

func prepareCodexRelease(ctx context.Context, base string, r codexRelease, publish func(object)) (string, error) {
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	publish(object{"canRemove": true})
	dest := filepath.Join(base, r.version)
	if _, err := os.Stat(dest); err == nil {
		rec := installRecord(filepath.Join(dest, ".install-complete.json"))
		bin := packagedCodex(base, r.version)
		if rec["sha256"] != r.digest || rec["target"] != r.target || bin == "" {
			return "", errors.New("The existing managed Codex release differs from the official package. Remove it and reinstall.")
		}
		return bin, validateCodex(ctx, bin, r.version)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	stage, err := os.MkdirTemp(base, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	dir := filepath.Join(stage, r.version)
	if err = os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(stage, "download-")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err = downloadCodex(ctx, r, f, func(n int64) { publish(object{"downloadedBytes": n}) }); err != nil {
		return "", err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	publish(object{"phase": "extracting", "message": "Extracting Codex."})
	if err = unpackCodex(ctx, f, dir); err != nil {
		return "", err
	}
	publish(object{"phase": "verifying", "message": "Checking Codex."})
	record := object{"version": r.version, "target": r.target, "sha256": r.digest}
	if err = os.WriteFile(filepath.Join(dir, ".install-complete.json"), []byte(jsonValue(record)), 0600); err != nil {
		return "", err
	}
	bin := packagedCodex(stage, r.version)
	if bin == "" {
		return "", errors.New("The managed Codex package is incomplete. Reinstall Codex.")
	}
	if err = validateCodex(ctx, bin, r.version); err != nil {
		return "", err
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if err = os.Rename(dir, dest); err != nil {
		current := installRecord(filepath.Join(dest, ".install-complete.json"))
		if current["sha256"] != r.digest || packagedCodex(base, r.version) == "" {
			return "", err
		}
	}
	return filepath.Join(dest, "bin", "codex"+executableSuffix()), nil
}
