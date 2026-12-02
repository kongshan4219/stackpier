package driver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/config"
	"github.com/kongshan4219/stackpier/internal/remote"
)

// Only the six runtime actions supply output. Filesystem steps keep both pipes
// private. Never replay the independent classification tail to the task writer.
func (d *DockerComposeDriver) execComposeCommand(ctx context.Context, target remote.Target, cmd, step string, output io.Writer) (string, int, error) {
	const limit = config.DefaultTaskOutputMaxBytes
	progress := composeProgress{step: step, dst: output}
	var tail string
	var code int
	var err error
	if split, ok := d.exec.(remote.SplitStreamExecutor); ok && output != nil {
		stdout := composePipe{composeProgress: &progress}
		stderr := composePipe{composeProgress: &progress}
		tail, code, err = split.ExecStreamSplit(ctx, target, cmd, &stdout, &stderr, limit)
		stdout.endPipe()
		stderr.endPipe()
	} else if d.streamExec != nil {
		var dst io.Writer
		if output != nil {
			dst = &progress
		}
		tail, code, err = d.streamExec.ExecStream(ctx, target, cmd, dst, limit)
	} else {
		var res remote.CommandResult
		res, err = d.exec.Exec(ctx, target, cmd)
		code = res.ExitCode
		if output != nil {
			for _, s := range []string{res.Stdout, res.Stderr} {
				pipe := composePipe{composeProgress: &progress}
				// Exec already materialized the strings. Don't make a second
				// unbounded copy, or join partial lines from different pipes.
				for len(s) > 0 && progress.err == nil {
					n := min(len(s), 32*1024)
					pipe.Write([]byte(s[:n]))
					s = s[n:]
				}
				pipe.endPipe()
			}
		}
		if err == nil && code != 0 {
			tail = composeErrorTail(res, limit)
		}
	}
	if err != nil {
		return "", code, safeComposeExecError(err)
	}
	if progress.err != nil {
		return "", code, errors.New("could not record compose progress")
	}
	return truncateTailBytes(tail, limit), code, nil
}

func (d *DockerComposeDriver) cleanupComposeStage(ctx context.Context, target remote.Target, stage string, out io.Writer) {
	writeOutputLine(out, "[compose] clean up staging directory")
	// The shared cleanup only writes a local warning on failure, never command output.
	d.cleanupStageDir(ctx, target, stage, out)
}

func composeErrorTail(res remote.CommandResult, limit int) string {
	tail := truncateTailBytes(res.Stderr, limit)
	if left := limit - len(tail); left > 0 && res.Stdout != "" {
		stdout := res.Stdout
		if tail != "" && !strings.HasSuffix(stdout, "\n") {
			tail = "\n" + tail
			left--
		}
		tail = stdout[max(0, len(stdout)-left):] + tail
	}
	return tail
}

// Preserve transport categories and cancellation, not executor-controlled
// messages, wrapped causes, fingerprints or generic AppError fields.
func safeComposeExecError(err error) error {
	var hostKey *remote.HostKeyMismatchError
	var auth *remote.AuthError
	var timeout *remote.TimeoutError
	var connect *remote.ConnectError
	switch {
	case errors.As(err, &hostKey):
		return apperr.New(http.StatusConflict, apperr.CodeSSHHostKeyMismatch, "ssh host key mismatch", nil)
	case errors.As(err, &auth):
		return &remote.AuthError{}
	case errors.As(err, &timeout):
		return &remote.TimeoutError{}
	case errors.As(err, &connect):
		return &remote.ConnectError{}
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return errors.New("remote compose action execution failed")
	}
}
