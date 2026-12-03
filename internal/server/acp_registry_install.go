package server

import (
	"archive/tar"
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func registryLocal(path string) (string, error) {
	path = strings.TrimPrefix(strings.TrimSuffix(path, "/"), "./")
	if path == "" || strings.ContainsAny(path, `\:`) || !filepath.IsLocal(path) {
		return "", errors.New("invalid ACP archive path")
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." || part == "." || part == "" {
			return "", errors.New("invalid ACP archive entry")
		}
	}
	return filepath.FromSlash(path), nil
}

func registryFile(path string, r io.Reader, mode os.FileMode, size int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm()&0755)
	if err != nil {
		return err
	}
	_, err = io.CopyN(f, r, size)
	return errors.Join(err, f.Close())
}

func unpackRegistry(ctx context.Context, path, root, command, format string) error {
	const maxBytes = 2 << 30
	remaining := int64(maxBytes)
	entry := func(name string, mode os.FileMode, size int64, r io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if mode.IsDir() && (name == "./" || name == ".") {
			return nil
		}
		rel, err := registryLocal(name)
		if err != nil {
			return err
		}
		dst := filepath.Join(root, rel)
		if mode.IsDir() {
			return os.MkdirAll(dst, 0700)
		}
		if !mode.IsRegular() || size < 0 || size > remaining {
			return errors.New("invalid ACP archive entry")
		}
		remaining -= size
		return registryFile(dst, r, mode, size)
	}
	if strings.HasSuffix(format, ".zip") {
		z, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer z.Close()
		if len(z.File) > 100000 {
			return errors.New("too many archive entries")
		}
		for _, f := range z.File {
			r, err := f.Open()
			if err != nil {
				return err
			}
			err = entry(f.Name, f.Mode(), int64(f.UncompressedSize64), r)
			r.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader
	switch {
	case strings.HasSuffix(format, ".tar.gz"), strings.HasSuffix(format, ".tgz"):
		z, e := gzip.NewReader(f)
		if e != nil {
			return e
		}
		defer z.Close()
		r = z
	case strings.HasSuffix(format, ".tar.bz2"), strings.HasSuffix(format, ".tbz2"):
		r = bzip2.NewReader(f)
	default:
		info, e := f.Stat()
		if e != nil {
			return e
		}
		return entry(filepath.ToSlash(command), 0755, info.Size(), f)
	}
	tr := tar.NewReader(r)
	for i := 0; i < 100000; i++ {
		h, e := tr.Next()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeRegA:
		default:
			return errors.New("unsupported link or special file in ACP archive")
		}
		if err := entry(h.Name, h.FileInfo().Mode(), h.Size, tr); err != nil {
			return err
		}
	}
	return errors.New("too many archive entries")
}

func downloadRegistry(ctx context.Context, root string, d registryDist) (string, error) {
	rel, err := registryLocal(strings.ReplaceAll(d.Cmd, `\`, "/"))
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(root), ".download-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.Archive, nil)
	if err != nil {
		tmp.Close()
		return "", err
	}
	client := http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.User != nil || len(via) > 10 {
			return errors.New("invalid registry archive redirect")
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		tmp.Close()
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		tmp.Close()
		return "", fmt.Errorf("ACP archive returned HTTP %d", resp.StatusCode)
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(resp.Body, (1<<30)+1))
	if err = errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	if n > 1<<30 {
		return "", errors.New("ACP archive exceeds size limit")
	}
	if d.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), d.SHA256) {
		return "", errors.New("ACP archive SHA-256 mismatch")
	}
	u, _ := url.Parse(d.Archive)
	if err = unpackRegistry(ctx, tmp.Name(), root, rel, strings.ToLower(u.Path)); err != nil {
		return "", err
	}
	bin := filepath.Join(root, rel)
	if err = os.Chmod(bin, 0755); err != nil {
		return "", err
	}
	return bin, nil
}

func registryPackage(ctx context.Context, root, kind string, a registryAgent, d registryDist) (string, error) {
	binDir := filepath.Join(root, "bin")
	var cmd *exec.Cmd
	var pkg string
	if kind == "npx" {
		match := registryNpm.FindStringSubmatch(d.Package)
		pkg = match[1]
		cmd = exec.CommandContext(ctx, "npm", "install", "--global", "--prefix", root, "--no-fund", "--no-audit", "--", d.Package)
		if runtime.GOOS == "windows" {
			binDir = root
		}
	} else {
		match := registryPython.FindStringSubmatch(d.Package)
		pkg = match[1]
		cmd = exec.CommandContext(ctx, "uv", "tool", "install", pkg+"=="+match[2])
		cmd.Env = append(os.Environ(), "UV_TOOL_DIR="+root, "UV_TOOL_BIN_DIR="+binDir)
	}
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("install ACP package %s: %w", d.Package, err)
	}
	name := filepath.Base(pkg)
	for _, candidate := range []string{a.ID, name, strings.TrimSuffix(name, "-acp")} {
		for _, ext := range []string{"", ".exe", ".cmd"} {
			p := filepath.Join(binDir, candidate+ext)
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p, nil
			}
		}
	}
	if kind == "npx" {
		manifest, err := os.ReadFile(filepath.Join(root, "lib", "node_modules", filepath.FromSlash(pkg), "package.json"))
		if err == nil {
			var m struct{ Bin map[string]string }
			if json.Unmarshal(manifest, &m) == nil && len(m.Bin) == 1 {
				for name := range m.Bin {
					if registryID.MatchString(name) {
						return filepath.Join(binDir, name), nil
					}
				}
			}
		}
	}
	return "", errors.New("installed ACP package has no matching executable")
}

func registryInstalled(root string) string {
	b, e := os.ReadFile(filepath.Join(root, ".t3go-command"))
	if e != nil {
		return ""
	}
	rel, e := registryLocal(string(b))
	if e != nil {
		return ""
	}
	bin := filepath.Join(root, rel)
	if st, e := os.Stat(bin); e == nil && st.Mode().IsRegular() {
		return bin
	}
	return ""
}
func (s *Server) installRegistry(ctx context.Context, a registryAgent, kind, target string, d registryDist) (string, error) {
	root := filepath.Join(s.Base, "tools", a.ID, a.Version, target)
	receipt := filepath.Join(root, ".t3go-command")
	if bin := registryInstalled(root); bin != "" {
		return bin, nil
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	// uv generates launchers with absolute paths. Publish a receipt only after the install succeeds.
	dir, err := os.MkdirTemp(root, "install-")
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var bin string
	if kind == "binary" {
		bin, err = downloadRegistry(ctx, dir, d)
	} else {
		bin, err = registryPackage(ctx, dir, kind, a, d)
	}
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, bin)
	if err != nil {
		return "", err
	}
	if st, e := os.Stat(bin); e != nil || !st.Mode().IsRegular() {
		return "", errors.New("ACP install has no executable")
	}
	temp, err := os.CreateTemp(root, ".receipt-")
	if err != nil {
		return "", err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString(filepath.ToSlash(rel))
	if err = errors.Join(err, temp.Close()); err != nil {
		return "", err
	}
	if err = os.Link(temp.Name(), receipt); err != nil {
		if winner := registryInstalled(root); winner != "" {
			return winner, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		if err = atomicFile(receipt, []byte(filepath.ToSlash(rel))); err != nil {
			return "", err
		}
	}
	keep = true
	return bin, nil
}
