package application

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"olixops-k8s-ctl/internal/domain"
	"olixops-k8s-ctl/internal/domain/fault"
	clusterk8s "olixops-k8s-ctl/internal/infrastructure/kubernetes"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	maxWorkloadLogSources = 100
	maxLogSourceBytes     = 32 << 10
	maxWorkloadLogBytes   = 256 << 10
	workloadLogWorkers    = 5
)

type WorkloadLogOptions struct {
	Namespace           string `json:"namespace"`
	Kind                string `json:"kind" jsonschema:"Deployment, StatefulSet or DaemonSet"`
	Name                string `json:"name" jsonschema:"Workload name, without a Pod or ReplicaSet suffix"`
	ExpectedWorkloadUID string `json:"expectedWorkloadUid,omitempty" jsonschema:"Return conflict if the current workload has a different Kubernetes UID"`
	Container           string `json:"container,omitempty" jsonschema:"Container name; omit to read the regular containers of each Pod"`
	TailLines           int64  `json:"tailLines,omitempty" jsonschema:"Maximum lines per Pod container (1-5000, default 100)"`
	SinceSeconds        int64  `json:"sinceSeconds,omitempty" jsonschema:"Lookback in seconds (1-604800, default 600)"`
	Previous            bool   `json:"previous,omitempty" jsonschema:"Read the previous instance of each selected container"`
}

type WorkloadLogSource struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Reason    string `json:"reason,omitempty" jsonschema:"Error reason when this source could not be read"`
	Truncated bool   `json:"truncated"`
}

type WorkloadLogs struct {
	Namespace      string              `json:"namespace"`
	Kind           string              `json:"kind"`
	Name           string              `json:"name"`
	Text           string              `json:"text"`
	Sources        []WorkloadLogSource `json:"sources"`
	MatchedPods    int                 `json:"matchedPods"`
	OmittedSources int                 `json:"omittedSources"`
	Truncated      bool                `json:"truncated"`
}

type workloadLogResult struct {
	source WorkloadLogSource
	text   string
}

func (s *ClusterService) workloadLogResource(options WorkloadLogOptions) (domain.Target, error) {
	if err := workloadKind(options.Kind, false); err != nil {
		return domain.Target{}, err
	}
	return s.namedTarget(options.Namespace, options.Kind, options.Name)
}

func applyWorkloadLogDefaults(options *WorkloadLogOptions) {
	if options.TailLines == 0 {
		options.TailLines = 100
	}
	if options.SinceSeconds == 0 {
		options.SinceSeconds = 600
	}
}

func (s *ClusterService) GetWorkloadLogs(ctx context.Context, options WorkloadLogOptions) (WorkloadLogs, error) {
	return s.readWorkloadLogs(ctx, options, maxLogSourceBytes, maxWorkloadLogBytes)
}

func (s *ClusterService) readWorkloadLogs(ctx context.Context, options WorkloadLogOptions, sourceBytes int64, mergedBytes int) (WorkloadLogs, error) {
	target, err := s.workloadLogResource(options)
	if err != nil {
		return WorkloadLogs{}, err
	}
	applyWorkloadLogDefaults(&options)
	if err := validateLogOptions(options.Container, options.TailLines, options.SinceSeconds); err != nil {
		return WorkloadLogs{}, err
	}
	targets, matchedPods, err := s.workloadLogTargets(ctx, target, options.Container, options.ExpectedWorkloadUID)
	if err != nil {
		return WorkloadLogs{}, err
	}
	omitted := max(0, len(targets)-maxWorkloadLogSources)
	targets = targets[:len(targets)-omitted]

	results := make([]workloadLogResult, len(targets))
	var workers sync.WaitGroup
	for worker := range min(workloadLogWorkers, len(targets)) {
		workers.Go(func() {
			for i := worker; i < len(targets); i += workloadLogWorkers {
				target := targets[i]
				logs, err := s.getPodLogs(ctx, clusterk8s.LogOptions{
					Namespace: options.Namespace, Pod: target.pod, Container: target.container,
					TailLines: options.TailLines, SinceSeconds: options.SinceSeconds,
					Previous: options.Previous, Timestamps: true, MaxBytes: sourceBytes,
				}, target.uid)
				results[i] = workloadLogResult{
					source: WorkloadLogSource{Pod: target.pod, Container: target.container, Reason: logReadReason(err), Truncated: logs.Truncated},
					text:   logs.Text,
				}
			}
		})
	}
	workers.Wait()

	out := WorkloadLogs{
		Namespace: options.Namespace, Kind: options.Kind, Name: options.Name,
		MatchedPods: matchedPods, OmittedSources: omitted, Sources: make([]WorkloadLogSource, 0, len(results)),
	}
	out.Text, out.Truncated = mergeWorkloadLogLines(results, mergedBytes)
	out.Truncated = out.Truncated || omitted > 0
	for _, result := range results {
		out.Sources = append(out.Sources, result.source)
		out.Truncated = out.Truncated || result.source.Truncated
	}
	return out, nil
}

