//go:build windows

package hardware

import (
	"context"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pdhFmtDouble     = 0x00000200
	pdhFmtNoCap100   = 0x00008000
	pdhMoreData      = 0x800007D2
	pdhStatusSuccess = 0x00000000
)

var (
	pdhDLL                        = windows.NewLazySystemDLL("pdh.dll")
	procPdhOpenQueryW             = pdhDLL.NewProc("PdhOpenQueryW")
	procPdhAddEnglishCounterW     = pdhDLL.NewProc("PdhAddEnglishCounterW")
	procPdhCollectQueryData       = pdhDLL.NewProc("PdhCollectQueryData")
	procPdhGetFormattedCounterArr = pdhDLL.NewProc("PdhGetFormattedCounterArrayW")
	procPdhCloseQuery             = pdhDLL.NewProc("PdhCloseQuery")
)

// PDH_FMT_COUNTERVALUE has a DWORD status followed by an 8-byte aligned union.
type pdhFmtCounterValue struct {
	CStatus     uint32
	_           uint32
	DoubleValue float64
}

type pdhFmtCounterValueItemW struct {
	Name     *uint16
	FmtValue pdhFmtCounterValue
}

// WindowsGPUSampler reads GPU utilization, per-process dedicated memory and
// adapter memory from Windows' GPU performance counters. It covers NVIDIA, AMD
// and Intel adapters without vendor tools.
type WindowsGPUSampler struct {
	mu             sync.Mutex
	now            func() time.Time
	query          uintptr
	procCounter    uintptr
	engineCounter  uintptr
	adapterCounter uintptr
	started        bool
	baselineTaken  bool
}

func (s *WindowsGPUSampler) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func pdhCheck(r uintptr) error {
	status := uint32(r)
	if status == pdhStatusSuccess {
		return nil
	}
	return fmt.Errorf("PDH status 0x%08x", status)
}

func pdhCall(r, _ uintptr, _ error) error { return pdhCheck(r) }

func pdhAddCounter(query uintptr, path string) (uintptr, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var counter uintptr
	if err := pdhCall(procPdhAddEnglishCounterW.Call(query, uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(&counter)))); err != nil {
		return 0, fmt.Errorf("add %s: %w", path, err)
	}
	return counter, nil
}

func (s *WindowsGPUSampler) ensureQuery() error {
	if s.started {
		return nil
	}
	var query uintptr
	if err := pdhCall(procPdhOpenQueryW.Call(0, 0, uintptr(unsafe.Pointer(&query)))); err != nil {
		return fmt.Errorf("open query: %w", err)
	}
	procC, err := pdhAddCounter(query, `\GPU Process Memory(*)\Dedicated Usage`)
	if err != nil {
		procPdhCloseQuery.Call(query)
		return err
	}
	engineC, err := pdhAddCounter(query, `\GPU Engine(*)\Utilization Percentage`)
	if err != nil {
		procPdhCloseQuery.Call(query)
		return err
	}
	adapterC, _ := pdhAddCounter(query, `\GPU Adapter Memory(*)\Dedicated Usage`)
	s.query, s.procCounter, s.engineCounter, s.adapterCounter = query, procC, engineC, adapterC
	s.started = true
	if err := pdhCall(procPdhCollectQueryData.Call(query)); err != nil {
		return fmt.Errorf("prime query: %w", err)
	}
	s.baselineTaken = true
	return nil
}

func pdhRawItems(counter uintptr, format uint32) ([]gpuCounterItem, error) {
	var size, count uint32
	r, _, _ := procPdhGetFormattedCounterArr.Call(counter, uintptr(format),
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	status := uint32(r)
	if status == pdhMoreData {
		if size == 0 || count == 0 {
			return nil, nil
		}
		words := make([]uint64, (int(size)+7)/8)
		r, _, _ = procPdhGetFormattedCounterArr.Call(counter, uintptr(format),
			uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&words[0])))
		if err := pdhCheck(r); err != nil {
			return nil, err
		}
		itemSize := unsafe.Sizeof(pdhFmtCounterValueItemW{})
		base := unsafe.Pointer(&words[0])
		out := make([]gpuCounterItem, 0, count)
		for i := uintptr(0); i < uintptr(count); i++ {
			item := (*pdhFmtCounterValueItemW)(unsafe.Add(base, i*itemSize))
			name := ""
			if item.Name != nil {
				name = windows.UTF16PtrToString(item.Name)
			}
			out = append(out, gpuCounterItem{
				Name:  name,
				Value: item.FmtValue.DoubleValue,
				Valid: item.FmtValue.CStatus&0x80000000 == 0,
			})
		}
		return out, nil
	}
	if status == pdhStatusSuccess {
		return nil, nil
	}
	return nil, fmt.Errorf("PDH status 0x%08x", status)
}

