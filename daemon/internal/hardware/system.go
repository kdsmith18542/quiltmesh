package hardware

// SystemSample is a live, metadata-only snapshot of host RAM and disk space
// used for the local resource meters. Values are platform samples, not
// donation usage.
type SystemSample struct {
	RAMTotalBytes     uint64 `json:"ramTotalBytes"`
	RAMAvailableBytes uint64 `json:"ramAvailableBytes"`
	DiskTotalBytes    uint64 `json:"diskTotalBytes"`
	DiskFreeBytes     uint64 `json:"diskFreeBytes"`
}

// DiskUsage returns filesystem total/free capacity for dir (zero on error).
func DiskUsage(dir string) (total, free uint64) {
	return diskUsage(dir)
}

// SampleSystem reads current RAM availability and filesystem capacity for dir.
// Unsupported values are zero rather than guessed.
func SampleSystem(dir string) SystemSample {
	var p Profile
	readMeminfo(&p)
	total, free := diskUsage(dir)
	return SystemSample{
		RAMTotalBytes:     p.RAMTotalBytes,
		RAMAvailableBytes: p.RAMAvailableBytes,
		DiskTotalBytes:    total,
		DiskFreeBytes:     free,
	}
}
