#!/usr/bin/env python3
"""Paired benchmark of ytd's generic downloader against yt-dlp.

Each round runs every tool once, back to back, starting with a different one
each time. The metric is the per-round ratio t_yt-dlp / t_ytd, summarised as
in bench.py: geometric mean and 95% t-interval. yt-dlp runs as it comes (one
connection) and with -N 8. A first round that does not count fills the CDN's
cache, so no tool pays for that. The outputs of round 1 are compared packet by
packet.

    go build -o bench/ytd .
    python3 bench/generic.py --name hls --url https://test-streams.mux.dev/x36xhzz/x36xhzz.m3u8 --rounds 5
"""
import argparse
import json
import os
import shutil
import statistics as st
import subprocess
import sys
import time

from bench import ci_ratio, sh

HERE = os.path.dirname(os.path.abspath(__file__))


def command(tool, a, d):
    if tool == "ytd":
        return [a.ytd, a.url, "--best", "-o", d] + (["--format", a.format] if a.format else [])
    cmd = ["yt-dlp", "--ignore-config", "--no-warnings", "-f", a.select, "-o", os.path.join(d, "out.%(ext)s"), a.url]
    if a.format:
        cmd += ["--merge-output-format", a.format]
    return cmd + (["-N", "8"] if tool == "yt-dlp -N 8" else [])


def packets(path):
    """Packet count and checksum of every stream, in an order that does not
    depend on the file."""
    out = {}
    for line in sh(["ffmpeg", "-v", "error", "-i", path, "-map", "0:v?", "-map", "0:a?", "-c", "copy",
                    "-f", "streamhash", "-hash", "md5", "-"]).splitlines():
        if not line.startswith("#"):
            i, _, digest = [x.strip() for x in line.split(",")]
            out[i] = digest
    count = sh(["ffprobe", "-v", "error", "-count_packets", "-show_entries", "stream=codec_type,codec_name,height,nb_read_packets",
                "-of", "csv=p=0", path]).split()
    return sorted(out.values()), sorted(count)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--name", required=True)
    ap.add_argument("--url", required=True)
    ap.add_argument("--select", default="bv*+ba/b", help="yt-dlp's -f")
    ap.add_argument("--format", default="", help="container for both tools")
    ap.add_argument("--rounds", type=int, default=5)
    ap.add_argument("--ytd", default=os.path.join(HERE, "ytd"))
    ap.add_argument("--root", default=os.path.join(HERE, "runs"))
    a = ap.parse_args()
    tools = ["ytd", "yt-dlp", "yt-dlp -N 8"]
    work = os.path.join(a.root, a.name)
    if os.path.exists(work):
        sys.exit(f"{work} exists; remove it first")

    times, kept, size = {t: [] for t in tools}, {}, {}
    for rnd in range(-1, a.rounds):  # -1 warms up
        took = {}
        for tool in tools[rnd % 3:] + tools[:rnd % 3]:
            d = os.path.join(work, f"{tool.replace(' ', '')}-{rnd}")
            os.makedirs(d)
            t0 = time.monotonic()
            p = subprocess.run(command(tool, a, d), capture_output=True, text=True)
            dt = time.monotonic() - t0
            files = [os.path.join(d, f) for f in os.listdir(d) if not f.endswith((".part", ".ytdl"))]
            if p.returncode != 0 or len(files) != 1:
                print(f"  !! {tool} failed: {(p.stderr or p.stdout).strip()[-300:]}", flush=True)
                continue
            took[tool] = dt
            if tool not in kept:
                kept[tool], size[tool] = files[0], os.path.getsize(files[0])
            else:
                shutil.rmtree(d)
        print((f"r{rnd + 1}  " if rnd >= 0 else "warm-up  ") + "  ".join(f"{t} {v:.2f}s" for t, v in took.items()), flush=True)
        if rnd >= 0 and len(took) == len(tools):  # a round counts only if every tool finished
            for t, v in took.items():
                times[t].append(v)

    if not times["ytd"]:
        sys.exit("no complete round")
    summary = {"name": a.name, "url": a.url, "rounds": len(times["ytd"]), "times": times, "sizes": size}
    print(f"\n== {a.name}: {len(times['ytd'])} rounds")
    for t in tools:
        line = f"{t:12s} median {st.median(times[t]):6.2f}s  {size[t] / 2**20:7.1f} MiB"
        if t != "ytd":
            r = summary[f"speedup over {t}"] = ci_ratio([b / y for b, y in zip(times[t], times["ytd"])])
            line += f"  ytd is {r[0]:.2f}x as fast (95% CI {r[1]:.2f}-{r[2]:.2f})"
        print(line)
    ours, theirs = packets(kept["ytd"]), packets(kept["yt-dlp"])
    summary["same_streams"], summary["same_packets"] = ours[0] == theirs[0], ours[1] == theirs[1]
    print(f"same bitstreams: {summary['same_streams']}, same packet counts: {summary['same_packets']} {ours[1]} {theirs[1]}")
    with open(work + ".json", "w") as f:
        json.dump(summary, f, indent=1)
    shutil.rmtree(work)


if __name__ == "__main__":
    main()
