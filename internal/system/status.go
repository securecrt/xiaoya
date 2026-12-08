// Package system collects lightweight OS, memory, storage, and Wi-Fi telemetry.
package system

import (
	"context"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"xiaoya-ai/internal/executil"
)

type Status struct {
	MemTotalMB   int     `json:"mem_total_mb"`
	MemUsedMB    int     `json:"mem_used_mb"`
	MemAvailMB   int     `json:"mem_avail_mb"`
	DiskTotalMB  int     `json:"disk_total_mb"`
	DiskFreeMB   int     `json:"disk_free_mb"`
	UptimeSec    int64   `json:"uptime_sec"`
	LoadAvg      string  `json:"load_avg"`
	WifiSSID     string  `json:"wifi_ssid"`
	WifiIP       string  `json:"wifi_ip"`
	WifiMAC      string  `json:"wifi_mac"`
	WifiSignalDB int     `json:"wifi_signal_dbm"`
}

// Collect gathers current system telemetry.
func Collect() Status {
	var st Status
	parseMemInfo(&st)
	parseStatFS("/data", &st)
	parseUptime(&st)
	parseLoadAvg(&st)
	parseWifi(&st)
	return st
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

func parseStatFS(path string, st *Status) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return
	}
	bsize := uint64(fs.Bsize)
	st.DiskTotalMB = int((fs.Blocks * bsize) / (1024 * 1024))
	st.DiskFreeMB = int((fs.Bavail * bsize) / (1024 * 1024))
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
	}
}

func parseWifi(st *Status) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := executil.CommandContext(ctx, "wpa_cli", "status").Output()
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			parts := strings.SplitN(strings.TrimSpace(line), "=", 2)
			if len(parts) != 2 {
				continue
			}
			switch parts[0] {
			case "ssid":
				st.WifiSSID = parts[1]
			case "ip_address":
				st.WifiIP = parts[1]
			case "address":
				st.WifiMAC = parts[1]
			}
		}
	}
	data, err := os.ReadFile("/proc/net/wireless")
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "wlan0:") {
				fields := strings.Fields(line)
				if len(fields) >= 4 {
					lvl := strings.TrimSuffix(fields[3], ".")
					if v, err := strconv.Atoi(lvl); err == nil {
						st.WifiSignalDB = v
					}
				}
			}
		}
	}
}
