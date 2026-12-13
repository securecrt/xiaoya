// Package system collects lightweight OS, CPU, memory, storage,
// and Wi-Fi telemetry. Everything is read directly from the kernel
// (/proc, netlink) — no external tools: the mainline rootfs has no
// working wpa_cli control path and no /proc/net/wireless.
package system

import (
	"encoding/binary"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Status struct {
	MemTotalMB   int     `json:"mem_total_mb"`
	MemUsedMB    int     `json:"mem_used_mb"`
	MemAvailMB   int     `json:"mem_avail_mb"`
	DiskPath     string  `json:"disk_path"`
	DiskTotalMB  int     `json:"disk_total_mb"`
	DiskFreeMB   int     `json:"disk_free_mb"`
	UptimeSec    int64   `json:"uptime_sec"`
	LoadAvg      string  `json:"load_avg"`
	Load1        float64 `json:"load1"`
	Load5        float64 `json:"load5"`
	Load15       float64 `json:"load15"`
	CPUCores     int     `json:"cpu_cores"`
	CPUUsagePct  float64 `json:"cpu_usage_pct"` // -1 until second sample
	CPUTempC     float64 `json:"cpu_temp_c"`    // -1 when thermal sensor unavailable
	WifiSSID     string  `json:"wifi_ssid"`
	WifiIP       string  `json:"wifi_ip"`
	WifiMAC      string  `json:"wifi_mac"`
	WifiSignalDB int     `json:"wifi_signal_dbm"`
}

// Collect gathers current system telemetry.
func Collect() Status {
	var st Status
	parseMemInfo(&st)
	parseDisk(&st)
	parseUptime(&st)
	parseLoadAvg(&st)
	parseCPU(&st)
	parseThermal(&st)
	parseWifi(&st)
	return st
}

func parseThermal(st *Status) {
	st.CPUTempC = -1
	paths := []string{"/sys/class/thermal/thermal_zone0/temp"}
	if matches, err := filepath.Glob("/sys/class/thermal/thermal_zone*/temp"); err == nil && len(matches) > 0 {
		paths = matches
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		raw, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
		if err != nil {
			continue
		}
		if raw > 1000 {
			raw /= 1000.0
		}
		if raw > -40 && raw < 150 {
			st.CPUTempC = math.Round(raw*10) / 10
			return
		}
	}
}

func parseMemInfo(st *Status) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	var totalKB, availKB, freeKB, buffersKB, cachedKB int
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB = v
		case "MemAvailable:":
			availKB = v
		case "MemFree:":
			freeKB = v
		case "Buffers:":
			buffersKB = v
		case "Cached:":
			cachedKB = v
		}
	}
	if availKB == 0 {
		availKB = freeKB + buffersKB + cachedKB
	}
	st.MemTotalMB = totalKB / 1024
	st.MemAvailMB = availKB / 1024
	if totalKB >= availKB {
		st.MemUsedMB = (totalKB - availKB) / 1024
	}
}

// parseDisk reports /data on stock firmware, falling back to the
// root filesystem where /data does not exist (mainline NFS rootfs).
func parseDisk(st *Status) {
	for _, path := range []string{"/data", "/"} {
		var fs syscall.Statfs_t
		if err := syscall.Statfs(path, &fs); err != nil || fs.Blocks == 0 {
			continue
		}
		bsize := uint64(fs.Bsize)
		st.DiskPath = path
		st.DiskTotalMB = int((fs.Blocks * bsize) / (1024 * 1024))
		st.DiskFreeMB = int((fs.Bavail * bsize) / (1024 * 1024))
		return
	}
}

func parseUptime(st *Status) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return
	}
	fields := strings.Fields(string(data))
	if len(fields) > 0 {
		if f, err := strconv.ParseFloat(fields[0], 64); err == nil {
			st.UptimeSec = int64(f)
		}
	}
}

