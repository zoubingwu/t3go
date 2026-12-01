package server

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func cloneFailure(provider, detail string, cause object) *rpcFailure {
	v := object{"_tag": "SourceControlRepositoryError", "operation": "cloneRepository", "provider": provider, "detail": detail}
	if cause != nil {
		v["cause"] = cause
	}
	return &rpcFailure{v}
}

func clonePathCause(err error, method, op, path string) object {
	kind := "Unknown"
	switch {
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.EISDIR):
		kind = "BadResource"
	case errors.Is(err, os.ErrPermission):
		kind = "PermissionDenied"
	case errors.Is(err, os.ErrNotExist):
		kind = "NotFound"
	case errors.Is(err, os.ErrExist):
		kind = "AlreadyExists"
	case errors.Is(err, syscall.EBUSY):
		kind = "Busy"
	}
	return namedCause("PlatformError", kind+": FileSystem."+method+" ("+path+")", fileCause(err, op, path))
}

func clonePathExists(path, provider string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, cloneFailure(provider, "The source control operation could not be completed.", clonePathCause(err, "access", "access", path))
}

func prepareCloneDestination(path, provider string) (string, error) {
	path = strings.Trim(path, jsWhitespace)
	if path == "" {
		return "", cloneFailure("unknown", "Choose a destination path before cloning.", nil)
	}
	dest := absDir(expandHome(path))
	exists, err := clonePathExists(dest, provider)
	if err != nil {
		return "", err
	}
	if exists {
		entries, err := os.ReadDir(dest)
		if err != nil {
			return "", cloneFailure("unknown", "Destination path already exists and is not a directory.", clonePathCause(err, "readDirectory", "scandir", dest))
		}
		if len(entries) != 0 {
			return "", cloneFailure("unknown", "Destination path already exists and is not empty.", nil)
		}
		return dest, nil
	}
	parent := filepath.Dir(dest)
	exists, err = clonePathExists(parent, provider)
	if err != nil {
		return "", err
	}
	if !exists {
		if err := os.MkdirAll(parent, 0777); err != nil {
			return "", cloneFailure(provider, "The source control operation could not be completed.", mkdirCause(parent, err))
		}
	}
	return dest, nil
}

type preparedClone struct {
	provider, dest, remote, protocol string
	repo                             object
}

func (s *Server) prepareClone(ctx context.Context, input object) (preparedClone, error) {
	provider := strings.Trim(rawString(input, "provider"), jsWhitespace)
	if provider == "" {
		provider = "unknown"
	}
	dest, err := prepareCloneDestination(rawString(input, "destinationPath"), provider)
	if err != nil {
		return preparedClone{}, err
	}
	var repo object
	remote := strings.Trim(rawString(input, "remoteUrl"), jsWhitespace)
	protocol := str(input, "protocol")
	if input["provider"] != nil && str(input, "repository") != "" {
		repo, err = s.lookupRepository(ctx, object{"provider": provider, "repository": input["repository"], "cwd": filepath.Dir(dest)})
		if err != nil {
			var failure *rpcFailure
			if errors.As(err, &failure) && failure.value["cause"] != nil {
				failure.value["operation"] = "cloneRepository"
			}
			return preparedClone{}, err
		}
		remote = str(repo, "sshUrl")
		if protocol == "https" {
			remote = str(repo, "url")
		}
	}
	if remote == "" {
		return preparedClone{}, cloneFailure(provider, "Enter a repository path or clone URL before cloning.", nil)
	}
	return preparedClone{provider, dest, remote, protocol, repo}, nil
}

func (s *Server) cloneRepository(ctx context.Context, input object, deadline time.Duration) (object, error) {
	p, err := s.prepareClone(ctx, input)
	if err != nil {
		return nil, err
	}
	return s.executeClone(ctx, p, deadline, nil)
}

func (s *Server) executeClone(ctx context.Context, p preparedClone, deadline time.Duration, progress func(cloneProgress)) (object, error) {
	provider, dest, remote, protocol, repo := p.provider, p.dest, p.remote, p.protocol, p.repo
	reason, failure := runRepositoryClone(ctx, provider, dest, remote, deadline, progress)
	if failure != nil {
		if ctx.Err() != nil || protocol == "ssh" || (reason != "authentication_failed" && reason != "host_key_unverified") {
			return nil, failure
		}
		fallback := cloneHTTPSFallback(remote, repo)
		if fallback == "" {
			return nil, failure
		}
		if _, retry := runRepositoryClone(ctx, provider, dest, fallback, deadline, progress); retry != nil {
			retry.value["detail"] = str(failure.value, "detail") + " Cloning over HTTPS instead also failed: " + str(retry.value, "detail")
			return nil, retry
		}
		remote = fallback
	}
	if common := gitRead(ctx, dest, "rev-parse", "--path-format=absolute", "--git-common-dir"); common != "" {
		s.branches.slot(common).invalidated.Store(true)
	}
	return object{"cwd": dest, "remoteUrl": redactCloneURL(remote), "repository": repo}, nil
}

func runRepositoryClone(ctx context.Context, provider, dest, remote string, deadline time.Duration, progress func(cloneProgress)) (string, *rpcFailure) {
	if deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deadline)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", "clone", "--progress", "--", clonePathlessQuery.ReplaceAllString(remote, "${1}/?"), filepath.Base(dest))
	cmd.Dir = filepath.Dir(dest)
	cmd.Env = append(serverGitEnvironment(), "GIT_PROGRESS_DELAY=0", "GIT_TERMINAL_PROMPT=0")
	finishProcess := prepareCloneProcess(cmd)
	tail := cloneDiagnostics{onProgress: progress}
	if progress != nil {
		watchCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); watchCloneLFS(watchCtx, dest, &tail) }()
		defer func() { stop(); <-done }()
	}
	diag := cappedOutput{limit: 256 << 10}
	cmd.Stderr = io.MultiWriter(&diag, &tail)
	err := cmd.Run()
	tail.finish()
	finishProcess()
	if ctx.Err() == context.DeadlineExceeded {
		return "", cloneFailure(provider, "The clone timed out after 2m.", nil)
	}
	if err == nil {
		return "", nil
	}
	detail := strings.Join(tail.lines, " ")
	if detail == "" {
		detail = "The repository could not be cloned."
	}
	code := -1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	output := gitOutput{code: code, stderr: diag.b.String()}
	message := "Git command exited with a non-zero status."
	if cmd.ProcessState == nil {
		message = "Failed to spawn Git process."
	}
	failure := output.failure("SourceControlRepositoryService.cloneRepository", cmd.Dir, message, 5)
	return str(failure.value, "reason"), cloneFailure(provider, detail, gitPullCause(failure))
}
