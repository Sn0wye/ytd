#!/usr/bin/env python3
"""How many pages ytd's generic extractor gets, compared with yt-dlp.

The corpus is the one yt-dlp tests its own generic extractor with: the pages
of GenericIE's tests plus the pages that embed a supported player
(_WEBPAGE_TESTS). Many are years old, so what counts is the share of those
yt-dlp still resolves. Nothing is downloaded beyond pages and manifests.

    go build -o bench/genericprobe-bin ./bench/genericprobe
    python3 bench/coverage.py

It needs the yt-dlp command and its Python module. If yt-dlp brings its own
Python (Homebrew), run the script with the interpreter on the first line of
$(which yt-dlp).

Results go to bench/runs/coverage.json, with yt-dlp's kept there for the next
run (--refresh asks it again).
"""
import argparse
import concurrent.futures as cf
import json
import os
import subprocess

HERE = os.path.dirname(os.path.abspath(__file__))


def corpus():
    from yt_dlp.extractor import gen_extractor_classes
    from yt_dlp.extractor.generic import GenericIE

    urls = {}

    def add(test, source):
        url, infos = test.get("url", ""), [test, *(test.get("playlist") or [])]
        adult = any((i.get("info_dict") or {}).get("age_limit") == 18 for i in infos)
        if url.startswith("http") and not test.get("skip") and not adult:
            urls.setdefault(url, source)

    for t in GenericIE._TESTS:
        add(t, "Generic")
    for c in gen_extractor_classes():
        if c is not GenericIE:
            for t in getattr(c, "_WEBPAGE_TESTS", None) or []:
                add(t, c.__name__)
    return [{"url": u, "source": s} for u, s in urls.items()]


def run(cmd, timeout):
    try:
        return subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        return subprocess.CompletedProcess(cmd, 1, "", "timed out")


def ask_ytdlp(row):
    p = run(["yt-dlp", "--ignore-config", "-J", "--flat-playlist", "--socket-timeout", "15", row["url"]], 90)
    row["ytdlp"] = p.returncode == 0
    if p.returncode != 0:
        row["ytdlp_error"] = p.stderr.strip()[-300:]


def ask_ytd(row, probe):
    p = run([probe, row["url"]], 45)
    found = json.loads(p.stdout) if p.stdout else {"ok": False, "err": p.stderr[-300:]}
    row["ytd"], row["found"] = found["ok"], found


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--probe", default=os.path.join(HERE, "genericprobe-bin"))
    ap.add_argument("--out", default=os.path.join(HERE, "runs", "coverage.json"))
    ap.add_argument("--refresh", action="store_true", help="ask yt-dlp again")
    a = ap.parse_args()

    def ask(key, one):
        # Old sites are slow: what fails is asked again with less going on.
        with cf.ThreadPoolExecutor(12) as ex:
            list(ex.map(one, rows))
        with cf.ThreadPoolExecutor(4) as ex:
            list(ex.map(one, [r for r in rows if not r[key]]))

    if os.path.exists(a.out) and not a.refresh:
        with open(a.out) as f:
            rows = json.load(f)
    else:
        rows = corpus()
        ask("ytdlp", ask_ytdlp)
    ask("ytd", lambda r: ask_ytd(r, a.probe))
    os.makedirs(os.path.dirname(a.out), exist_ok=True)
    with open(a.out, "w") as f:
        json.dump(rows, f, indent=1)

    both = sum(r["ytd"] and r["ytdlp"] for r in rows)
    theirs, ours = sum(r["ytdlp"] for r in rows), sum(r["ytd"] for r in rows)
    print(f"{len(rows)} pages: yt-dlp {theirs}, ytd {ours}; ytd gets {both} of yt-dlp's {theirs} ({both / max(theirs, 1):.0%}) "
          f"and {ours - both} it does not")
    for r in rows:
        if r["ytdlp"] and not r["ytd"]:
            print(f"  missing {r['source']:16s} {r['url'][:90]}\n          {r['found'].get('err', '')[:160]}")


if __name__ == "__main__":
    main()
