#!/bin/sh
# Boot-time hook invoked by /etc/rc.local when both /data/burn-in/burn.sh and /data/test.wav exist.

export HOME=/root
export PATH=/data/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# Suppress kernel console spam (e.g. [LED]sn3xxx_led_set, one line per LED
# sysfs write) on UART. Level 3 did not stop these on the Rokid 4.9 kernel,
# so use the minimum console level, 1 (only KERN_EMERG reaches the console).
# Messages still go to the ring buffer, so `dmesg` keeps working.
dmesg -n 1 2>/dev/null || echo "1 4 1 7" > /proc/sys/kernel/printk 2>/dev/null || true

# Silence stock Rokid audio during the takeover window: the Rokid
# services are only stopped after Wi-Fi is up (see the boot helper
# below), and the stock voice assistant plays its boot greeting during
# that window, only to be cut off mid-sentence. Mute the hardware
# master volume now; xiaoya-ai restores the configured volume via
# amixer the moment it starts, then speaks its own greeting.
amixer set Master 0 >/dev/null 2>&1 || true

mkdir -p /data/root/.ssh /data/xiaoya /data/etc
if [ ! -L /root ] && ! grep -q ' /root ' /proc/mounts; then
    mount --bind /data/root /root 2>/dev/null || true
fi

# Timezone override: rootfs is read-only squashfs with /etc/localtime -> Asia/Shanghai.
TZ_FILE=/data/zoneinfo/America_Los_Angeles
if [ -f "$TZ_FILE" ] && ! grep -q 'zoneinfo/Asia/Shanghai' /proc/mounts; then
    mount --bind "$TZ_FILE" /etc/localtime 2>/dev/null || true
fi

# NTP override: replace dead ntp.rokid.com with Google/Cloudflare/pool NTP.
NTP_CONF=/data/etc/timesyncd.conf
if [ -f "$NTP_CONF" ] && ! grep -q ' /etc/systemd/timesyncd.conf ' /proc/mounts; then
    mount --bind "$NTP_CONF" /etc/systemd/timesyncd.conf 2>/dev/null || true
fi

if ! pidof dropbear >/dev/null 2>&1; then
    /data/bin/dropbear -r /data/ssh/dropbear_ed25519_host_key -p 22 -B
fi

ensure_wifi() {
    # Wait briefly for wpa_supplicant to finish associating on its own.
    k=0
    while [ "$k" -lt 8 ]; do
        if wpa_cli status 2>/dev/null | grep -q 'wpa_state=COMPLETED'; then
            return 0
        fi
        sleep 1
        k=$((k + 1))
    done

    echo "[burn] Wi-Fi not yet connected, ensuring wpa_supplicant network is enabled..."
    if wpa_cli list_networks 2>/dev/null | grep -q '^[0-9]'; then
        wpa_cli enable_network 0 >/dev/null 2>&1 || true
        wpa_cli select_network 0 >/dev/null 2>&1 || true
        wpa_cli reconnect >/dev/null 2>&1 || true
    elif [ -f /data/rokid_wifi.json ]; then
        ssid=$(sed -n 's/.*"S"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' /data/rokid_wifi.json | head -n 1)
        psk=$(sed -n 's/.*"P"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' /data/rokid_wifi.json | head -n 1)
        if [ -n "$ssid" ]; then
            nid=$(wpa_cli add_network 2>/dev/null | tail -n 1)
            if [ -n "$nid" ]; then
                wpa_cli set_network "$nid" ssid "\"$ssid\"" >/dev/null 2>&1 || true
                if [ -n "$psk" ]; then
                    wpa_cli set_network "$nid" psk "\"$psk\"" >/dev/null 2>&1 || true
                else
                    wpa_cli set_network "$nid" key_mgmt NONE >/dev/null 2>&1 || true
                fi
                wpa_cli enable_network "$nid" >/dev/null 2>&1 || true
                wpa_cli select_network "$nid" >/dev/null 2>&1 || true
                wpa_cli save_config >/dev/null 2>&1 || true
            fi
        fi
    fi

    k=0
    while [ "$k" -lt 10 ]; do
        if wpa_cli status 2>/dev/null | grep -q 'wpa_state=COMPLETED'; then
            dhcpcd -n wlan0 >/dev/null 2>&1 || true
            return 0
        fi
        sleep 1
        k=$((k + 1))
    done
    return 1
}

if [ -x /data/bin/xiaoya-ai ]; then
    (
        echo "[burn] boot helper started at $(date)"
        # Wait for PulseAudio before touching services
        i=0
        while [ "$i" -lt 20 ]; do
            if pidof pulseaudio >/dev/null 2>&1; then
                break
            fi
            sleep 1
            i=$((i + 1))
        done

        # Ensure Wi-Fi connects BEFORE stopping Rokid services, then sync NTP clock.
        if ensure_wifi; then
            echo "[burn] Wi-Fi connected, syncing time..."
            systemctl restart systemd-timesyncd 2>/dev/null || true
            sleep 2
        else
            echo "[burn] warn: Wi-Fi did not connect within timeout"
        fi

        # Relocate the stock wake engine's config directory to writable
        # /data and enable its processed-audio tap (port 30003): seed the
        # copy once from the stock directory, patch start.server, then
        # bind-mount the copy over the stock path and restart turenproc
        # once so it picks the copy up. After that turenproc is never
        # stopped again — it owns the mic permanently (wake detection +
        # beamforming/AEC/noise suppression), and xiaoya-ai only
        # subscribes to its event channel (30200) and the tap (30003).
        WD=/data/workdir_asr_cn
        if [ ! -f "$WD/ctc.xyxy.cfg" ]; then
            cp -r /system/workdir_asr_cn "$WD" 2>/dev/null || true
        fi
        if [ -f "$WD/ctc.xyxy.cfg" ] && ! grep -q 'start.server=30003' "$WD/ctc.xyxy.cfg"; then
            sed -i 's/^start.server=30017/start.server=30003,30017/' "$WD/ctc.xyxy.cfg" 2>/dev/null || true
        fi
        if [ -f "$WD/ctc.xyxy.cfg" ] && ! grep -q ' /system/workdir_asr_cn ' /proc/mounts; then
            echo "[burn] relocating turenproc config to $WD (tap 30003 on)"
            systemctl stop turenproc.service 2>/dev/null || true
            mount --bind "$WD" /system/workdir_asr_cn 2>/dev/null || true
            systemctl start turenproc.service 2>/dev/null || true
        fi

        # Stop closed Rokid services (preserve net_manager, supplicant, wifimonitor, dhcpcd, pulseaudio, bsa_server).
        # turenproc.service is NOT in this list: it owns the mic permanently
        # for stock wake-word detection and the processed-audio tap.
        for svc in light.service lumenflinger.service activation.service zygote.service \
                   cmccmqtt.service mqtt.service homebase.service voiceip.service track.service \
                   pivotdb.service servicemanager.service ota.timer; do
            systemctl stop "$svc" 2>/dev/null || true
        done

        if ! pidof xiaoya-ai >/dev/null 2>&1; then
            echo "[burn] starting xiaoya-ai at $(date)"
            nohup /data/bin/xiaoya-ai -addr :8080 -config /data/xiaoya/config.json >/tmp/xiaoya-ai.log 2>&1 &
        fi
    ) >/tmp/xiaoya-boot.log 2>&1 &
fi
