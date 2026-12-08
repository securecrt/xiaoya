#!/usr/bin/env python3
"""Analyze 8-channel S32_LE 48kHz audio captured from hw:0,3 on Xiaoya Mini.

Usage:
  # Direct live probe over SSH (with optional soft 440Hz tone test):
  python3 scripts/analyze_mic.py --host root@10.0.0.110 --tone

  # Or pipe raw PCM from arecord:
  ssh root@10.0.0.110 "arecord -D hw:0,3 -f S32_LE -r 48000 -c 8 -d 3 -t raw" | python3 scripts/analyze_mic.py
"""
import argparse
import math
import struct
import subprocess
import sys
import time


def analyze_pcm(raw: bytes, sample_rate: int = 48000, skip_sec: float = 0.5, tone_freq: float = 440.0) -> None:
    frame_bytes = 32  # 8 channels * 4 bytes (S32_LE)
    total_frames = len(raw) // frame_bytes
    if total_frames == 0:
        print("No audio frames captured.", file=sys.stderr)
        return

    skip_frames = min(int(sample_rate * skip_sec), total_frames // 3)
    ch = [[] for _ in range(8)]
    for i in range(skip_frames, total_frames):
        vals = struct.unpack_from("<8i", raw, i * frame_bytes)
        for c in range(8):
            ch[c].append(vals[c])

    m = len(ch[0])
    print(f"Analyzed {m} frames ({skip_sec:.2f}s..{total_frames / sample_rate:.2f}s @ {sample_rate}Hz)")

    means = []
    stds = []
    for c in range(8):
        xs = ch[c]
        mn, mx = min(xs), max(xs)
        mean = sum(xs) / m
        std = math.sqrt(sum((x - mean) ** 2 for x in xs) / m)
        diff_rms = math.sqrt(sum((xs[k] - xs[k - 1]) ** 2 for k in range(1, m)) / max(1, m - 1))
        re = sum((xs[k] - mean) * math.cos(2 * math.pi * tone_freq * k / sample_rate) for k in range(m)) * 2 / m
        im = sum((xs[k] - mean) * math.sin(2 * math.pi * tone_freq * k / sample_rate) for k in range(m)) * 2 / m
        tone_amp = math.hypot(re, im)
        means.append(mean)
        stds.append(std)
        print(
            f"CH{c}: 16b_range=[{mn >> 16:6d}, {mx >> 16:6d}] "
            f"ac_rms16={std / 65536:7.2f} diff_rms16={diff_rms / 65536:7.2f} "
            f"{int(tone_freq)}Hz_amp16={tone_amp / 65536:7.2f}"
        )

    diffs = [[ch[c][k] - ch[c][k - 1] for k in range(1, m, 4)] for c in range(8)]
    dstds = [math.sqrt(sum(v * v for v in d) / len(d)) for d in diffs]
    print("High-pass diff correlation (CH0..CH5):")
    for i in range(6):
        row = []
        for j in range(6):
            if dstds[i] < 1 or dstds[j] < 1:
                row.append("  n/a")
            else:
                cov = sum(diffs[i][k] * diffs[j][k] for k in range(len(diffs[i]))) / len(diffs[i])
                row.append(f"{cov / (dstds[i] * dstds[j]):5.2f}")
        print(f"  CH{i}:", " ".join(row))


def run_ssh_probe(host: str, seconds: int, with_tone: bool) -> bytes:
    cmd = [
        "ssh",
        host,
        f"arecord -D hw:0,3 -f S32_LE -r 48000 -c 8 -d {seconds} -t raw 2>/dev/null",
    ]
    rec = subprocess.Popen(cmd, stdout=subprocess.PIPE)
    if with_tone:
        time.sleep(1.0)
        tone = b"".join(
            struct.pack("<h", int(1200 * math.sin(2 * math.pi * 440 * i / 24000)))
            for i in range(int(24000 * 0.6))
        )
        play = subprocess.Popen(
            [
                "ssh",
                host,
                "pacat --playback --rate=24000 --format=s16le --channels=1 --latency-msec=40",
            ],
            stdin=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        play.communicate(tone)
    raw, _ = rec.communicate()
    return raw


def main() -> None:
    parser = argparse.ArgumentParser(description="Analyze Xiaoya Mini 8-channel mic capture.")
    parser.add_argument("--host", help="SSH target, e.g. root@10.0.0.110 (omit to read stdin)")
    parser.add_argument("--seconds", type=int, default=3, help="Capture duration in seconds")
    parser.add_argument("--tone", action="store_true", help="Play a soft 440Hz tone to test loopback")
    args = parser.parse_args()

    if args.host:
        raw = run_ssh_probe(args.host, args.seconds, args.tone)
        skip = 1.1 if args.tone else 0.5
        analyze_pcm(raw, skip_sec=skip)
    else:
        raw = sys.stdin.buffer.read()
        analyze_pcm(raw)


if __name__ == "__main__":
    main()
