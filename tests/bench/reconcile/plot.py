#!/usr/bin/env python3
# Copyright 2025 Democratized Data Foundation
#
# Use of this software is governed by the Business Source License
# included in the file licenses/BSL.txt.
#
# As of the Change Date specified in that file, in accordance with
# the Business Source License, use of this software will be governed
# by the Apache License, Version 2.0, included in the file
# licenses/APL.txt.

"""Render the reconciliation comparison CSV into dependency-free SVG charts.

Reads data/comparison.csv (produced by `DEFRA_RECONCILE_REPORT=1 go test`) and
writes one SVG per chart into plots/, plus an index.html that embeds them with a
short narrative. Pure standard library so it runs anywhere without matplotlib.

Usage: python3 plot.py
"""

import csv
import math
import os

HERE = os.path.dirname(os.path.abspath(__file__))
DATA = os.path.join(HERE, "data", "comparison.csv")
PLOTS = os.path.join(HERE, "plots")

BASELINE_COLOR = "#d1495b"  # default full-set exchange
NG_COLOR = "#2e86ab"        # negentropy
RIBLT_COLOR = "#7d5ba6"     # RIBLT — modelled only, always drawn dashed
ACCENT = "#3c8c5a"          # reduction / savings
GRID = "#e6e6e6"
AXIS = "#444444"
TEXT = "#222222"

# --- RIBLT analytic cost model -------------------------------------------------
# There is NO RIBLT implementation here. Every RIBLT curve on this page is computed
# from the cost model in Yang/Gilad/Alizadeh, "Practical Rateless Set Reconciliation"
# (SIGCOMM'24) -- see .plans/doc-riblt-algorithm-walkthrough.md. The parameters below
# are deliberately GENEROUS to RIBLT, matching this page's house rule of steel-manning
# the alternative: the asymptotic 1.35 symbol overhead (the true constant is worse at
# small d), the unframed 45B cell, and zero session/handshake overhead. The negentropy
# curves it is plotted against are real engine output *including* framing. So the
# contrast tilts toward RIBLT, and our conclusions from it are conservative.
RIBLT_OVERHEAD = 1.35     # coded symbols needed per differing item
RIBLT_CELL_BYTES = 45     # 36B CID symbol + 8B checksum + ~1B varint count, unframed
RIBLT_BATCH = 32          # coded symbols per pull batch (proposed SymbolBatchSize cap)


def riblt_cells(d):
    """Coded symbols the decoder must pull to peel a difference of size d."""
    return math.ceil(RIBLT_OVERHEAD * max(d, 1))


def riblt_bytes(d):
    """Control bytes: the coded-symbol stream is the entire payload (the decoder
    replies only STOP), and it is independent of the set size n."""
    return riblt_cells(d) * RIBLT_CELL_BYTES


def riblt_rounds(d):
    """One pull batch = one round-trip; a small diff decodes on the first reply."""
    return max(1, math.ceil(riblt_cells(d) / RIBLT_BATCH))

W, H = 880, 500
# PAD_T leaves headroom for a (possibly two-line, wrapped) subtitle plus a gap so
# top-of-plot value labels don't collide with the subtitle text.
PAD_L, PAD_R, PAD_T, PAD_B = 78, 250, 86, 64


def load():
    with open(DATA, newline="") as f:
        return list(csv.DictReader(f))


def esc(s):
    return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def wrap(text, max_chars):
    """Greedy word-wrap into lines of at most ~max_chars characters, so long chart
    subtitles render across several lines instead of running off the right edge."""
    words, lines, cur = text.split(), [], ""
    for w in words:
        if cur and len(cur) + 1 + len(w) > max_chars:
            lines.append(cur)
            cur = w
        else:
            cur = f"{cur} {w}" if cur else w
    if cur:
        lines.append(cur)
    return lines


def subtitle_svg(subtitle, x, y0=44, dy=15, max_chars=108):
    """SVG <text> elements for a wrapped subtitle."""
    return [f'<text x="{x}" y="{y0 + i * dy}" font-size="12" fill="#666">{esc(line)}</text>'
            for i, line in enumerate(wrap(subtitle, max_chars))]


def fmt_bytes(v):
    if v >= 1_000_000:
        return f"{v/1_000_000:.1f}MB"
    # One decimal below 10KB so nearby values (e.g. 1.5KB vs 2.2KB) don't both
    # round to the same whole-KB label; whole KB above that to avoid noise.
    if v >= 10_000:
        return f"{v/1000:.0f}KB"
    if v >= 1000:
        return f"{v/1000:.1f}KB"
    return f"{int(v)}B"


def fmt_int(v):
    v = int(round(v))
    if v >= 1000:
        return f"{v//1000}k" if v % 1000 == 0 else f"{v/1000:.1f}k"
    return str(v)


class Axis:
    """Maps a data range to a pixel range, linearly or on a log10 scale."""

    def __init__(self, lo, hi, p0, p1, log, int_ticks=False):
        self.log = log
        self.int_ticks = int_ticks
        if log:
            self.lo, self.hi = math.log10(lo), math.log10(hi)
        else:
            self.lo, self.hi = lo, hi
        if self.hi == self.lo:
            self.hi = self.lo + 1
        self.p0, self.p1 = p0, p1

    def px(self, v):
        t = (math.log10(v) - self.lo) if self.log else (v - self.lo)
        return self.p0 + (self.p1 - self.p0) * t / (self.hi - self.lo)

    def ticks(self):
        if self.log:
            out = []
            e0, e1 = int(math.floor(self.lo)), int(math.ceil(self.hi))
            for e in range(e0, e1 + 1):
                val = 10 ** e
                if 10 ** self.lo - 1e-9 <= val <= 10 ** self.hi + 1e-9:
                    out.append(val)
            return out
        if self.int_ticks:
            return list(range(int(math.ceil(self.lo)), int(math.floor(self.hi)) + 1))
        # linear: 5 evenly spaced ticks
        return [self.lo + (self.hi - self.lo) * i / 5 for i in range(6)]