func parseLoadAvg(st *Status) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return
	}
	fields := strings.Fields(string(data))
	if len(fields) >= 3 {
		st.LoadAvg = strings.Join(fields[:3], " ")
		st.Load1, _ = strconv.ParseFloat(fields[0], 64)
		st.Load5, _ = strconv.ParseFloat(fields[1], 64)
		st.Load15, _ = strconv.ParseFloat(fields[2], 64)
	}
}

var cpuMu sync.Mutex
var cpuPrevTotal, cpuPrevIdle uint64
var cpuPrevAt time.Time
var cpuLastPct float64 = -1

// parseCPU derives usage from /proc/stat deltas between Collect
// calls (the status endpoint polls regularly).
func parseCPU(st *Status) {
	st.CPUCores = runtime.NumCPU()
	st.CPUUsagePct = -1
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		var total, idle uint64
		for i, f := range fields {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				continue
			}
			total += v
			if i == 3 || i == 4 { // idle + iowait
				idle += v
			}
		}
		now := time.Now()
		cpuMu.Lock()
		if cpuPrevTotal == 0 {
			cpuPrevTotal, cpuPrevIdle, cpuPrevAt = total, idle, now
		} else if now.Sub(cpuPrevAt) >= 50*time.Millisecond {
			if total > cpuPrevTotal {
				dTotal := float64(total - cpuPrevTotal)
				var dIdle float64
				if idle > cpuPrevIdle {
					dIdle = float64(idle - cpuPrevIdle)
				}
				pct := 100 * (1 - dIdle/dTotal)
				if pct < 0 {
					pct = 0
				}
				if pct > 100 {
					pct = 100
				}
				cpuLastPct = pct
				st.CPUUsagePct = pct
			} else {
				st.CPUUsagePct = cpuLastPct
			}
			cpuPrevTotal, cpuPrevIdle, cpuPrevAt = total, idle, now
		} else if cpuLastPct >= 0 {
			st.CPUUsagePct = cpuLastPct
		}
		cpuMu.Unlock()
		return
	}
}

// ---- Wi-Fi via nl80211 generic netlink ----

const (
	nl80211CmdGetInterface = 5
	nl80211CmdGetStation   = 17
	nl80211AttrIfindex     = 3
	nl80211AttrStaInfo     = 21
	nl80211AttrSSID        = 52
	nl80211StaInfoSignal   = 7 // u8, dBm (signed byte on the wire)
)

func parseWifi(st *Status) {
	iface, err := net.InterfaceByName("wlan0")
	if err != nil {
		return
	}
	st.WifiMAC = iface.HardwareAddr.String()
	if addrs, err := iface.Addrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok {
				if ip4 := ipnet.IP.To4(); ip4 != nil {
					st.WifiIP = ip4.String()
					break
				}
			}
		}
	}
	ssid, signal, err := nl80211Wifi(iface.Index)
	if err != nil {
		return
	}
	st.WifiSSID = ssid
	st.WifiSignalDB = signal
}

type nlAttr struct {
	typ  uint16
	data []byte
}

func nlAttrs(b []byte) []nlAttr {
	var out []nlAttr
	for len(b) >= 4 {
		l := int(binary.LittleEndian.Uint16(b[0:2]))
		if l < 4 || l > len(b) {
			break
		}
		// Mask NLA_F_NESTED/NLA_F_NET_BYTEORDER flag bits.
		out = append(out, nlAttr{binary.LittleEndian.Uint16(b[2:4]) & 0x3fff, b[4:l]})
		l = (l + 3) &^ 3
		if l > len(b) {
			break
		}
		b = b[l:]
	}
	return out
}

func nlMakeAttr(typ uint16, data []byte) []byte {
	l := 4 + len(data)
	b := make([]byte, (l+3)&^3)
	binary.LittleEndian.PutUint16(b[0:2], uint16(l))
	binary.LittleEndian.PutUint16(b[2:4], typ)
	copy(b[4:], data)
	return b
}