func windowsAdapterMemoryTotal() uint64 {
	adapters, err := windowsDisplayAdapters()
	if err != nil {
		return 0
	}
	var total uint64
	for _, a := range adapters {
		if isSoftwareDisplayAdapter(a.Name) {
			continue
		}
		sum, ok := bytesAdd(total, a.MemoryBytes)
		if !ok {
			return 0
		}
		total = sum
	}
	return total
}

func (s *WindowsGPUSampler) Sample(ctx context.Context) (GPUSample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sample := GPUSample{At: s.clock(), Source: "windows-gpu-counters", Approximate: true}
	if err := ctx.Err(); err != nil {
		return sample, fmt.Errorf("%w: %v", ErrGPUMeteringUnavailable, err)
	}
	if err := s.ensureQuery(); err != nil {
		return sample, fmt.Errorf("%w: %v", ErrGPUMeteringUnavailable, err)
	}
	if err := pdhCall(procPdhCollectQueryData.Call(s.query)); err != nil {
		return sample, fmt.Errorf("%w: collect: %v", ErrGPUMeteringUnavailable, err)
	}
	engineItems, engineErr := pdhRawItems(s.engineCounter, pdhFmtDouble|pdhFmtNoCap100)
	busy, busyOK := 0.0, false
	if engineErr == nil {
		busy, busyOK = parseWindowsEngineUtilization(engineItems)
	}
	if !busyOK && !s.baselineTaken {
		return sample, fmt.Errorf("%w: GPU Engine counters not ready", ErrGPUMeteringUnavailable)
	}
	// Some Windows builds need a second collection after the first one for
	// percentage counters. Retry once after a short interval.
	if !busyOK {
		time.Sleep(50 * time.Millisecond)
		if err := pdhCall(procPdhCollectQueryData.Call(s.query)); err != nil {
			return sample, fmt.Errorf("%w: collect: %v", ErrGPUMeteringUnavailable, err)
		}
		engineItems, engineErr = pdhRawItems(s.engineCounter, pdhFmtDouble|pdhFmtNoCap100)
		if engineErr == nil {
			busy, busyOK = parseWindowsEngineUtilization(engineItems)
		}
	}
	if !busyOK {
		return sample, fmt.Errorf("%w: GPU Engine utilization unavailable", ErrGPUMeteringUnavailable)
	}

	procItems, procErr := pdhRawItems(s.procCounter, pdhFmtDouble)
	processes, procsKnown := []GPUProcessUsage{}, false
	if procErr == nil {
		processes, procsKnown = parseWindowsProcessMemory(procItems)
	}
	total := windowsAdapterMemoryTotal()
	if total == 0 {
		return sample, fmt.Errorf("%w: adapter VRAM total unavailable", ErrGPUMeteringUnavailable)
	}
	used := uint64(0)
	if s.adapterCounter != 0 {
		if adapterItems, err := pdhRawItems(s.adapterCounter, pdhFmtDouble); err == nil {
			if sum, ok := sumWindowsAdapterMemory(adapterItems); ok {
				used = sum
			}
		}
	}
	if used == 0 && procsKnown {
		var ok bool
		used, ok = sumProcessVRAM(processes)
		if !ok {
			used = 0
		}
	}
	sample.Available = true
	sample.BusyPct = busy
	sample.VRAMUsedBytes = used
	sample.VRAMTotalBytes = total
	sample.Processes = processes
	sample.ProcessesKnown = procsKnown
	return sample, nil
}

func sumProcessVRAM(processes []GPUProcessUsage) (uint64, bool) {
	var total uint64
	for _, p := range processes {
		sum, ok := bytesAdd(total, p.VRAMBytes)
		if !ok {
			return 0, false
		}
		total = sum
	}
	return total, true
}

var _ GPUSampler = (*WindowsGPUSampler)(nil)