def line_chart(filename, title, subtitle, xlabel, ylabel, series,
               xlog, ylog, xfmt, yfmt, y_int=False):
    xs = [x for s in series for x, _ in s["points"]]
    ys = [y for s in series for _, y in s["points"]]
    xa = Axis(min(xs), max(xs), PAD_L, W - PAD_R, xlog)
    lo_y = min(ys)
    if ylog:
        lo_y = max(lo_y, 1)
    ya = Axis(lo_y, max(ys), H - PAD_B, PAD_T, ylog, int_ticks=y_int)

    svg = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" '
        f'viewBox="0 0 {W} {H}" font-family="-apple-system,Segoe UI,Roboto,sans-serif">',
        f'<rect width="{W}" height="{H}" fill="white"/>',
        f'<text x="{PAD_L}" y="26" font-size="17" font-weight="700" fill="{TEXT}">{esc(title)}</text>',
    ]
    svg += subtitle_svg(subtitle, PAD_L)

    # gridlines + tick labels
    for tv in ya.ticks():
        py = ya.px(tv)
        svg.append(f'<line x1="{PAD_L}" y1="{py:.1f}" x2="{W-PAD_R}" y2="{py:.1f}" stroke="{GRID}"/>')
        svg.append(f'<text x="{PAD_L-8}" y="{py+4:.1f}" font-size="11" fill="{AXIS}" text-anchor="end">{yfmt(tv)}</text>')
    for tv in xa.ticks():
        px = xa.px(tv)
        svg.append(f'<line x1="{px:.1f}" y1="{PAD_T}" x2="{px:.1f}" y2="{H-PAD_B}" stroke="{GRID}"/>')
        svg.append(f'<text x="{px:.1f}" y="{H-PAD_B+18:.1f}" font-size="11" fill="{AXIS}" text-anchor="middle">{xfmt(tv)}</text>')

    # axes
    svg.append(f'<line x1="{PAD_L}" y1="{PAD_T}" x2="{PAD_L}" y2="{H-PAD_B}" stroke="{AXIS}"/>')
    svg.append(f'<line x1="{PAD_L}" y1="{H-PAD_B}" x2="{W-PAD_R}" y2="{H-PAD_B}" stroke="{AXIS}"/>')

    # axis labels
    svg.append(f'<text x="{(PAD_L+W-PAD_R)/2:.0f}" y="{H-18}" font-size="12" fill="{TEXT}" text-anchor="middle">{esc(xlabel)}</text>')
    cy = (PAD_T + H - PAD_B) / 2
    svg.append(f'<text x="20" y="{cy:.0f}" font-size="12" fill="{TEXT}" text-anchor="middle" transform="rotate(-90 20 {cy:.0f})">{esc(ylabel)}</text>')

    # series. step=True draws a staircase (hold y, then jump) rather than
    # interpolating diagonally between samples — required for recovery curves,
    # where y only changes at a round boundary and a diagonal would imply items
    # trickling in continuously, which is exactly the thing being tested.
    for s in series:
        raw = s["points"]
        if s.get("step"):
            drawn = [raw[0]]
            for (px_, py_), (x, y) in zip(raw, raw[1:]):
                drawn.append((x, py_))
                drawn.append((x, y))
        else:
            drawn = raw
        pts = " ".join(f"{xa.px(x):.1f},{ya.px(y):.1f}" for x, y in drawn)
        # dasharray lets two series share a hue (same protocol) while staying
        # distinguishable — cycling to a new hue would break "colour = entity".
        dash = f' stroke-dasharray="{s.get("dasharray", "6 4")}"' if s.get("dashed") else ""
        svg.append(f'<polyline points="{pts}" fill="none" stroke="{s["color"]}" stroke-width="2.5"{dash}/>')
        if not s.get("no_markers"):
            for x, y in raw:
                svg.append(f'<circle cx="{xa.px(x):.1f}" cy="{ya.px(y):.1f}" r="3.4" fill="{s["color"]}"/>')

    # legend (right gutter)
    lx, ly = W - PAD_R + 16, PAD_T + 6
    for i, s in enumerate(series):
        yy = ly + i * 22
        ldash = f' stroke-dasharray="{s.get("dasharray", "5 3")}"' if s.get("dashed") else ""
        svg.append(f'<line x1="{lx}" y1="{yy}" x2="{lx+22}" y2="{yy}" stroke="{s["color"]}" '
                   f'stroke-width="3"{ldash}/>')
        svg.append(f'<text x="{lx+28}" y="{yy+4}" font-size="11.5" fill="{TEXT}">{esc(s["label"])}</text>')

    # annotations
    for a in series:
        for note in a.get("notes", []):
            x, y, txt = note
            svg.append(f'<text x="{xa.px(x):.1f}" y="{ya.px(y)-9:.1f}" font-size="11" font-weight="600" '
                       f'fill="{a["color"]}" text-anchor="middle">{esc(txt)}</text>')

    svg.append("</svg>")
    out = os.path.join(PLOTS, filename)
    with open(out, "w") as f:
        f.write("\n".join(svg))
    return filename


def bar_chart(filename, title, subtitle, ylabel, bars, ylog, yfmt):
    """bars: list of {label, value, color}. A simple vertical bar chart."""
    vals = [bvalue for _, bvalue, _ in bars]
    lo = 1 if ylog else 0
    ya = Axis(max(lo, min(vals + [lo])), max(vals), H - PAD_B, PAD_T, ylog)

    n = len(bars)
    plot_w = (W - 220) - PAD_L
    slot = plot_w / n
    bw = slot * 0.55

    svg = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{H}" '
        f'viewBox="0 0 {W} {H}" font-family="-apple-system,Segoe UI,Roboto,sans-serif">',
        f'<rect width="{W}" height="{H}" fill="white"/>',
        f'<text x="{PAD_L}" y="26" font-size="17" font-weight="700" fill="{TEXT}">{esc(title)}</text>',
    ]
    svg += subtitle_svg(subtitle, PAD_L)
    for tv in ya.ticks():
        py = ya.px(tv)
        svg.append(f'<line x1="{PAD_L}" y1="{py:.1f}" x2="{W-220}" y2="{py:.1f}" stroke="{GRID}"/>')
        svg.append(f'<text x="{PAD_L-8}" y="{py+4:.1f}" font-size="11" fill="{AXIS}" text-anchor="end">{yfmt(tv)}</text>')
    svg.append(f'<line x1="{PAD_L}" y1="{PAD_T}" x2="{PAD_L}" y2="{H-PAD_B}" stroke="{AXIS}"/>')
    svg.append(f'<line x1="{PAD_L}" y1="{H-PAD_B}" x2="{W-220}" y2="{H-PAD_B}" stroke="{AXIS}"/>')
    cy = (PAD_T + H - PAD_B) / 2
    svg.append(f'<text x="20" y="{cy:.0f}" font-size="12" fill="{TEXT}" text-anchor="middle" transform="rotate(-90 20 {cy:.0f})">{esc(ylabel)}</text>')

    base_y = ya.px(max(lo, 1) if ylog else 0)
    for i, (label, value, color) in enumerate(bars):
        cx = PAD_L + slot * (i + 0.5)
        top = ya.px(value)
        svg.append(f'<rect x="{cx-bw/2:.1f}" y="{top:.1f}" width="{bw:.1f}" height="{base_y-top:.1f}" fill="{color}"/>')
        svg.append(f'<text x="{cx:.1f}" y="{top-7:.1f}" font-size="12" font-weight="600" fill="{color}" text-anchor="middle">{yfmt(value)}</text>')
        for j, line in enumerate(label.split("\n")):
            svg.append(f'<text x="{cx:.1f}" y="{H-PAD_B+18+j*14:.1f}" font-size="11" fill="{TEXT}" text-anchor="middle">{esc(line)}</text>')

    svg.append("</svg>")
    out = os.path.join(PLOTS, filename)
    with open(out, "w") as f:
        f.write("\n".join(svg))
    return filename