type workloadLogTarget struct {
	pod, uid, container string
}

func (s *ClusterService) workloadLogTargets(ctx context.Context, workload domain.Target, containerName, expectedUID string) ([]workloadLogTarget, int, error) {
	if err := s.authorize(ctx, "resource.get", false, []domain.Target{workload}, nil); err != nil {
		return nil, 0, err
	}
	podTarget := domain.Target{APIVersion: "v1", Kind: "Pod", Namespace: workload.Namespace}
	if err := s.authorize(ctx, "resource.list", false, []domain.Target{podTarget}, nil); err != nil {
		return nil, 0, err
	}

	pods, err := s.client.WorkloadLogPods(ctx, workload.Namespace, workload.Kind, workload.Name, expectedUID)
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(pods, func(a, b clusterk8s.WorkloadLogPod) int { return strings.Compare(a.Name, b.Name) })

	var targets []workloadLogTarget
	for _, pod := range pods {
		containers := pod.Containers
		if containerName != "" {
			containers = []string{containerName}
		}
		for _, container := range containers {
			targets = append(targets, workloadLogTarget{pod.Name, pod.UID, container})
		}
	}

	return targets, len(pods), nil
}

func logReadReason(err error) string {
	var failure *fault.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded), kerrors.IsTimeout(err), kerrors.IsServerTimeout(err):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &failure):
		return failure.Reason
	case kerrors.IsForbidden(err):
		return "forbidden"
	case kerrors.IsNotFound(err):
		return "not_found"
	case kerrors.IsBadRequest(err), kerrors.IsInvalid(err):
		return "invalid_argument"
	default:
		return "upstream_unavailable"
	}
}

func mergeWorkloadLogLines(results []workloadLogResult, maxBytes int) (string, bool) {
	type line struct {
		at                      time.Time
		timestamp, source, text string
	}

	var lines []line
	for _, result := range results {
		if result.text == "" {
			continue
		}
		source := "[" + result.source.Pod + "/" + result.source.Container + "] "
		for text := range strings.SplitSeq(strings.TrimSuffix(result.text, "\n"), "\n") {
			timestamp, message, found := strings.Cut(text, " ")
			if found {
				if at, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
					lines = append(lines, line{at: at, timestamp: timestamp + " ", source: source, text: message})
					continue
				}
			}
			lines = append(lines, line{source: source, text: text})
		}
	}
	slices.SortStableFunc(lines, func(a, b line) int { return a.at.Compare(b.at) })

	// Keep the newest complete lines when the merged response reaches its byte limit.
	start, size := len(lines), 0
	for start > 0 {
		entry := lines[start-1]
		length := len(entry.timestamp) + len(entry.source) + len(entry.text) + 1
		if size+length > maxBytes {
			break
		}
		size += length
		start--
	}
	var text strings.Builder
	text.Grow(size)
	for _, entry := range lines[start:] {
		text.WriteString(entry.timestamp)
		text.WriteString(entry.source)
		text.WriteString(entry.text)
		text.WriteByte('\n')
	}
	return text.String(), start > 0
}
