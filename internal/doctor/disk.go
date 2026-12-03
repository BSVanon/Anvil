package doctor

import "golang.org/x/sys/unix"

// DiskUsage is the portable subset needed by disk.space.
type DiskUsage struct {
	TotalBytes     uint64
	AvailableBytes uint64
}

// StatFSFunc makes filesystem accounting deterministic in tests.
type StatFSFunc func(string) (DiskUsage, error)

func systemStatFS(path string) (DiskUsage, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return DiskUsage{}, err
	}
	return DiskUsage{
		TotalBytes:     stat.Blocks * uint64(stat.Bsize),
		AvailableBytes: stat.Bavail * uint64(stat.Bsize),
	}, nil
}

func diskResult(pathKind, path string, stat StatFSFunc) Result {
	if pathKind == "tx_folder" && path == "" {
		return Result{ID: "disk.space", Status: StatusSkipped, Code: CodeNotConfigured, Fields: map[string]any{"path_kind": pathKind}}
	}
	usage, err := stat(path)
	if err != nil || usage.TotalBytes == 0 || usage.AvailableBytes > usage.TotalBytes {
		return Result{ID: "disk.space", Status: StatusWarn, Code: CodeUnavailable, Fields: map[string]any{"path_kind": pathKind}}
	}
	usedPercent := float64(usage.TotalBytes-usage.AvailableBytes) * 100 / float64(usage.TotalBytes)
	status, summary := StatusOK, "filesystem space is available"
	if usedPercent >= 95 {
		status, summary = StatusWarn, "filesystem space is nearly exhausted"
	}
	return Result{ID: "disk.space", Status: status, Summary: summary, Fields: map[string]any{
		"path_kind": pathKind, "total_bytes": usage.TotalBytes,
		"available_bytes": usage.AvailableBytes, "used_percent": usedPercent,
	}}
}