def main():
    os.makedirs(PLOTS, exist_ok=True)
    rows = load()

    def pick(sweep, approach, xkey, ykey):
        pts = [(float(r[xkey]), float(r[ykey])) for r in rows
               if r["sweep"] == sweep and r["approach"] == approach]
        return sorted(pts)

    written = []

    # 1. Headline: control bytes vs n at a fixed 2-item difference (log-log).
    bl = pick("bytes_vs_n", "baseline", "n", "control_bytes")
    ng = pick("bytes_vs_n", "negentropy", "n", "control_bytes")
    written.append(line_chart(
        "01_bytes_vs_n.svg",
        "Control traffic to find a 2-item difference",
        "Symmetric difference fixed at d=2; only the set size n grows. Log-log axes.",
        "set size  n  (items, log scale)",
        "control bytes (log scale)",
        [
            {"label": "default (full-set exchange)", "color": BASELINE_COLOR, "points": bl,
             "notes": [(bl[-1][0], bl[-1][1], fmt_bytes(bl[-1][1]))]},
            {"label": "negentropy", "color": NG_COLOR, "points": ng,
             "notes": [(ng[-1][0], ng[-1][1], fmt_bytes(ng[-1][1]))]},
        ],
        xlog=True, ylog=True, xfmt=fmt_int, yfmt=fmt_bytes))

    # 2. Reduction factor vs n (semilog-x).
    red = []
    for (xn, yb), (_, yg) in zip(bl, ng):
        red.append((xn, yb / yg))
    written.append(line_chart(
        "02_reduction_vs_n.svg",
        "Negentropy control-byte reduction factor",
        "How many times less control traffic than full-set exchange, at d=2.",
        "set size  n  (items, log scale)",
        "reduction  (baseline / negentropy)",
        [
            {"label": "reduction factor", "color": ACCENT, "points": red,
             "notes": [(red[-1][0], red[-1][1], f"{red[-1][1]:.0f}x"),
                       (red[len(red)//2][0], red[len(red)//2][1], f"{red[len(red)//2][1]:.0f}x")]},
        ],
        xlog=True, ylog=False, xfmt=fmt_int, yfmt=lambda v: f"{v:.0f}x"))

    # 3. Control bytes vs difference size d at fixed n=10000 (log-log) — crossover.
    bld = pick("bytes_vs_d", "baseline", "d", "control_bytes")
    ngd = pick("bytes_vs_d", "negentropy", "d", "control_bytes")
    written.append(line_chart(
        "03_bytes_vs_d.svg",
        "Control traffic vs difference size  (set fixed at n=10k)",
        "Negentropy scales with the difference d; full exchange is flat. They cross near d~5-10% of n.",
        "symmetric difference  d  (items, log scale)",
        "control bytes (log scale)",
        [
            {"label": "default (full-set exchange)", "color": BASELINE_COLOR, "points": bld},
            {"label": "negentropy", "color": NG_COLOR, "points": ngd},
        ],
        xlog=True, ylog=True, xfmt=fmt_int, yfmt=fmt_bytes))

    # 4. Round-trips vs n (semilog-x).
    blr = pick("bytes_vs_n", "baseline", "n", "round_trips")
    ngr = pick("bytes_vs_n", "negentropy", "n", "round_trips")
    written.append(line_chart(
        "04_rounds_vs_n.svg",
        "Round-trips vs set size  (the trade-off)",
        "Negentropy spends a few more logarithmic rounds to buy the byte savings above.",
        "set size  n  (items, log scale)",
        "round-trips",
        [
            {"label": "default sync", "color": BASELINE_COLOR, "points": blr, "dashed": True},
            {"label": "negentropy", "color": NG_COLOR, "points": ngr},
        ],
        xlog=True, ylog=False, xfmt=fmt_int, yfmt=lambda v: f"{v:.0f}", y_int=True))

    # 16-19. Three-way contrast: default vs negentropy (RBSR) vs RIBLT.
    # The default and negentropy curves are the same sweep data as charts 1-4; the
    # RIBLT curves are the analytic model at the top of this file. RIBLT is drawn
    # dashed everywhere to keep "modelled, not implemented" legible at a glance.
    rbn = [(xn, riblt_bytes(2)) for xn, _ in bl]
    written.append(line_chart(
        "16_threeway_bytes_vs_n.svg",
        "Three-way: control traffic to find a 2-item difference",
        "Same sweep as chart 1, with the modelled RIBLT cost added. RIBLT's stream is sized "
        "by the difference alone, so the shared set cancels out and the curve is FLAT in n.",
        "set size  n  (items, log scale)",
        "control bytes (log scale)",
        [
            {"label": "default (full-set exchange)", "color": BASELINE_COLOR, "points": bl,
             "notes": [(bl[-1][0], bl[-1][1], fmt_bytes(bl[-1][1]))]},
            {"label": "negentropy / RBSR (real)", "color": NG_COLOR, "points": ng,
             "notes": [(ng[-1][0], ng[-1][1], fmt_bytes(ng[-1][1]))]},
            {"label": "RIBLT (modelled)", "color": RIBLT_COLOR, "points": rbn, "dashed": True,
             "notes": [(rbn[-1][0], rbn[-1][1], fmt_bytes(rbn[-1][1]))]},
        ],
        xlog=True, ylog=True, xfmt=fmt_int, yfmt=fmt_bytes))

    rbd = [(d, riblt_bytes(d)) for d, _ in bld]
    written.append(line_chart(
        "17_threeway_bytes_vs_d.svg",
        "Three-way: control traffic vs difference size  (set fixed at n=10k)",
        "Same sweep as chart 3. RIBLT is linear in d from near zero; all three converge at "
        "cold start (d=n), where nobody wins and the M2 full-set path is the answer.",
        "symmetric difference  d  (items, log scale)",
        "control bytes (log scale)",
        # Annotate interior points only: at d=2 a centred label would hang off the
        # left axis, and at d=n the three curves converge so their labels collide.
        [
            {"label": "default (full-set exchange)", "color": BASELINE_COLOR, "points": bld,
             "notes": [(bld[1][0], bld[1][1], fmt_bytes(bld[1][1]))]},
            {"label": "negentropy / RBSR (real)", "color": NG_COLOR, "points": ngd,
             "notes": [(ngd[3][0], ngd[3][1], fmt_bytes(ngd[3][1]))]},
            {"label": "RIBLT (modelled)", "color": RIBLT_COLOR, "points": rbd, "dashed": True,
             "notes": [(rbd[3][0], rbd[3][1], fmt_bytes(rbd[3][1]))]},
        ],
        xlog=True, ylog=True, xfmt=fmt_int, yfmt=fmt_bytes))

    # 18. The advantage RATIO, and how it decays with d -- this is the chart that
    # answers "does RBSR overtake RIBLT on bytes for long diffs?" (modelled: no).
    adv = [(d, yng / riblt_bytes(d)) for (d, yng) in ngd]
    parity = [(adv[0][0], 1.0), (adv[-1][0], 1.0)]
    written.append(line_chart(
        "18_threeway_advantage_vs_d.svg",
        "How RIBLT's byte advantage over negentropy decays with difference size",
        "negentropy control bytes divided by modelled RIBLT control bytes, at n=10k. Above the "
        "parity line, RIBLT is cheaper. The edge shrinks 77x -> 1.1x as d grows, but never inverts.",
        "symmetric difference  d  (items, log scale)",
        "negentropy bytes / RIBLT bytes (log scale)",
        [
            {"label": "RIBLT advantage (modelled)", "color": RIBLT_COLOR, "points": adv,
             "dashed": True,
             "notes": [(adv[0][0], adv[0][1], f"{adv[0][1]:.0f}x"),
                       (adv[-1][0], adv[-1][1], f"{adv[-1][1]:.1f}x")]},
            {"label": "parity (1x)", "color": AXIS, "points": parity, "dashed": True},
        ],
        xlog=True, ylog=True, xfmt=fmt_int, yfmt=lambda v: f"{v:.0f}x" if v >= 1 else f"{v:.1f}x"))

    # 19. Round-trips: RIBLT buys negentropy's byte savings at the default's latency.
    rbr = [(xn, riblt_rounds(2)) for xn, _ in blr]
    written.append(line_chart(
        "19_threeway_rounds_vs_n.svg",
        "Three-way: round-trips vs set size  (the latency axis)",
        "Same sweep as chart 4. RIBLT needs one pull batch for a small diff, so it sits ON the "
        "default's line at 1 -- it takes negentropy's byte savings without negentropy's rounds.",
        "set size  n  (items, log scale)",
        "round-trips",
        [
            {"label": "negentropy / RBSR (real)", "color": NG_COLOR, "points": ngr,
             "notes": [(ngr[-1][0], ngr[-1][1], f"{ngr[-1][1]:.0f}")]},
            {"label": "default sync", "color": BASELINE_COLOR, "points": blr},
            {"label": "RIBLT (modelled)", "color": RIBLT_COLOR, "points": rbr, "dashed": True,
             "notes": [(rbr[len(rbr)//2][0], rbr[len(rbr)//2][1], "1 (overlaps default)")]},
        ],
        xlog=True, ylog=False, xfmt=fmt_int, yfmt=lambda v: f"{v:.0f}", y_int=True))

    # 20. Recovery curve: items recovered vs control bytes spent. This chart exists
    # to test a claim we had been making in prose -- that negentropy yields partial
    # progress (a staircase) where RIBLT yields nothing until its peel threshold (a
    # cliff). The measurement REFUTES it: negentropy's need/have grow only in
    # resolveLeaf, the IDs are hash-ordered and so uniformly distributed, every range
    # therefore hits IDListThreshold at the same depth, and every leaf resolves in the
    # SAME round. Negentropy is a cliff too. We plot it anyway -- that is the point.
    rec_path = os.path.join(HERE, "data", "measured_recovery.csv")
    if os.path.exists(rec_path):
        with open(rec_path, newline="") as f:
            recrows = list(csv.DictReader(f))

        # d=100 separates the three cliffs cleanly (6.1KB / 152KB / 335KB). d=2 and
        # d=1000 are in the CSV too and behave identically -- zero recovered until the
        # final round, then all of it. At d=1000 negentropy's cliff lands on top of
        # default's (382KB vs 380KB), which is its own finding (see chart 12's
        # crossover) but makes for an unreadable chart.
        D_REC = 100
        ngrec = [(float(r["cum_bytes"]), float(r["items_recovered"])) for r in recrows
                 if r["approach"] == "negentropy" and int(r["d"]) == D_REC]
        ngrec.sort()
        if ngrec:
            n_rec = next(int(r["n"]) for r in recrows if int(r["d"]) == D_REC)
            # Modelled cliffs, drawn at the same (n, d): each recovers nothing until
            # its threshold, then everything at once.
            rb_cliff = riblt_bytes(D_REC)
            bl_cliff = (n_rec + D_REC) * 33  # idUnit=33, per comparison_test.go:43-47
            written.append(line_chart(
                "20_recovery_curve.svg",
                f"What do you keep if you abort?  (n={n_rec//1000}k, d={D_REC})",
                "Items recovered so far vs control bytes spent so far. All three protocols are "
                "CLIFFS -- none yields partial progress. Only the position of the cliff differs.",
                "control bytes spent (both directions)",
                "differing items recovered so far",
                [
                    {"label": "default (full-set exchange)", "color": BASELINE_COLOR,
                     "points": [(0, 0), (bl_cliff, 0), (bl_cliff, D_REC)],
                     "dashed": True, "step": True, "no_markers": True,
                     "notes": [(bl_cliff, D_REC, fmt_bytes(bl_cliff))]},
                    {"label": "negentropy / RBSR (real)", "color": NG_COLOR,
                     "points": ngrec, "step": True,
                     "notes": [(ngrec[-1][0], ngrec[-1][1], fmt_bytes(ngrec[-1][0]))]},
                    {"label": "RIBLT (modelled)", "color": RIBLT_COLOR,
                     "points": [(0, 0), (rb_cliff, 0), (rb_cliff, D_REC)],
                     "dashed": True, "step": True, "no_markers": True,
                     "notes": [(rb_cliff, D_REC, fmt_bytes(rb_cliff))]},
                ],
                xlog=False, ylog=False, xfmt=fmt_bytes, yfmt=fmt_int))

    # 22. Session memory. Our SegmentTree is O(n) and is paid whether the diff is 2
    # items or 2000; a RIBLT decoder holds only the residual, which is O(d) and flat
    # in n. This one goes against us on the headline number and belongs on the page
    # for exactly that reason. The counterweight (RIBLT's encoder needs a maintained
    # sketch, or it pays the same O(n) enumeration) is the third series.
    RIBLT_CELL_MEM = 52   # 36B symbol + 8B checksum + 8B count, in memory (not framed)
    SKETCH_CELLS = 1024   # a maintained sketch sized for diffs up to ~750 items
    mem_path = os.path.join(HERE, "data", "measured_memory.csv")
    if os.path.exists(mem_path):
        with open(mem_path, newline="") as f:
            memrows = list(csv.DictReader(f))
        ngmem = sorted((float(r["n"]), float(r["heap_bytes"])) for r in memrows
                       if r["approach"] == "negentropy")
        if ngmem:
            ns = [x for x, _ in ngmem]
            rb_dec = [(x, riblt_cells(2) * RIBLT_CELL_MEM) for x in ns]
            rb_sk = [(x, SKETCH_CELLS * RIBLT_CELL_MEM) for x in ns]
            written.append(line_chart(
                "22_session_memory.svg",
                "What each side must HOLD to run one session  (d=2)",
                "Negentropy seals its set into a SegmentTree — O(n), paid regardless of how small "
                "the difference is. A RIBLT decoder holds only the residual — O(d), flat in n.",
                "set size  n  (items, log scale)",
                "peak session memory (log scale)",
                [
                    {"label": "negentropy SegmentTree (real)", "color": NG_COLOR, "points": ngmem,
                     "notes": [(ngmem[-1][0], ngmem[-1][1], fmt_bytes(ngmem[-1][1]))]},
                    {"label": f"RIBLT maintained sketch ({SKETCH_CELLS} cells)", "color": RIBLT_COLOR,
                     "points": rb_sk, "dashed": True, "dasharray": "1 4", "no_markers": True,
                     "notes": [(rb_sk[-1][0], rb_sk[-1][1], fmt_bytes(rb_sk[-1][1]))]},
                    {"label": "RIBLT decoder residual (modelled)", "color": RIBLT_COLOR,
                     "points": rb_dec, "dashed": True, "no_markers": True,
                     "notes": [(rb_dec[-1][0], rb_dec[-1][1], fmt_bytes(rb_dec[-1][1]))]},
                ],
                xlog=True, ylog=True, xfmt=fmt_int, yfmt=fmt_bytes))

    # 7/8. M2 collection-scope collapse: default doc-sync vs M1 per-document vs M2
    # per-collection, all converging the same 10-doc set on real nodes.
    m2_path = os.path.join(HERE, "data", "measured_m2.csv")
    if os.path.exists(m2_path):
        with open(m2_path, newline="") as f:
            m2rows = list(csv.DictReader(f))

        def m2(approach, key):
            for r in m2rows:
                if r["scenario"] == "coldstart_docs10" and r["approach"] == approach:
                    return float(r[key])
            return 0.0

        written.append(bar_chart(
            "07_m2_round_trips.svg",
            "Round-trips to converge 10 docs (real nodes)",
            "One collection reconciliation session converges the whole set in round-trips "
            "comparable to a single broadcast.",
            "control messages (round-trip proxy)",
            [
                ("default\ndoc-sync", m2("default_sync", "ctrl_msgs"), BASELINE_COLOR),
                ("reconcile\n(1 collection session)", m2("reconcile_m2_collection", "ctrl_msgs"), NG_COLOR),
            ],
            ylog=False, yfmt=lambda v: f"{v:.0f}"))

        written.append(bar_chart(
            "08_m2_control_bytes.svg",
            "Control bytes to converge 10 docs (real nodes)",
            "Collection-scope reconciliation lands near a single broadcast; same payload. Log scale.",
            "control bytes (log scale)",
            [
                ("default\ndoc-sync", m2("default_sync", "ctrl_bytes"), BASELINE_COLOR),
                ("reconcile\n(collection)", m2("reconcile_m2_collection", "ctrl_bytes"), NG_COLOR),
            ],
            ylog=True, yfmt=fmt_bytes))

    # 9. M5 tiny-diff: the asymptotic bandwidth win on real nodes. One diverged
    # doc in a growing collection — default control scales with the collection
    # size (it must list every docID), reconciliation tracks the single-block diff.
    m5_path = os.path.join(HERE, "data", "measured_m5.csv")
    if os.path.exists(m5_path):
        with open(m5_path, newline="") as f:
            m5rows = list(csv.DictReader(f))

        def m5series(approach):
            pts = [(float(r["docs"]), float(r["ctrl_bytes"])) for r in m5rows
                   if r["approach"] == approach]
            return sorted(pts)

        dflt = m5series("default_sync")
        recon = m5series("reconcile_m2_collection")
        written.append(line_chart(
            "09_tinydiff_bytes_vs_docs.svg",
            "Control bytes to sync ONE changed doc vs collection size (real nodes)",
            "Default must enumerate every docID (control grows with the collection); "
            "reconciliation tracks the single-block diff and stays ~flat.",
            "collection size  (documents)",
            "control bytes",
            [
                {"label": "default doc-sync", "color": BASELINE_COLOR, "points": dflt,
                 "notes": [(d[0], d[1], fmt_bytes(d[1])) for d in dflt]},
                {"label": "reconcile (M2)", "color": NG_COLOR, "points": recon,
                 "notes": [(d[0], d[1], fmt_bytes(d[1])) for d in recon]},
            ],
            xlog=False, ylog=False, xfmt=lambda v: f"{v:.0f}", yfmt=fmt_bytes))

    # 10. M5 index-write cost: the always-on maintenance-hook overhead, measured
    # locally (no peer) with the flag off vs on.
    iw_path = os.path.join(HERE, "data", "measured_indexwrite.csv")
    if os.path.exists(iw_path):
        with open(iw_path, newline="") as f:
            iwrows = {r["flag"]: r for r in csv.DictReader(f)}
        off_ms = float(iwrows["off"]["ns_op"]) / 1e6
        on_ms = float(iwrows["on"]["ns_op"]) / 1e6
        pct = (on_ms / off_ms - 1) * 100 if off_ms else 0
        written.append(bar_chart(
            "10_indexwrite_cost.svg",
            "Local write cost with reconciliation off vs on (real node)",
            f"Seeding 50 docs x 5 updates; the extra per-commit ordered-index write adds ~{pct:.0f}%.",
            "write time per op (ms, lower is better)",
            [
                ("reconciliation off", off_ms, BASELINE_COLOR),
                ("reconciliation on", on_ms, NG_COLOR),
            ],
            ylog=False, yfmt=lambda v: f"{v:.0f}ms"))

    # 11. Cross-container validation, real Docker containers on one host bridge: the
    # tiny-diff win as the NETWORK grows. N benchnode containers in a star (node0 is
    # the diverging source), converging one changed doc in a 50-doc collection. Total
    # network control bytes (summed over all nodes): reconciliation scales ~linearly
    # with the star's edges while default broadcast grows super-linearly (every node
    # re-lists all docIDs), so the reduction factor COMPOUNDS with node count. Log-y.
    # (tests/bench/crossdevice/docker/)
    xd_path = os.path.join(HERE, "data", "measured_crossdevice.csv")
    if os.path.exists(xd_path):
        with open(xd_path, newline="") as f:
            xdrows = list(csv.DictReader(f))

        def xdseries(approach):
            pts = [(float(r["nodes"]), float(r["net_ctrl_bytes"])) for r in xdrows
                   if r["approach"] == approach]
            return sorted(pts)

        dflt = xdseries("default_sync")
        recon = xdseries("reconcile")
        # reduction annotation at the largest node count
        red = dflt[-1][1] / recon[-1][1] if recon and dflt else 0
        written.append(line_chart(
            "11_crossdevice_validation.svg",
            "Cross-container validation — Docker containers on one host bridge",
            "N benchnode containers (star; node0 diverges one doc in a 50-doc collection). "
            "Total network control bytes to converge, vs node count. Log-y.",
            "nodes  (containers)",
            "network control bytes (all nodes, log scale)",
            [
                {"label": "default doc-sync", "color": BASELINE_COLOR, "points": dflt,
                 "notes": [(d[0], d[1], fmt_bytes(d[1])) for d in dflt]},
                {"label": "reconcile (ranges)", "color": NG_COLOR, "points": recon,
                 "notes": [(recon[-1][0], recon[-1][1], f"{fmt_bytes(recon[-1][1])}  ({red:.0f}x fewer)")]
                          if recon else []},
            ],
            xlog=False, ylog=True, xfmt=lambda v: f"{v:.0f}", yfmt=fmt_bytes))

    # 21. Multi-peer star. The parked plan predicted RIBLT's broadcastability would
    # make total network bytes "diverge sharply" from RBSR's per-edge sessions as the
    # star grows. Modelled, it does NOT: on a star of point-to-point TCP links a
    # coded-symbol stream still has to traverse each link, so RIBLT is linear in edges
    # exactly as negentropy is (whose measured bytes are exactly 9x at 10 nodes vs 1x
    # at 2 -- one session per edge). The lines come out parallel. RIBLT's win here is
    # its per-session win restated, not a new compounding effect -- and the real
    # broadcast property (hub originates once, holds no per-peer state) is invisible to
    # this metric. Charting it is how we retire the claim rather than repeat it.
    if os.path.exists(xd_path):
        XD_DIFF = 1  # tiny-diff scenario: exactly one doc diverged => one differing head
        edges = [(nodes, nodes - 1) for nodes, _ in recon]  # star: N-1 edges
        rb_star = [(float(n), e * riblt_bytes(XD_DIFF)) for n, e in edges]
        ratio_flat = recon[-1][1] / rb_star[-1][1] if rb_star else 0
        written.append(line_chart(
            "21_star_multipeer.svg",
            "Multi-peer star: does broadcastability collapse the network cost?",
            "Total control bytes across every link, 2->10 nodes, one diverged doc. Modelled RIBLT "
            "is linear in edges just as negentropy is -- the lines are PARALLEL, not diverging.",
            "nodes in the star  (hub + N-1 peers)",
            "total network control bytes (log scale)",
            [
                {"label": "default doc-sync (real)", "color": BASELINE_COLOR, "points": dflt,
                 "notes": [(dflt[-1][0], dflt[-1][1], fmt_bytes(dflt[-1][1]))]},
                {"label": "negentropy / RBSR (real)", "color": NG_COLOR, "points": recon,
                 "notes": [(recon[-1][0], recon[-1][1], fmt_bytes(recon[-1][1]))]},
                {"label": "RIBLT unicast (modelled)", "color": RIBLT_COLOR, "points": rb_star,
                 "dashed": True,
                 "notes": [(rb_star[-1][0], rb_star[-1][1], fmt_bytes(rb_star[-1][1]))]},
            ],
            xlog=False, ylog=True, xfmt=lambda v: f"{v:.0f}", yfmt=fmt_bytes))

    # 12. The other axis (real nodes): control bytes vs DIFFERENCE size at a fixed
    # collection (500 docs). Reconciliation is O(diff · log n) — it rises with the
    # number of changed docs — while default broadcast is O(n), flat in the diff
    # (it lists every docID regardless). Reconciliation wins while the diff is small
    # and crosses ABOVE default once the diff is a large fraction of the collection.
    ds_path = os.path.join(HERE, "data", "measured_diffsweep.csv")
    if os.path.exists(ds_path):
        with open(ds_path, newline="") as f:
            dsrows = list(csv.DictReader(f))

        def dsseries(approach):
            pts = [(float(r["diff"]), float(r["ctrl_bytes"])) for r in dsrows
                   if r["approach"] == approach]
            return sorted(pts)

        dsr = dsseries("reconcile_m2_collection")
        dsd = dsseries("default_sync")
        written.append(line_chart(
            "12_diffsweep_bytes_vs_diff.svg",
            "Control bytes vs difference size  (collection fixed at 500 docs, real nodes)",
            "At fixed n, O(diff·log n) is linear in diff (log n constant); default is O(n), flat. "
            "Reconciliation crosses ABOVE default at ~diff 395 (~79% of the collection).",
            "changed documents  (difference size, log scale)",
            "control bytes",
            [
                {"label": "default doc-sync (O(n))", "color": BASELINE_COLOR, "points": dsd, "dashed": True,
                 "notes": [(dsd[-1][0], dsd[-1][1], fmt_bytes(dsd[-1][1]))] if dsd else []},
                {"label": "reconcile (O(diff·log n))", "color": NG_COLOR, "points": dsr,
                 "notes": [(dsr[0][0], dsr[0][1], fmt_bytes(dsr[0][1])),
                           (dsr[-1][0], dsr[-1][1], fmt_bytes(dsr[-1][1]))] if dsr else []},
            ],
            xlog=True, ylog=False, xfmt=lambda v: f"{v:.0f}", yfmt=fmt_bytes))

    # 13/14. Depth-invariance (real nodes): a two-sided fork over 10 docs, with the
    # divergent branches 3 vs 50 commits deep. Both sync and reconciliation discover
    # divergence head-first, so the control cost is unchanged by depth (chart 13)
    # while the payload — blocks fetched + merged — scales with it (chart 14). This is
    # the long-differing-branch result: reconciliation pays nothing extra to discover
    # a deep divergence; depth is a pure payload/merge cost.
    di_path = os.path.join(HERE, "data", "measured_depthinvariance.csv")
    if os.path.exists(di_path):
        with open(di_path, newline="") as f:
            dirows = list(csv.DictReader(f))

        def di(scenario, approach, depth, key):
            for r in dirows:
                if (r["scenario"] == scenario and r["approach"] == approach
                        and int(r["depth"]) == depth):
                    return float(r[key])
            return 0.0

        written.append(bar_chart(
            "13_depth_invariance_control.svg",
            "Control cost is invariant to branch depth (10-doc fork, real nodes)",
            "Branches 16x deeper (k=3 -> k=50) leave control bytes unchanged; only the "
            "payload scales (chart 14). Log scale.",
            "control bytes (log scale)",
            [
                ("default sync\nk=3", di("manyhead_docs10", "default_sync", 3, "ctrl_bytes"), BASELINE_COLOR),
                ("default sync\nk=50", di("manyhead_docs10", "default_sync", 50, "ctrl_bytes"), BASELINE_COLOR),
                ("reconcile\nk=3", di("manyhead_docs10", "reconcile", 3, "ctrl_bytes"), NG_COLOR),
                ("reconcile\nk=50", di("manyhead_docs10", "reconcile", 50, "ctrl_bytes"), NG_COLOR),
            ],
            ylog=True, yfmt=fmt_bytes))

        recon_blocks = sorted(
            (int(r["depth"]), float(r["blocks"])) for r in dirows
            if r["scenario"] == "manyhead_docs10" and r["approach"] == "reconcile")
        written.append(line_chart(
            "14_depth_payload.svg",
            "Payload scales with branch depth (same 10-doc fork, real nodes)",
            "The blocks reconciliation fetches + merges grow with depth — the cost it "
            "does NOT avoid (contrast the flat control bytes in chart 13).",
            "branch depth  (commits per branch)",
            "blocks transferred",
            [
                {"label": "reconcile (blocks fetched)", "color": NG_COLOR, "points": recon_blocks,
                 "notes": [(d, v, fmt_int(v)) for d, v in recon_blocks]},
            ],
            xlog=False, ylog=False, xfmt=lambda v: f"{v:.0f}", yfmt=fmt_int))

    # 15. The measured mirror of the modelled chart 3: the difference is brand-NEW
    # documents (not updates to existing ones), so the default's docID list grows with the
    # diff too. Both lines rise — default ~O(base+new), reconcile ~O(new·log n) — unlike
    # chart 12's update-churn case where the default stays flat. This is the apples-to-apples
    # measured version of the model's difference-size sweep.
    nd_path = os.path.join(HERE, "data", "measured_newdocs.csv")
    if os.path.exists(nd_path):
        with open(nd_path, newline="") as f:
            ndrows = list(csv.DictReader(f))

        def ndseries(approach):
            return sorted((float(r["new"]), float(r["ctrl_bytes"])) for r in ndrows
                          if r["approach"] == approach)

        ndd = ndseries("default_sync")
        ndr = ndseries("reconcile")
        written.append(line_chart(
            "15_newdocs_bytes_vs_added.svg",
            "Control bytes vs difference size — brand-NEW docs (500 base, real nodes)",
            "Measured mirror of chart 3: the diff is new documents, so the default's docID "
            "list grows too. Both rise — default O(base+new), reconcile O(new·log n).",
            "new documents added  (difference size, log scale)",
            "control bytes",
            [
                {"label": "default doc-sync (O(base+new))", "color": BASELINE_COLOR, "points": ndd,
                 "dashed": True,
                 "notes": [(ndd[0][0], ndd[0][1], fmt_bytes(ndd[0][1])),
                           (ndd[-1][0], ndd[-1][1], fmt_bytes(ndd[-1][1]))] if ndd else []},
                {"label": "reconcile (O(new·log n))", "color": NG_COLOR, "points": ndr,
                 "notes": [(ndr[0][0], ndr[0][1], fmt_bytes(ndr[0][1])),
                           (ndr[-1][0], ndr[-1][1], fmt_bytes(ndr[-1][1]))] if ndr else []},
            ],
            xlog=True, ylog=False, xfmt=lambda v: f"{v:.0f}", yfmt=fmt_bytes))

    # index.html — grouped, each group with a blurb and each chart with a 2-line caption.
    groups = [
        ("A · Modelled sweeps — and a modelled RIBLT contrast",
         "Synthetic sweep of the real Phase-2 negentropy engine against an idealized "
         "full-identifier baseline — the asymptotic shape at sizes too large to run "
         "end-to-end. Directional, not wall-clock; the baseline is deliberately generous, "
         "so these <em>understate</em> the real win."
         "<br><br>"
         "<b>Charts 16–19 add a third protocol, RIBLT, and it is a cost model — no RIBLT "
         "code exists in this repo and nothing in those four charts was run.</b> The curves "
         "come from <a href=\"https://dl.acm.org/doi/10.1145/3651890.3672219\">Yang et al., "
         "SIGCOMM'24</a> and are drawn <b>dashed</b> throughout as a reminder. The model is "
         "deliberately <b>generous to RIBLT</b> (asymptotic 1.35 symbol overhead, unframed "
         "45-byte cell, zero handshake) and is plotted against negentropy numbers that "
         "<em>do</em> include framing — so it flatters the alternative, and any conclusion "
         "favourable to us is conservative. Treat it as a hypothesis to test against a real "
         "implementation, not as a result.",
         [
             ("01_bytes_vs_n.svg",
              "<b>x</b> = set size n (diff fixed at 2); <b>y</b> = control bytes, log-log. "
              "Default climbs with the set, negentropy with its logarithm — 188× fewer at n=100k."),
             ("02_reduction_vs_n.svg",
              "<b>x</b> = set size n; <b>y</b> = default ÷ negentropy. Chart 1 as a ratio: "
              "the saving compounds with set size — the larger the shared set, the bigger the win."),
             ("03_bytes_vs_d.svg",
              "<b>x</b> = difference size d = <em>added</em> items (base ~10k); <b>y</b> = control bytes, log-log. "
              "Default is ~flat until d nears n then rises (added items enlarge the set); negentropy rises "
              "throughout, crossing ~10%. Validated by the measured chart 15 (same added-items setup)."),
             ("04_rounds_vs_n.svg",
              "<b>x</b> = set size n; <b>y</b> = round-trips. Negentropy spends 2–4 logarithmic "
              "rounds where default takes 1 — the latency price paid for the byte savings."),
             ("16_threeway_bytes_vs_n.svg",
              "<b>Chart 1 + modelled RIBLT.</b> <b>x</b> = set size n (diff fixed at 2); <b>y</b> = "
              "control bytes, log-log. The shared set cancels algebraically in RIBLT's subtraction "
              "step, so its cost is <b>flat in n</b> (135B at n=100 and at n=100k) where negentropy "
              "still pays a log-n narrowing toll (17.5KB). Tiny diff inside a huge shared set is "
              "RIBLT's home turf, by ~130×."),
             ("17_threeway_bytes_vs_d.svg",
              "<b>Chart 3 + modelled RIBLT.</b> <b>x</b> = difference size d (n fixed at 10k); "
              "<b>y</b> = control bytes, log-log. RIBLT is linear in d from near zero. At <b>cold "
              "start</b> (d=n) all three land within ~10% of each other — and at the framed 50B cell "
              "RIBLT would sit <em>above</em> both. Nobody wins the cold start; that is what the M2 "
              "full-set path is for."),
             ("18_threeway_advantage_vs_d.svg",
              "<b>x</b> = difference size d; <b>y</b> = negentropy bytes ÷ RIBLT bytes, log-log. The "
              "chart that tests the intuition \"RBSR must win the long diffs\": <b>modelled, it "
              "doesn't — not on bytes.</b> RIBLT's edge decays from 77× to 1.1× but never crosses "
              "parity. RBSR's remaining case at large d rests on axes this chart cannot show — "
              "<b>determinism</b> (a fixed round bound vs a probabilistic peel with a tail), "
              "<b>range-scoped sessions</b> (any <code>[lo,hi)</code> window; RIBLT sketches whole "
              "sets only), and <b>graceful cold-start degradation</b> toward the flat ID list. "
              "It does <em>not</em> include partial progress — chart 20 tested that and refuted it."),
             ("19_threeway_rounds_vs_n.svg",
              "<b>Chart 4 + modelled RIBLT.</b> <b>x</b> = set size n; <b>y</b> = round-trips. RIBLT "
              "sits <em>on</em> the default's line at 1 — a small diff decodes from the first pull "
              "batch. It takes negentropy's byte savings without paying negentropy's 2–4 rounds, "
              "which is the real prize on high-latency links. Chart 4's trade-off is the one thing "
              "RIBLT does not have to make."),
             ("20_recovery_curve.svg",
              "<b>x</b> = control bytes spent so far; <b>y</b> = differing items recovered so far. "
              "<b>A claim of ours that this chart refuted.</b> We expected negentropy to yield "
              "partial progress (a staircase) where RIBLT yields nothing until its peel threshold "
              "(a cliff) — so that an aborted RBSR session would keep something. <b>It doesn't.</b> "
              "Measured, negentropy recovers <em>zero</em> items through rounds 1–2 and then "
              "<em>all</em> of them in round 3, at every d we tested (2, 100, 1000). The cause is "
              "structural: <code>need</code>/<code>have</code> grow only in <code>resolveLeaf</code>, "
              "IDs are hash-ordered and so uniformly distributed, every range therefore reaches the "
              "64-item <code>IDListThreshold</code> at the same depth, and every leaf resolves in the "
              "same round. <b>All three protocols are cliffs; only the position differs</b> — and "
              "RIBLT's is both earliest and cheapest (at d=2: 135B vs 10.4KB vs 330KB). The "
              "partial-progress argument for RBSR is dead, and chart 18's caption no longer makes it."),
             ("21_star_multipeer.svg",
              "<b>x</b> = nodes in the star; <b>y</b> = total control bytes across every link, log-y. "
              "<b>A claim from our own comparison plan, retired.</b> That plan predicted RIBLT's "
              "broadcastability would make total network bytes <em>diverge sharply</em> from RBSR's "
              "per-edge sessions as the star grows. Modelled, it doesn't: on a star of point-to-point "
              "TCP links a coded-symbol stream still has to traverse each link, so RIBLT is linear in "
              "edges exactly as negentropy is (whose measured bytes are precisely 9× at 10 nodes vs 1× "
              "at 2 — one session per edge). <b>The lines are parallel.</b> RIBLT sits 111× below, but "
              "that is its per-session win from chart 16 restated at network scale, not a new "
              "compounding effect. The real broadcast property — the hub encodes <em>once</em>, holds "
              "<em>no</em> per-peer session state, and on a true relay medium originates the bytes only "
              "once — is genuine but invisible to this metric, which counts link bytes."),
             ("22_session_memory.svg",
              "<b>x</b> = set size n (d=2); <b>y</b> = peak session memory, log-log. <b>Another one "
              "that goes against us.</b> Our responder seals its set into a <code>SegmentTree</code> "
              "(<code>[]Item</code> + 2n × 40-byte <code>Accumulator</code>) — <b>measured at 208 "
              "B/item, 20.8 MB at n=100k</b> — and pays it whether the difference is 2 items or "
              "2,000. A RIBLT decoder holds only the residual: <b>~156 B</b>, flat in n. That is the "
              "Phase-5 ARM gate in one picture. The counterweight is real and is the dotted line: "
              "RIBLT's <em>encoder</em> pays the same O(n) enumeration unless it maintains a standing "
              "sketch, and that sketch is a per-commit write tax directly comparable to our measured "
              "~4.6% ordered-index cost (chart 10) — and if a session ever needs more than its m "
              "cells, it must re-enumerate the whole set anyway."),
         ]),
        ("B · Collection convergence at broadcast cost (real nodes)",
         "Reconciliation converges a whole small collection in one session, at round-trips "
         "and control bytes comparable to a single default broadcast — same payload.",
         [
             ("07_m2_round_trips.svg",
              "Bars = round-trips to converge 10 docs. One collection session (4) collapses "
              "M1's 42 back toward default's 3."),
             ("08_m2_control_bytes.svg",
              "Bars = control bytes, log-y. Collection-scope reconciliation (2.2KB) lands near "
              "broadcast (1.5KB), erasing M1's 44× penalty — same payload throughout."),
         ]),
        ("C · The payoff — both axes of O(diff·log n) vs O(n) (real nodes)",
         "The core value, measured, across both variables of the complexity: grow the "
         "collection (chart 9) or grow the difference (charts 15 &amp; 12). Note what "
         "counts as a \"difference\": <b>brand-new docs</b> enlarge the docID set, so "
         "default grows too (chart 15, the measured mirror of chart 3); <b>updates to "
         "existing docs</b> keep it fixed, so default stays flat (chart 12). Y is "
         "coordination cost; payload is identical either way.",
         [
             ("09_tinydiff_bytes_vs_docs.svg",
              "<b>x</b> = collection size 50→1000 (one doc changed); <b>y</b> = control bytes. "
              "Default is O(n) (2.1→42KB); reconciliation ~logarithmic (2.7→6.4KB) — 6.5× fewer at 1000 docs."),
             ("15_newdocs_bytes_vs_added.svg",
              "<b>x</b> = <em>brand-new</em> docs added 1→500 (500 base); <b>y</b> = control bytes. "
              "Difference = new docIDs, so BOTH grow — default O(base+new), reconcile O(new·log n). "
              "The measured analogue of the modelled chart 3."),
             ("12_diffsweep_bytes_vs_diff.svg",
              "<b>x</b> = <em>updated</em> docs 1→500 (collection fixed at 500); <b>y</b> = control bytes. "
              "Difference = new versions of existing docs, so the docID set stays 500 → default flat at 21KB; "
              "reconciliation linear (5.3→23.2KB), crossing only at ~79% changed."),
         ]),
        ("D · Maintenance cost (real node)",
         "What it costs when the flag is on: a small, always-on bookkeeping write on every "
         "local commit. Paid whether or not you ever reconcile.",
         [
             ("10_indexwrite_cost.svg",
              "Bars = local write latency, flag off vs on. The ordered-index write adds ~4.6% "
              "(76.4→80.0ms) — bounded, and only when enabled."),
         ]),
        ("E · Cross-container network (real Docker containers)",
         "Off the single-process bench and onto real Docker containers on one host bridge, "
         "scaling the network 2→10 nodes (star topology, one diverged doc in a 50-doc collection).",
         [
             ("11_crossdevice_validation.svg",
              "<b>x</b> = node count 2→10; <b>y</b> = total network control bytes, log-y. "
              "Default is super-linear (18KB→1.28MB); reconciliation linear (10→90KB) — the "
              "reduction compounds 1.8×→14×. Every run converged with identical document state."),
         ]),
        ("F · Long-branch depth-invariance (real nodes)",
         "The long-differing-branch case — does a deep divergence cost more to <em>discover</em>? "
         "A two-sided fork with branches 3 vs 50 commits deep.",
         [
             ("13_depth_invariance_control.svg",
              "<b>x</b> = branch depth (3 vs 50); <b>y</b> = control bytes, log-y. Flat across a "
              "16× depth increase for both — a deep branch is still one differing head."),
             ("14_depth_payload.svg",
              "<b>x</b> = branch depth; <b>y</b> = blocks fetched. Payload scales with depth "
              "(60→1000) — depth is a transfer/merge cost, not a discovery cost."),
         ]),
    ]

    written_set = set(written)
    sections = []
    for gtitle, gdesc, charts in groups:
        cards = [
            f'<figure><img src="plots/{fn}" alt="{fn}"/><figcaption>{cap}</figcaption></figure>'
            for fn, cap in charts if fn in written_set
        ]
        if cards:
            sections.append(
                f'<section><h2>{esc(gtitle)}</h2><p class="gdesc">{gdesc}</p>\n'
                + "\n".join(cards) + "\n</section>")
    body = "\n".join(sections)

    html = f"""<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<title>Range-based set reconciliation vs default sync — evidence</title>
<style>
 body{{font-family:-apple-system,Segoe UI,Roboto,sans-serif;max-width:900px;margin:40px auto;padding:0 16px;color:#222;line-height:1.5}}
 h1{{font-size:24px}} h2{{font-size:18px;margin-top:44px;border-bottom:2px solid {ACCENT};padding-bottom:5px}}
 figure{{margin:34px 0;text-align:center}} img{{max-width:100%;border:1px solid #eee;border-radius:8px}}
 figcaption{{font-size:13px;color:#555;margin:14px auto 0;max-width:820px;text-align:left;line-height:1.45}}
 code{{background:#f4f4f4;padding:1px 5px;border-radius:4px}}
 .take{{background:#f6f9f7;border-left:4px solid {ACCENT};padding:12px 16px;border-radius:6px}}
 .key{{background:#f7f8fa;border:1px solid #e6e6e6;border-radius:6px;padding:10px 16px;font-size:14px}}
 .gdesc{{color:#444;font-size:14px}}
</style></head><body>
<h1>Range-based set reconciliation vs default sync</h1>
<p class="take"><b>The claim:</b> to find a small difference inside a large shared set,
default sync must communicate the whole set (<code>O(n)</code>), while reconciliation
narrows in on just the difference (<code>O(diff&middot;log&nbsp;n)</code>). It wins in
that regime, costs more outside it, and is <b>default-off</b>.</p>
<p class="key"><b>How to read every chart.</b> (1) The y-axis is <b>control /
coordination bytes</b> — the cost of <em>discovering</em> what differs, <b>not</b> the
data transferred (payload is identical either way). (2) <b>Group&nbsp;A is modelled</b>
(a directional sweep); <b>Groups&nbsp;B–F are measured on real nodes</b>. Where a model
and a measurement disagree, the measurement wins. (3) Within Group&nbsp;A, <b>the RIBLT
curves (charts 16–19, always dashed) are a paper cost model for a protocol we have not
built</b> — a hypothesis, not evidence, and the only charts here where no code was run.</p>
{body}
</body></html>"""
    with open(os.path.join(HERE, "index.html"), "w") as f:
        f.write(html)

    print("wrote:", ", ".join(written), "and index.html")


if __name__ == "__main__":
    main()
