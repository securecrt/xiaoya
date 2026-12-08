#!/bin/sh
set -e

LED_DIR="/sys/class/leds"
INPUT_DEV="/dev/input/event2"
RGB_IDS="00 01 02 03 04 05 06 07 08 09 10 11"
STATUS_LEDS="net-led remote-led sys-led xmla-led"

write_led() {
    if [ -w "$1" ]; then
        printf '%s\n' "$2" > "$1"
    fi
}

stop_rokid() {
    echo "Stopping Rokid app/light/voice services (keeping net_manager, pulseaudio, bsa_server)..."
    for svc in light.service lumenflinger.service turenproc.service activation.service zygote.service; do
        systemctl stop "$svc" 2>/dev/null || true
    done
    echo "Done."
}

led_off() {
    for i in $RGB_IDS; do
        write_led "$LED_DIR/rgb${i}_red/brightness" 0
        write_led "$LED_DIR/rgb${i}_green/brightness" 0
        write_led "$LED_DIR/rgb${i}_blue/brightness" 0
    done
    write_led "$LED_DIR/rgb_global/brightness" 0
    for s in $STATUS_LEDS; do
        write_led "$LED_DIR/$s/brightness" 0
    done
}

led_set_one() {
    idx="$1"
    r="$2"
    g="$3"
    b="$4"
    write_led "$LED_DIR/rgb${idx}_red/brightness" "$r"
    write_led "$LED_DIR/rgb${idx}_green/brightness" "$g"
    write_led "$LED_DIR/rgb${idx}_blue/brightness" "$b"
}

led_set() {
    r="${1:-0}"
    g="${2:-0}"
    b="${3:-0}"
    write_led "$LED_DIR/rgb_global/brightness" 255
    for i in $RGB_IDS; do
        led_set_one "$i" "$r" "$g" "$b"
    done
}

led_demo() {
    echo "Running LED demo..."
    led_off
    write_led "$LED_DIR/rgb_global/brightness" 255

    echo "1) Full ring: Red -> Green -> Blue"
    led_set 255 0 0
    usleep 600000
    led_set 0 255 0
    usleep 600000
    led_set 0 0 255
    usleep 600000

    echo "2) Rotating cyan spinner (2 laps)"
    led_set 0 0 0
    for lap in 1 2; do
        prev=""
        for i in $RGB_IDS; do
            if [ -n "$prev" ]; then
                led_set_one "$prev" 0 0 0
            fi
            led_set_one "$i" 0 220 255
            prev="$i"
            usleep 40000
        done
        if [ -n "$prev" ]; then
            led_set_one "$prev" 0 0 0
        fi
    done

    echo "3) Breathing green pulse"
    led_set 0 255 60
    for lvl in 20 50 80 110 140 170 200 170 140 110 80 50 20; do
        write_led "$LED_DIR/rgb_global/brightness" "$lvl"
        usleep 50000
    done

    echo "4) Blinking 4 status LEDs"
    led_set 0 0 0
    for s in $STATUS_LEDS; do
        write_led "$LED_DIR/$s/brightness" 255
        usleep 200000
        write_led "$LED_DIR/$s/brightness" 0
    done

    led_off
    echo "LED demo finished."
}

btn_watch() {
    if [ ! -r "$INPUT_DEV" ]; then
        echo "Cannot read $INPUT_DEV" >&2
        exit 1
    fi
    echo "Watching buttons on $INPUT_DEV (press Ctrl+C to stop)..."
    trap 'led_off; exec 3<&-; exit 0' INT TERM
    write_led "$LED_DIR/rgb_global/brightness" 255

    exec 3<"$INPUT_DEV"
    while line=$(dd bs=24 count=1 <&3 2>/dev/null | od -An -j 16 -t u2); do
        [ -z "$line" ] && break
        set -- $line
        ev_type="${1:-}"
        ev_code="${2:-}"
        ev_val="${3:-}"
        [ "$ev_type" = "1" ] || continue

        case "$ev_code" in
            113) key_name="KEY_MUTE" ;;
            114) key_name="KEY_VOLUMEDOWN" ;;
            115) key_name="KEY_VOLUMEUP" ;;
            116) key_name="KEY_POWER" ;;
            *)   key_name="KEY_$ev_code" ;;
        esac

        case "$ev_val" in
            0) action="RELEASE" ;;
            1) action="PRESS" ;;
            2) action="HOLD" ;;
            *) action="VAL_$ev_val" ;;
        esac

        ts=$(date '+%H:%M:%S')
        printf '[%s] %s (code=%s) %s\n' "$ts" "$key_name" "$ev_code" "$action"

        if [ "$ev_val" = "1" ]; then
            case "$ev_code" in
                113) led_set 255 0 0 ;;
                114)
                    led_set 255 180 0
                    amixer get Master 2>/dev/null | grep -E 'Mono:|Playback' || true
                    ;;
                115)
                    led_set 0 255 0
                    amixer get Master 2>/dev/null | grep -E 'Mono:|Playback' || true
                    ;;
                116) led_set 0 220 255 ;;
                *)   led_set 180 180 255 ;;
            esac
        elif [ "$ev_val" = "0" ]; then
            led_off
        fi
    done
    exec 3<&-
}

run_bt_bounded() {
    secs="$1"
    shift
    (
        cd /data/bluetooth 2>/dev/null || cd /tmp
        "$@"
    ) &
    bt_pid=$!
    count=0
    while [ "$count" -lt "$secs" ]; do
        kill -0 "$bt_pid" 2>/dev/null || break
        sleep 1
        count=$((count + 1))
    done
    if kill -0 "$bt_pid" 2>/dev/null; then
        kill "$bt_pid" 2>/dev/null || true
    fi
    wait "$bt_pid" 2>/dev/null || true
}

bt_info() {
    echo "=== bsa_server PID ==="
    pidof bsa_server || echo "not running"
    echo "=== BT Address ==="
    run_bt_bounded 4 /usr/bin/bt_demo addr | grep -E 'BT MAC:|BT NAME:|bt addr result:' || true
    echo "=== BT Scan (6s) ==="
    run_bt_bounded 6 /usr/bin/bt_demo scan | grep -E 'scaned|Name:|Bdaddr:|bdaddr:|name |addr ' || true
}

bt_speaker_on() {
    echo "Enabling Bluetooth A2DP sink mode (phone can pair & play audio; press Ctrl+C to stop)..."
    cd /data/bluetooth 2>/dev/null || cd /tmp
    exec /usr/bin/bt_demo a2dpsink on
}

bt_speaker_off() {
    echo "Disabling Bluetooth A2DP sink mode..."
    killall bt_demo 2>/dev/null || true
    run_bt_bounded 3 /usr/bin/bt_demo a2dpsink off >/dev/null 2>&1 || true
    echo "Done."
}

case "${1:-}" in
    stop-rokid)     stop_rokid ;;
    led-off)        led_off ;;
    led-set)        led_set "${2:-0}" "${3:-0}" "${4:-0}" ;;
    led-demo)       led_demo ;;
    btn-watch)      btn_watch ;;
    bt-info)        bt_info ;;
    bt-speaker-on)  bt_speaker_on ;;
    bt-speaker-off) bt_speaker_off ;;
    *)
        echo "Usage: $0 {stop-rokid|led-off|led-set R G B|led-demo|btn-watch|bt-info|bt-speaker-on|bt-speaker-off}"
        exit 1
        ;;
esac
