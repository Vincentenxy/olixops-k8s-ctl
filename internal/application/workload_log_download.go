package application

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"olixops-k8s-ctl/internal/domain"
	"olixops-k8s-ctl/internal/domain/fault"
	clusterk8s "olixops-k8s-ctl/internal/infrastructure/kubernetes"
)

const WorkloadLogDownloadRoute = "/api/v1/cluster/workloads/logs/download"

const (
	maxExportLogSourceBytes = 128 << 10
	maxExportLogBytes       = 8 << 20
)

type WorkloadLogDownloadOptions struct {
	WorkloadLogOptions
	IncludeProgress bool `json:"includeProgress,omitempty" jsonschema:"Include progress comments during idle full exports so a proxy can detect client disconnects"`
	AllAvailable    bool `json:"allAvailable,omitempty" jsonschema:"Export all logs currently available from Kubernetes, without tailLines or sinceSeconds, grouped by Pod and container"`
}

type WorkloadLogDownload struct {
	DownloadURL string                     `json:"downloadUrl"`
	Method      string                     `json:"method"`
	Name        string                     `json:"name"`
	Body        WorkloadLogDownloadOptions `json:"body" jsonschema:"Send as the JSON body of the authenticated HTTP POST"`
}

type WorkloadLogFile struct {
	Name   string
	Notice string
	Text   string
	Stream func(io.Writer) error
}

func (s *ClusterService) PrepareWorkloadLogDownload(_ context.Context, options WorkloadLogDownloadOptions) (WorkloadLogDownload, error) {
	if _, err := s.validateWorkloadLogDownload(&options); err != nil {
		return WorkloadLogDownload{}, err
	}
	return WorkloadLogDownload{
		DownloadURL: s.transferBaseURL + WorkloadLogDownloadRoute,
		Method:      "POST",
		Name:        workloadLogFilename(options.Name),
		Body:        options,
	}, nil
}

func (s *ClusterService) ExportWorkloadLogs(ctx context.Context, options WorkloadLogDownloadOptions) (WorkloadLogFile, error) {
	if options.AllAvailable {
		workload, err := s.validateWorkloadLogDownload(&options)
		if err != nil {
			return WorkloadLogFile{}, err
		}
		targets, _, err := s.workloadLogTargets(ctx, workload, options.Container, options.ExpectedWorkloadUID)
		if err != nil {
			return WorkloadLogFile{}, err
		}
		return WorkloadLogFile{Name: workloadLogFilename(options.Name), Stream: func(out io.Writer) error {
			return s.streamFullWorkloadLogs(ctx, options, targets, out)
		}}, nil
	}
	logs, err := s.readWorkloadLogs(ctx, options.WorkloadLogOptions, maxExportLogSourceBytes, maxExportLogBytes)
	if err != nil {
		return WorkloadLogFile{}, err
	}
	var notice strings.Builder
	if logs.Truncated {
		fmt.Fprintf(&notice, "# Workload logs truncated (omitted sources: %d)\n", logs.OmittedSources)
	}
	for _, source := range logs.Sources {
		if source.Reason != "" {
			fmt.Fprintf(&notice, "# [%s/%s] read failed: %s\n", source.Pod, source.Container, source.Reason)
		}
		if source.Truncated {
			fmt.Fprintf(&notice, "# [%s/%s] source truncated\n", source.Pod, source.Container)
		}
	}
	if notice.Len() > 0 && logs.Text != "" {
		notice.WriteByte('\n')
	}
	return WorkloadLogFile{Name: workloadLogFilename(logs.Name), Notice: notice.String(), Text: logs.Text}, nil
}

func (s *ClusterService) validateWorkloadLogDownload(options *WorkloadLogDownloadOptions) (domain.Target, error) {
	target, err := s.workloadLogResource(options.WorkloadLogOptions)
	if err != nil {
		return domain.Target{}, err
	}
	if options.AllAvailable {
		if options.TailLines != 0 || options.SinceSeconds != 0 {
			return domain.Target{}, fault.Invalid("allAvailable cannot be combined with tailLines or sinceSeconds")
		}
		return target, validateLogOptions(options.Container, 1, 0)
	}
	applyWorkloadLogDefaults(&options.WorkloadLogOptions)
	return target, validateLogOptions(options.Container, options.TailLines, options.SinceSeconds)
}

func (s *ClusterService) streamFullWorkloadLogs(ctx context.Context, options WorkloadLogDownloadOptions, targets []workloadLogTarget, out io.Writer) error {
	if len(targets) == 0 {
		_, err := io.WriteString(out, "# No matching Pod containers\n")
		return err
	}
	spool, err := os.CreateTemp("", "k8s-ctl-workload-logs-*")
	if err != nil {
		return fault.Unavailable("could not allocate temporary log storage")
	}
	defer os.Remove(spool.Name())
	defer spool.Close()

	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := spool.Truncate(0); err != nil {
			return fault.Unavailable("could not reset temporary log storage")
		}
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			return fault.Unavailable("could not reset temporary log storage")
		}
		logOptions := clusterk8s.LogOptions{
			Namespace: options.Namespace, Pod: target.pod, Container: target.container,
			Previous: options.Previous, Timestamps: true,
		}
		if err := s.spoolWorkloadLogSource(ctx, logOptions, target.uid, spool, out, options.IncludeProgress); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, err := fmt.Fprintf(out, "# [%s/%s] read failed: %s\n\n", target.pod, target.container, logReadReason(err)); err != nil {
				return err
			}
			continue
		}
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			return fault.Unavailable("could not read temporary log storage")
		}
		if _, err := fmt.Fprintf(out, "# [%s/%s]\n", target.pod, target.container); err != nil {
			return err
		}
		if _, err := io.Copy(out, spool); err != nil {
			return err
		}
		if _, err := io.WriteString(out, "\n\n"); err != nil {
			return err
		}
	}
	return nil
}

// The request goroutine owns the response. The worker owns the spool until it signals completion.
func (s *ClusterService) spoolWorkloadLogSource(ctx context.Context, options clusterk8s.LogOptions, uid string, spool, out io.Writer, progress bool) error {
	if !progress {
		return s.spoolCheckedPodLogs(ctx, options, uid, spool)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.spoolCheckedPodLogs(ctx, options, uid, spool)
	}()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			<-done
			return ctx.Err()
		case <-ticker.C:
			if _, err := io.WriteString(out, "# Reading workload logs\n"); err != nil {
				cancel()
				<-done
				return err
			}
			if flusher, ok := out.(interface{ Flush() }); ok {
				flusher.Flush()
			}
		}
	}
}

func (s *ClusterService) spoolCheckedPodLogs(ctx context.Context, options clusterk8s.LogOptions, uid string, spool io.Writer) error {
	if err := s.authorizePodLogs(ctx, options, uid); err != nil {
		return err
	}
	stream, err := s.client.OpenPodLogs(ctx, options)
	if err != nil {
		return err
	}
	defer stream.Close()
	if _, err := io.Copy(spool, stream); err != nil {
		return err
	}
	// The log API addresses Pods by name. Verify identity before exposing the spool.
	return s.client.CheckDiagnosticPodUID(ctx, options.Namespace, options.Pod, uid)
}

func workloadLogFilename(name string) string {
	const maxFilenameLength = 255
	return name[:min(len(name), maxFilenameLength-len(".log"))] + ".log"
}