// nl80211Wifi resolves the nl80211 family, then reads SSID via
// GET_INTERFACE and signal via a GET_STATION dump (the AP station).
func nl80211Wifi(ifindex int) (string, int, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_GENERIC)
	if err != nil {
		return "", 0, err
	}
	defer syscall.Close(fd)
	tv := syscall.Timeval{Sec: 2}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return "", 0, err
	}

	seq := uint32(1)
	request := func(family uint16, cmd uint8, flags uint16, attrs []byte) ([][]nlAttr, error) {
		seq++
		// nlmsghdr(16) + genlmsghdr(4) + attrs
		msg := make([]byte, 20+len(attrs))
		binary.LittleEndian.PutUint32(msg[0:4], uint32(len(msg)))
		binary.LittleEndian.PutUint16(msg[4:6], family)
		binary.LittleEndian.PutUint16(msg[6:8], flags|syscall.NLM_F_REQUEST)
		binary.LittleEndian.PutUint32(msg[8:12], seq)
		msg[16] = cmd
		msg[17] = 1 // genl version
		copy(msg[20:], attrs)
		if err := syscall.Sendto(fd, msg, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
			return nil, err
		}
		var replies [][]nlAttr
		buf := make([]byte, 65536)
		for {
			n, _, err := syscall.Recvfrom(fd, buf, 0)
			if err != nil {
				return replies, err
			}
			for off := 0; off+16 <= n; {
				l := int(binary.LittleEndian.Uint32(buf[off:]))
				if l < 16 || off+l > n {
					return replies, nil
				}
				typ := binary.LittleEndian.Uint16(buf[off+4:])
				body := buf[off+16 : off+l]
				switch typ {
				case syscall.NLMSG_DONE:
					return replies, nil
				case syscall.NLMSG_ERROR:
					if len(body) >= 4 {
						if code := int32(binary.LittleEndian.Uint32(body)); code != 0 {
							return replies, syscall.Errno(-code)
						}
					}
					return replies, nil
				default:
					if len(body) >= 4 { // genlmsghdr
						replies = append(replies, nlAttrs(body[4:]))
					}
				}
				off += (l + 3) &^ 3
				if flags&syscall.NLM_F_DUMP == 0 {
					return replies, nil
				}
			}
			if flags&syscall.NLM_F_DUMP == 0 {
				return replies, nil
			}
		}
	}

	// Resolve family id: ctrl (16) GETFAMILY(3), attr family name(2)
	replies, err := request(16, 3, 0, nlMakeAttr(2, append([]byte("nl80211"), 0)))
	if err != nil || len(replies) == 0 {
		return "", 0, err
	}
	var family uint16
	for _, a := range replies[0] {
		if a.typ == 1 && len(a.data) >= 2 { // CTRL_ATTR_FAMILY_ID
			family = binary.LittleEndian.Uint16(a.data)
		}
	}
	if family == 0 {
		return "", 0, syscall.ENOENT
	}

	ifAttr := make([]byte, 4)
	binary.LittleEndian.PutUint32(ifAttr, uint32(ifindex))

	var ssid string
	if replies, err := request(family, nl80211CmdGetInterface, 0, nlMakeAttr(nl80211AttrIfindex, ifAttr)); err == nil {
		for _, attrs := range replies {
			for _, a := range attrs {
				if a.typ == nl80211AttrSSID {
					ssid = string(a.data)
				}
			}
		}
	}

	signal := 0
	if replies, err := request(family, nl80211CmdGetStation, syscall.NLM_F_DUMP, nlMakeAttr(nl80211AttrIfindex, ifAttr)); err == nil {
		for _, attrs := range replies {
			for _, a := range attrs {
				if a.typ != nl80211AttrStaInfo {
					continue
				}
				for _, sub := range nlAttrs(a.data) {
					if sub.typ == nl80211StaInfoSignal && len(sub.data) >= 1 {
						signal = int(int8(sub.data[0]))
					}
				}
			}
		}
	}
	return ssid, signal, nil
}
