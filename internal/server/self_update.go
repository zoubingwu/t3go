package server

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/term"
)

var releasesURL = "https://github.com/zoubingwu/t3go/releases"

const maxUpdateSize = 128 << 20

func getReleaseFile(ctx context.Context, url string, out io.Writer, limit int64, showProgress bool) error {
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
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	if showProgress && term.IsTerminal(int(os.Stderr.Fd())) {
		progress := &releaseDownloadProgress{total: resp.ContentLength}
		progress.render()
		defer func() {
			progress.render()
			fmt.Fprintln(os.Stderr)
		}()
		out = io.MultiWriter(out, progress)
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, limit+1))
	if n > limit {
		return fmt.Errorf("release file exceeds %d bytes", limit)
	}
	return err
}

func latestUpdateTag(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, releasesURL+"/latest", nil)
	if err != nil {
		return "", err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	location, err := resp.Location()
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if tag, ok := strings.CutPrefix(location.String(), releasesURL+"/tag/"); ok {
			return tag, nil
		}
	}
	return "", fmt.Errorf("GitHub did not identify a latest release (%s)", resp.Status)
}

func UpdateCLI(ctx context.Context, args []string, current string) error {
	spec := cliSubcommand{argument: "version", optionalArgument: true, flags: []string{"--allow-downgrade"}, boolean: []string{"--allow-downgrade"}}
	cmd, err := parseCLIGroup(args, current, "t3go", releaseHelp, map[string]cliSubcommand{"update": spec})
	if cmd == nil || err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	tag := cmd.target
	if !cmd.hasTarget {
		tag, err = latestUpdateTag(ctx)
		if err != nil {
			return err
		}
	}
	tag = "v" + strings.TrimPrefix(tag, "v")
	if semver.Canonical(tag) != tag || semver.Prerelease(tag) != "" {
		return fmt.Errorf("expected a stable release version, got %q", tag)
	}
	order := semver.Compare(tag, "v"+current)
	if order == 0 {
		fmt.Println("Already running t3go", tag)
		return nil
	}
	if order < 0 && !cmd.enabled("--allow-downgrade") {
		return fmt.Errorf("refusing downgrade from v%s to %s without --allow-downgrade", current, tag)
	}
	return installCLIRelease(ctx, tag, current)
}

func installCLIRelease(ctx context.Context, tag, current string) error {
	target, err := os.Executable()
	if err != nil {
		return err
	}
	target, err = filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if _, err := os.Stat(filepath.Join(dir, ".install-complete")); err == nil && filepath.Base(filepath.Dir(dir)) == "versions" {
		return errors.New("run update from your standalone t3go executable, then run t3go service install to update the managed copy")
	}
	// Stage beside the executable so the final rename stays on the same filesystem.
	stage := filepath.Join(dir, "."+filepath.Base(target)+".update")
	if err := os.Mkdir(stage, 0700); err != nil {
		return fmt.Errorf("create update directory (another update may be in progress): %w", err)
	}
	defer os.RemoveAll(stage)
	installed, err := exec.CommandContext(ctx, target, "--version").Output()
	if err != nil || strings.TrimSpace(string(installed)) != "t3go v"+current {
		return errors.New("installed executable changed; rerun t3go update")
	}
	binary := "t3go"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	next := filepath.Join(stage, binary)
	if err := stageCLIRelease(ctx, stage, next, tag); err != nil {
		return err
	}
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	if err := os.Chmod(next, info.Mode().Perm()); err != nil {
		return err
	}
	if err := replaceCLIExecutable(next, target); err != nil {
		return err
	}
	fmt.Printf("Updated %s to t3go %s.\n", target, tag)
	return nil
}

func replaceCLIExecutable(next, target string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(next, target)
	}
	// Windows permits a running image to be renamed, but not overwritten.
	// A previous image may stay locked until a foreground server exits.
	previous := target + ".previous"
	if err := os.Remove(previous); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear previous executable (stop any server still using it): %w", err)
	}
	if err := os.Rename(target, previous); err != nil {
		return err
	}
	if err := os.Rename(next, target); err != nil {
		if restore := os.Rename(previous, target); restore != nil {
			return errors.Join(err, fmt.Errorf("restore %s from %s: %w", target, previous, restore))
		}
		return err
	}
	_ = os.Remove(previous)
	return nil
}

func stageCLIRelease(ctx context.Context, stage, next, tag string) error {
	name := "t3go_" + tag[1:] + "_" + runtime.GOOS + "_" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".zip"
	} else {
		name += ".tar.gz"
	}
	assetURL := releasesURL + "/download/" + tag + "/"
	var sums strings.Builder
	if err := getReleaseFile(ctx, assetURL+"SHA256SUMS", &sums, 16384, false); err != nil {
		return err
	}
	archive, err := os.CreateTemp(stage, "archive-")
	if err != nil {
		return err
	}
	defer archive.Close()
	hash := sha256.New()
	if err := getReleaseFile(ctx, assetURL+name, io.MultiWriter(archive, hash), maxUpdateSize, true); err != nil {
		return err
	}
	expected := hex.EncodeToString(hash.Sum(nil)) + "  " + name
	if !strings.Contains("\n"+sums.String()+"\n", "\n"+expected+"\n") {
		return fmt.Errorf("SHA-256 verification failed for %s", name)
	}
	if err := extractUpdate(archive, next, filepath.Base(next)); err != nil {
		return err
	}
	banner, err := exec.CommandContext(ctx, next, "--version").Output()
	if err != nil || strings.TrimSpace(string(banner)) != "t3go "+tag {
		return fmt.Errorf("downloaded binary did not report t3go %s", tag)
	}
	return nil
}

func extractUpdate(archive *os.File, next, binary string) error {
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var reader io.Reader
	if runtime.GOOS == "windows" {
		stat, err := archive.Stat()
		if err != nil {
			return err
		}
		z, err := zip.NewReader(archive, stat.Size())
		if err != nil {
			return err
		}
		for _, f := range z.File {
			if f.Name == binary && f.Mode().IsRegular() {
				r, err := f.Open()
				if err != nil {
					return err
				}
				defer r.Close()
				reader = r
				break
			}
		}
	} else {
		gz, err := gzip.NewReader(archive)
		if err != nil {
			return err
		}
		defer gz.Close()
		t := tar.NewReader(gz)
		for {
			h, err := t.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if h.Name == binary && h.Typeflag == tar.TypeReg {
				reader = t
				break
			}
		}
	}
	if reader == nil {
		return fmt.Errorf("missing %s in release archive", binary)
	}
	out, err := os.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(out, io.LimitReader(reader, maxUpdateSize+1))
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if n > maxUpdateSize {
		return errors.New("release binary exceeds size limit")
	}
	return nil
}
