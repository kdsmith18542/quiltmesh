package reciprocity

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/kdsmith18542/quiltmesh/daemon/internal/securefile"
)

const (
	portableStateVersion  = 0
	maxPortableStateBytes = 8 << 20
)

func ensurePortableStateDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if dir != "." && dir != string(filepath.Separator) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("reciprocity: invalid portable issuer state directory")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func readPortablePrivateState(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 ||
		!securefile.Private(path, info) || info.Size() <= 0 || info.Size() > maxPortableStateBytes {
		return nil, false, errors.New("reciprocity: invalid portable issuer state file")
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 || len(raw) > maxPortableStateBytes {
		return nil, false, errors.New("reciprocity: invalid portable issuer state file")
	}
	return raw, true, nil
}

func writePortablePrivateState(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if len(raw) == 0 || len(raw) > maxPortableStateBytes {
		return errors.New("reciprocity: portable issuer state too large")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(path, 0o600)
}

func portableStateHexHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == 32
}

func portableStateReceiptID(s string) bool {
	if len(s) != len("rcpt:")+64 || s[:len("rcpt:")] != "rcpt:" {
		return false
	}
	return portableStateHexHash(s[len("rcpt:"):])
}

type portableSpentState struct {
	ReceiptID string `json:"receipt_id"`
	ExpiresMs int64  `json:"expires_ms"`
}

type portableRequesterState struct {
	Hash     string  `json:"hash"`
	Credited float64 `json:"credited"`
}

type portableDeviceStateRecord struct {
	DeviceHash string                   `json:"device_hash"`
	Day        string                   `json:"day"`
	Credited   float64                  `json:"credited"`
	Requesters []portableRequesterState `json:"requesters,omitempty"`
}

type portableIssuerStateFile struct {
	V       int                         `json:"v"`
	Spent   []portableSpentState        `json:"spent"`
	Devices []portableDeviceStateRecord `json:"devices"`
}

func (p *PortableIssuer) loadStateLocked() error {
	raw, exists, err := readPortablePrivateState(p.statePath)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	var f portableIssuerStateFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("reciprocity: trailing portable issuer state")
	}
	if f.V != portableStateVersion || len(f.Spent) > MaxPortableSpent || len(f.Devices) > MaxPortableDevices {
		return errors.New("reciprocity: invalid portable issuer state bounds")
	}
	now := p.now().UTC()
	nowMs := now.UnixMilli()
	day := now.Format("2006-01-02")
	spent := make(map[string]int64, len(f.Spent))
	for _, row := range f.Spent {
		if !portableStateReceiptID(row.ReceiptID) || row.ExpiresMs <= 0 {
			return errors.New("reciprocity: invalid portable spent state")
		}
		if _, dup := spent[row.ReceiptID]; dup {
			return errors.New("reciprocity: duplicate portable spent state")
		}
		if row.ExpiresMs <= nowMs {
			continue
		}
		spent[row.ReceiptID] = row.ExpiresMs
	}
	if len(spent) > p.cfg.MaxSpent {
		return errors.New("reciprocity: portable spent state exceeds limit")
	}
	devices := make(map[string]*portableDeviceState, len(f.Devices))
	for _, row := range f.Devices {
		if !portableStateHexHash(row.DeviceHash) ||
			math.IsNaN(row.Credited) || math.IsInf(row.Credited, 0) || row.Credited < 0 {
			return errors.New("reciprocity: invalid portable device state")
		}
		if _, err := time.Parse("2006-01-02", row.Day); err != nil {
			return errors.New("reciprocity: invalid portable device day")
		}
		if _, dup := devices[row.DeviceHash]; dup {
			return errors.New("reciprocity: duplicate portable device state")
		}
		if len(row.Requesters) > p.cfg.MaxTrackedRequesters {
			return errors.New("reciprocity: portable requester state exceeds limit")
		}
		requesters := make(map[string]float64, len(row.Requesters))
		for _, req := range row.Requesters {
			if !portableStateHexHash(req.Hash) ||
				math.IsNaN(req.Credited) || math.IsInf(req.Credited, 0) || req.Credited < 0 {
				return errors.New("reciprocity: invalid portable requester state")
			}
			if _, dup := requesters[req.Hash]; dup {
				return errors.New("reciprocity: duplicate portable requester state")
			}
			requesters[req.Hash] = req.Credited
		}
		if row.Day != day {
			continue
		}
		devices[row.DeviceHash] = &portableDeviceState{day: row.Day, credited: row.Credited, requesters: requesters}
	}
	if len(devices) > p.cfg.MaxDevices {
		return errors.New("reciprocity: portable device state exceeds limit")
	}
	p.spent = spent
	p.devices = devices
	return nil
}

func (p *PortableIssuer) saveStateLocked() error {
	if p.statePath == "" {
		return nil
	}
	spentRows := make([]portableSpentState, 0, len(p.spent))
	for id, exp := range p.spent {
		spentRows = append(spentRows, portableSpentState{ReceiptID: id, ExpiresMs: exp})
	}
	sort.Slice(spentRows, func(i, j int) bool { return spentRows[i].ReceiptID < spentRows[j].ReceiptID })
	deviceRows := make([]portableDeviceStateRecord, 0, len(p.devices))
	for hash, st := range p.devices {
		if st == nil {
			continue
		}
		reqRows := make([]portableRequesterState, 0, len(st.requesters))
		for reqHash, reqCredited := range st.requesters {
			reqRows = append(reqRows, portableRequesterState{Hash: reqHash, Credited: reqCredited})
		}
		sort.Slice(reqRows, func(i, j int) bool { return reqRows[i].Hash < reqRows[j].Hash })
		deviceRows = append(deviceRows, portableDeviceStateRecord{
			DeviceHash: hash, Day: st.day, Credited: st.credited, Requesters: reqRows,
		})
	}
	sort.Slice(deviceRows, func(i, j int) bool { return deviceRows[i].DeviceHash < deviceRows[j].DeviceHash })
	return writePortablePrivateState(p.statePath, portableIssuerStateFile{
		V: portableStateVersion, Spent: spentRows, Devices: deviceRows,
	})
}
