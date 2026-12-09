package application

import (
	"bufio"
	"context"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
	"olixops-k8s-ctl/internal/domain"
	"olixops-k8s-ctl/internal/domain/fault"
	"olixops-k8s-ctl/pkg/logger"
)

const DownloadRoute = "/api/v1/cluster/pods/files/download"
const podFileComplete = "k8s-ctl-download-complete"

func WithDownloadBaseURL(base string) ServiceOption {
	return func(s *ClusterService) { s.transferBaseURL = strings.TrimRight(base, "/") }
}

// DownloadPodFile prepares a user-bound, single-use reference, never file contents.
func (s *ClusterService) DownloadPodFile(ctx context.Context, in domain.DownloadInput) (domain.DownloadOutput, error) {
	owner, err := s.terminalOwner(ctx)
	if err != nil {
		return domain.DownloadOutput{}, err
	}
	if !domain.ValidDiagnosticFilePath(in.Path) {
		return domain.DownloadOutput{}, fault.Invalid("absolute clean file path outside reserved system paths required")
	}
	t, err := s.shellTarget(ctx, in.TerminalTarget, "download_file")
	if err != nil {
		return domain.DownloadOutput{}, err
	}
	if err = s.shellCheck(ctx, owner, t, "file.prepare", "", in.Path); err != nil {
		return domain.DownloadOutput{}, err
	}
	id, ticket, err := s.downloads.prepare(owner, t, in.Path)
	if err != nil {
		return domain.DownloadOutput{}, err
	}
	return domain.DownloadOutput{DownloadID: id, DownloadURL: s.transferBaseURL + DownloadRoute, Method: "POST", Name: path.Base(in.Path), ExpiresAt: ticket.Expires.UTC().Format(time.RFC3339), PodUID: t.UID}, nil
}

// The initial check avoids opening known special files. Size and type are then
// checked on the descriptor itself, and cat inherits that same open file.
// The path is passed as a separate argv, including when it contains shell syntax.
const podFileReader = `
fail() { printf '%s\n' "$1"; exit 1; }
[ -e "$1" ] || fail path_unavailable
[ -f "$1" ] || fail not_regular
[ -r "$1" ] || fail open_failed
command -v cat >/dev/null || fail tools_unavailable
if {
    [ -L /proc/self/fd/3 ] || fail descriptor_unavailable
    [ -f /proc/self/fd/3 ] || fail not_regular
    size=$(stat -Lc %s /proc/self/fd/3) || fail stat_failed
    printf 'size %s\n' "$size" || exit 1
    cat <&3 || exit 1
    printf '%s\n' '` + podFileComplete + `' >&2 || exit 1
    exit 0
} 3<"$1"; then
    exit 0
fi
fail open_failed
`

// FileStream owns the remote exec lifetime and exposes at most Size file bytes.
type FileStream struct {
	Name   string
	Size   int64
	Reader io.Reader
	stdout *bufio.Reader
	pipe   *io.PipeReader
	cancel context.CancelFunc
}

func (f *FileStream) Close() error { f.cancel(); return f.pipe.Close() }

// Finish verifies EOF and a successful Kubernetes exec after the caller copies Size bytes.
func (f *FileStream) Finish() error {
	_, err := f.stdout.ReadByte()
	switch err {
	case io.EOF:
		return nil
	case nil:
		return fault.Unavailable("container file exceeded its advertised size")
	default:
		if failure, ok := err.(*fault.Error); ok {
			return failure
		}
		return fault.Unavailable("container file download interrupted")
	}
}

// OpenPodFile rechecks identity, scope, UID and policy at the actual HTTP download.
func (s *ClusterService) OpenPodFile(ctx context.Context, id string) (*FileStream, error) {
	owner, err := s.terminalOwner(ctx)
	if err != nil {
		return nil, err
	}
	ticket, err := s.downloads.inspect(owner, id)
	if err != nil {
		return nil, err
	}
	t, err := s.shellTarget(ctx, ticket.Target.TerminalTarget, "download_file")
	if err != nil {
		return nil, err
	}
	if t.UID != ticket.Target.UID {
		return nil, fault.Conflict("download Pod replaced")
	}
	if err = s.shellCheck(ctx, owner, t, "file.download", id, ticket.Path); err != nil {
		return nil, err
	}
	if err = s.downloads.consume(owner, id); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	context.AfterFunc(ctx, func() { _ = r.CloseWithError(ctx.Err()) })
	// Bound the controller's wait for metadata. Remote cancellation is best effort.
	startupTimer := time.AfterFunc(35*time.Second, cancel)
	go func() {
		var stderr podFileStderr
		err := s.streamBackend.Stream(ctx, t.Namespace, t.Pod, t.Container, []string{"/bin/sh", "-c", podFileReader, "k8s-ctl-download", ticket.Path}, false, nil, w, &stderr)
		if err != nil {
			err = fault.Unavailable("container file read or exec failed")
		} else if string(stderr.tail[:]) != podFileComplete+"\n" {
			// client-go can report success when the remote status stream closes empty.
			err = fault.Unavailable("container did not confirm file read completion")
		}
		_ = w.CloseWithError(err)
	}()
	stdout := bufio.NewReaderSize(r, 64)
	size, err := readPodFileSize(stdout)
	if !startupTimer.Stop() {
		err = fault.Unavailable("timed out waiting for the container to open the file")
	}
	if err != nil {
		cancel()
		_ = r.Close()
		logger.Warn(ctx, "pod file download failed", zap.String("stage", "open"), zap.Error(err))
		return nil, err
	}
	return &FileStream{Name: path.Base(ticket.Path), Size: size, Reader: io.LimitReader(stdout, size), stdout: stdout, pipe: r, cancel: cancel}, nil
}

// The bounded metadata line carries only a size or a fixed error code.
func readPodFileSize(stdout *bufio.Reader) (int64, error) {
	line, err := stdout.ReadSlice('\n')
	if err != nil {
		return 0, fault.Unavailable("container exec failed before reporting file metadata")
	}
	header := string(line[:len(line)-1])
	if value, ok := strings.CutPrefix(header, "size "); ok {
		if size, err := strconv.ParseInt(value, 10, 64); err == nil && size >= 0 {
			return size, nil
		}
	}
	switch header {
	case "path_unavailable":
		return 0, fault.Unavailable("container file does not exist or its path is inaccessible")
	case "not_regular":
		return 0, fault.Unavailable("container download requires a regular file")
	case "open_failed":
		return 0, fault.Unavailable("container file could not be opened for reading")
	case "descriptor_unavailable":
		return 0, fault.Unavailable("container file descriptor unavailable through /proc/self/fd")
	case "stat_failed":
		return 0, fault.Unavailable("cannot determine the size of the opened container file with stat")
	case "tools_unavailable":
		return 0, fault.Unavailable("container download requires cat")
	default:
		return 0, fault.Unavailable("invalid metadata from container file reader")
	}
}

// Only retain enough stderr to match the completion line, which follows cat.
type podFileStderr struct {
	tail [len(podFileComplete) + 1]byte
}

func (s *podFileStderr) Write(p []byte) (int, error) {
	n := min(len(s.tail), len(p))
	copy(s.tail[:], s.tail[n:])
	copy(s.tail[len(s.tail)-n:], p[len(p)-n:])
	return len(p), nil
}
