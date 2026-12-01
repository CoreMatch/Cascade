#!/usr/bin/env python3
"""Generate the Cascade brand assets from the canonical construction geometry.

Run: python3 brand/scripts/generate.py
Outputs: brand/master, brand/svg, brand/png, brand/favicon, brand/print,
         brand/cascade-manifest.json

The geometry below is the single source of truth. The masters are 1000 U
(20 U grid, 800 U live area); lockups are cropped to ink and rounded up to
20 U canvas multiples; rasters are exported at exact pixel sizes.
"""
from __future__ import annotations

import json
import math
import os
import re
import shutil
import subprocess
import tempfile
from pathlib import Path

BRAND = Path(__file__).resolve().parents[1]
PRODUCT = "cascade"
NAME = "Cascade"

PRIMARY = "#1B6FA8"
INK = "#111827"
PAPER = "#FFFFFF"
STROKE = 48

# ---------------------------------------------------------------- geometry
# Symbol (F2): one entrance stem splitting into three backends, 45° shoulders.
SYMBOL = [
    "M 500 180 V 820",
    "M 500 460 L 340 620 V 820",
    "M 500 460 L 660 620 V 820",
]
SYMBOL_BOX = dict(x0=316, y0=156, x1=684, y1=844)  # ink incl. round caps
W_SYM = 368
H_SYM = 688

# Wordmark: custom monoline geometric capitals, stroke 48, cap ink height 288.
# Coordinates are local: cap ink top -264, baseline ink bottom +24.
LETTERS = {
    "C": dict(ink=(-24.0, 228.85),
              d="M 204.85 -204.85 A 120 120 0 1 0 204.85 -35.15"),
    "A": dict(ink=(-104.0, 104.0),
              d="M -80 0 L 0 -240 L 80 0 M -60 -60 H 60"),
    "S": dict(ink=(-4.0, 184.0),
              d="M 160 -240 C 80 -240 20 -210 20 -170 "
                "C 20 -140 50 -120 90 -120 C 130 -120 160 -100 160 -70 "
                "C 160 -30 120 0 20 0"),
    "D": dict(ink=(-24.0, 244.0),
              d="M 0 0 V -240 H 100 A 120 120 0 0 1 100 0 H 0"),
    "E": dict(ink=(-24.0, 204.0),
              d="M 180 -240 H 0 V 0 H 180 M 0 -120 H 160"),
}
WORD = "CASCADE"
LETTER_GAP = 60.0
CAP = 288  # ink height of the wordmark
G = 144     # 0.5 C
GS = 120    # 0.4 C (rounded to grid)


def word_layout():
    pen, placed = 0.0, []
    for ch in WORD:
        lo, hi = LETTERS[ch]["ink"]
        placed.append((ch, pen - lo))
        pen += (hi - lo) + LETTER_GAP
    return placed, pen - LETTER_GAP


W_WORD = word_layout()[1]


def ceil20(v: float) -> int:
    return int(math.ceil(v / 20.0) * 20)


H_W = ceil20(W_SYM + G + W_WORD)
H_H = ceil20(H_SYM)
S_W = ceil20(max(W_SYM, W_WORD))
S_H = ceil20(H_SYM + GS + CAP)


def fmt(v: float) -> str:
    r = round(float(v), 2)
    if abs(r - round(r)) < 1e-9:
        return str(int(round(r)))
    return f"{r:.2f}".replace("-0.00", "0")


def svg_doc(w, h, body: str, label: str = NAME) -> str:
    return (
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{fmt(w)}" height="{fmt(h)}" '
        f'viewBox="0 0 {fmt(w)} {fmt(h)}" role="img" aria-label="{label}">'
        f"<title>{label}</title>{body}</svg>\n"
    )


def stroke_paths(paths, color, width=STROKE, transform=None) -> str:
    d = " ".join(paths)
    t = f' transform="{transform}"' if transform else ""
    return (f'<path d="{d}" fill="none" stroke="{color}" stroke-width="{fmt(width)}" '
            f'stroke-linecap="round" stroke-linejoin="round"{t}/>')


def symbol_group(color, tx=0.0, ty=0.0, width=STROKE) -> str:
    return stroke_paths(SYMBOL, color, width=width, transform=f"translate({fmt(tx)} {fmt(ty)})")


def word_group(color, dx=0.0, dy=0.0, width=STROKE) -> str:
    placed, _ = word_layout()
    parts = []
    for ch, x in placed:
        parts.append(f'<path d="{LETTERS[ch]["d"]}" '
                     f'transform="translate({fmt(x + dx)} {fmt(dy)})"/>')
    return (f'<g fill="none" stroke="{color}" stroke-width="{fmt(width)}" '
            f'stroke-linecap="round" stroke-linejoin="round">'
            + "".join(parts) + "</g>")


def horizontal_svg(sym_color, word_color, width=STROKE) -> str:
    x0 = (H_W - (W_SYM + G + W_WORD)) / 2.0
    y0 = (H_H - H_SYM) / 2.0
    body = symbol_group(sym_color, x0 - SYMBOL_BOX["x0"], y0 - SYMBOL_BOX["y0"], width)
    body += word_group(word_color, x0 + W_SYM + G, y0 + H_SYM - 24.0, width)
    return svg_doc(H_W, H_H, body)


def stacked_svg(sym_color, word_color, width=STROKE) -> str:
    top = (S_H - (H_SYM + GS + CAP)) / 2.0
    sx = (S_W - W_SYM) / 2.0
    body = symbol_group(sym_color, sx - SYMBOL_BOX["x0"], top - SYMBOL_BOX["y0"], width)
    wy = top + H_SYM + GS - (-264.0)
    body += word_group(word_color, (S_W - W_WORD) / 2.0, wy, width)
    return svg_doc(S_W, S_H, body)


def symbol_svg(color, width=STROKE) -> str:
    return svg_doc(1000, 1000, symbol_group(color, width=width))


# ---------------------------------------------------------------- pixel art
# 16/24/32 px: 90° shoulders (sub-pixel 45° would collapse); same 3-prong idea.
PIXELS = {
    16: [(7, 1, 2, 8), (2, 9, 12, 2),
         (2, 9, 2, 6), (7, 9, 2, 6), (12, 9, 2, 6)],
    24: [(11, 2, 2, 10), (4, 12, 16, 2),
         (4, 12, 2, 10), (11, 12, 2, 10), (18, 12, 2, 10)],
    32: [(15, 3, 3, 16), (5, 19, 23, 3),
         (5, 20, 3, 9), (15, 20, 3, 9), (25, 20, 3, 9)],
}


def pixel_svg(n: int, color: str) -> str:
    rects = "".join(
        f'<rect x="{x}" y="{y}" width="{w}" height="{h}" fill="{color}"/>'
        for x, y, w, h in PIXELS[n]
    )
    return svg_doc(n, n, rects)


# ---------------------------------------------------------------- rendering
def _run(cmd):
    subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def render_svg(text: str, w: int, h: int, out: Path, background: str = "none"):
    tmp = Path(tempfile.mkstemp(suffix=".svg")[1])
    try:
        scaled = re.sub(r'width="[^"]+" height="[^"]+"',
                        f'width="{w}" height="{h}"', text, count=1)
        tmp.write_text(scaled)
        out.parent.mkdir(parents=True, exist_ok=True)
        _run(["magick", "-background", background, str(tmp), "-depth", "8",
              "-strip", str(out)])
    finally:
        tmp.unlink(missing_ok=True)


def png_size(w_master: float, h_master: float, width: int) -> tuple[int, int]:
    return width, max(1, round(width * h_master / w_master))


# ---------------------------------------------------------------- vector print
# Minimal SVG-path -> PDF/EPS writer for stroked geometry (no text, no raster).
TOKEN = re.compile(r"[MLHVACZmlhvacz]|-?\d*\.?\d+")


def _arc_beziers(x1, y1, rx, ry, large, sweep, x2, y2):
    """Endpoint-parameterised SVG arc -> list of cubic bezier segments."""
    x1p, y1p = (x1 - x2) / 2.0, (y1 - y2) / 2.0
    lam = (x1p * x1p) / (rx * rx) + (y1p * y1p) / (ry * ry)
    if lam > 1.0:
        s = math.sqrt(lam)
        rx, ry = rx * s, ry * s
    sign = -1.0 if large == sweep else 1.0
    num = rx * rx * ry * ry - rx * rx * y1p * y1p - ry * ry * x1p * x1p
    den = rx * rx * y1p * y1p + ry * ry * x1p * x1p
    coef = sign * math.sqrt(max(0.0, num / den))
    cxp = coef * rx * y1p / ry
    cyp = -coef * ry * x1p / rx
    cx, cy = cxp + (x1 + x2) / 2.0, cyp + (y1 + y2) / 2.0
    ux, uy = (x1p - cxp) / rx, (y1p - cyp) / ry
    vx, vy = (-x1p - cxp) / rx, (-y1p - cyp) / ry
    t1 = math.atan2(uy, ux)
    dt = math.atan2(ux * vy - uy * vx, ux * vx + uy * vy)
    if sweep == 0 and dt > 0:
        dt -= 2 * math.pi
    elif sweep == 1 and dt < 0:
        dt += 2 * math.pi
    segs = max(1, int(math.ceil(abs(dt) / (math.pi / 2))))
    step = dt / segs
    out = []
    for i in range(segs):
        a0 = t1 + i * step
        a1 = a0 + step
        alpha = 4.0 / 3.0 * math.tan(step / 4.0)
        p0 = (cx + rx * math.cos(a0), cy + ry * math.sin(a0))
        p1 = (cx + rx * math.cos(a1), cy + ry * math.sin(a1))
        c1 = (p0[0] - alpha * rx * math.sin(a0), p0[1] + alpha * ry * math.cos(a0))
        c2 = (p1[0] + alpha * rx * math.sin(a1), p1[1] - alpha * ry * math.cos(a1))
        out.append((c1[0], c1[1], c2[0], c2[1], p1[0], p1[1]))
    return out


def path_ops(d: str):
    toks = TOKEN.findall(d)
    i, x, y = 0, 0.0, 0.0
    start = (0.0, 0.0)
    ops = []
    while i < len(toks):
        c = toks[i]
        i += 1
        if c == "M":
            x, y = float(toks[i]), float(toks[i + 1]); i += 2
            ops.append(("m", x, y)); start = (x, y)
        elif c == "L":
            x, y = float(toks[i]), float(toks[i + 1]); i += 2
            ops.append(("l", x, y))
        elif c == "H":
            x = float(toks[i]); i += 1; ops.append(("l", x, y))
        elif c == "V":
            y = float(toks[i]); i += 1; ops.append(("l", x, y))
        elif c == "C":
            vals = [float(v) for v in toks[i:i + 6]]; i += 6
            ops.append(("c", *vals)); x, y = vals[4], vals[5]
        elif c == "A":
            rx, ry = float(toks[i]), float(toks[i + 1])
            large, sweep = int(float(toks[i + 3])), int(float(toks[i + 4]))
            nx, ny = float(toks[i + 5]), float(toks[i + 6]); i += 7
            for seg in _arc_beziers(x, y, rx, ry, large, sweep, nx, ny):
                ops.append(("c", *seg))
            x, y = nx, ny
        elif c == "Z":
            ops.append(("l", *start)); x, y = start
    return ops


def ps_ops(d: str) -> str:
    out = []
    for op in path_ops(d):
        if op[0] == "m":
            out.append(f"{fmt(op[1])} {fmt(op[2])} moveto")
        elif op[0] == "l":
            out.append(f"{fmt(op[1])} {fmt(op[2])} lineto")
        else:
            out.append(" ".join(fmt(v) for v in op[1:]) + " curveto")
    return " ".join(out)


def pdf_ops(d: str) -> str:
    out = []
    for op in path_ops(d):
        if op[0] == "m":
            out.append(f"{fmt(op[1])} {fmt(op[2])} m")
        elif op[0] == "l":
            out.append(f"{fmt(op[1])} {fmt(op[2])} l")
        else:
            out.append(" ".join(fmt(v) for v in op[1:]) + " c")
    return " ".join(out)


CMYK = {"primary": (0.84, 0.34, 0.0, 0.34), "ink": (0.56, 0.39, 0.0, 0.85)}


def _pdf_stream(page_w, page_h, scale, content_lines) -> bytes:
    content = "\n".join(content_lines).encode("latin-1")
    objs = []
    objs.append(b"<< /Type /Catalog /Pages 2 0 R >>")
    objs.append(b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
    objs.append(
        (f"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 {fmt(page_w)} {fmt(page_h)}] "
         f"/Resources << >> /Contents 4 0 R >>").encode("latin-1"))
    objs.append(b"<< /Length " + str(len(content)).encode() + b" >>\nstream\n" + content + b"\nendstream")
    out = bytearray(b"%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
    offsets = []
    for idx, obj in enumerate(objs, start=1):
        offsets.append(len(out))
        out += f"{idx} 0 obj\n".encode() + obj + b"\nendobj\n"
    xref = len(out)
    out += f"xref\n0 {len(objs)+1}\n".encode()
    out += b"0000000000 65535 f \n"
    for off in offsets:
        out += f"{off:010d} 00000 n \n".encode()
    out += (f"trailer\n<< /Size {len(objs)+1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n").encode()
    return bytes(out)


def write_pdf(path: Path, sections, view_w, view_h, page_w):
    scale = page_w / view_w
    page_h = view_h * scale
    lines = [f"{fmt(scale)} 0 0 {fmt(-scale)} 0 {fmt(page_h)} cm", "1 J 1 j"]
    for d, color in sections:
        c, m, y, k = CMYK[color]
        lines.append(f"{fmt(c)} {fmt(m)} {fmt(y)} {fmt(k)} K {STROKE} w")
        lines.append(pdf_ops(d))
        lines.append("S")
    path.write_bytes(_pdf_stream(page_w, page_h, scale, lines))


def write_eps(path: Path, sections, view_w, view_h, page_w):
    scale = page_w / view_w
    page_h = view_h * scale
    lines = ["%!PS-Adobe-3.0 EPSF-3.0",
             f"%%BoundingBox: 0 0 {math.ceil(page_w)} {math.ceil(page_h)}",
             "%%EndComments",
             "1 setlinecap 1 setlinejoin",
             f"0 {fmt(page_h)} translate {fmt(scale)} {fmt(-scale)} scale"]
    for d, color in sections:
        c, m, y, k = CMYK[color]
        lines.append(f"{fmt(c)} {fmt(m)} {fmt(y)} {fmt(k)} setcmykcolor {STROKE} setlinewidth newpath")
        lines.append(ps_ops(d))
        lines.append("stroke")
    lines += ["showpage", "%%EOF"]
    path.write_text("\n".join(lines) + "\n")


# ---------------------------------------------------------------- build
def main():
    for sub in ("master", "svg", "png", "favicon", "print"):
        (BRAND / sub).mkdir(parents=True, exist_ok=True)

    # masters ---------------------------------------------------------
    (BRAND / "master" / f"{PRODUCT}-symbol-master.svg").write_text(symbol_svg(PRIMARY))
    (BRAND / "master" / f"{PRODUCT}-horizontal-master.svg").write_text(horizontal_svg(PRIMARY, INK))
    (BRAND / "master" / f"{PRODUCT}-stacked-master.svg").write_text(stacked_svg(PRIMARY, INK))

    # svg variants ----------------------------------------------------
    variants = {"primary-color": (PRIMARY, INK, 48), "mono-black": (INK, INK, 48),
                "reverse-white": (PAPER, PAPER, 46)}
    for name, (sym, word, wid) in variants.items():
        (BRAND / "svg" / f"{PRODUCT}-symbol-{name}.svg").write_text(symbol_svg(sym, wid))
        (BRAND / "svg" / f"{PRODUCT}-horizontal-{name}.svg").write_text(horizontal_svg(sym, word, wid))
        (BRAND / "svg" / f"{PRODUCT}-stacked-{name}.svg").write_text(stacked_svg(sym, word, wid))

    # png size families ----------------------------------------------
    sym_sizes = [16, 24, 32, 48, 64, 128, 256, 512, 1024]
    hor_sizes = [96, 160, 320, 640, 1280]
    sta_sizes = [64, 96, 192, 384, 768]
    for name, (sym, word, wid) in variants.items():
        for n in sym_sizes:
            out = BRAND / "png" / f"{PRODUCT}-symbol-{name}-{n}.png"
            if n in PIXELS:
                render_svg(pixel_svg(n, sym), n, n, out)
            else:
                render_svg(symbol_svg(sym, wid), n, n, out)
        for n in hor_sizes:
            w, h = png_size(H_W, H_H, n)
            render_svg(horizontal_svg(sym, word, wid), w, h,
                       BRAND / "png" / f"{PRODUCT}-horizontal-{name}-{n}.png")
        for n in sta_sizes:
            w, h = png_size(S_W, S_H, n)
            render_svg(stacked_svg(sym, word, wid), w, h,
                       BRAND / "png" / f"{PRODUCT}-stacked-{name}-{n}.png")

    # favicon / platform icons ---------------------------------------
    ico_parts = []
    for n in (16, 32):
        p = BRAND / "favicon" / f".ico-{n}.png"
        render_svg(pixel_svg(n, PRIMARY), n, n, p)
        ico_parts.append(p)
    p48 = BRAND / "favicon" / ".ico-48.png"
    render_svg(platform_frame_svg(48, PRIMARY), 48, 48, p48)
    ico_parts.append(p48)
    _run(["magick", *[str(p) for p in ico_parts], str(BRAND / "favicon" / "favicon.ico")])
    for p in ico_parts:
        p.unlink(missing_ok=True)

    # apple-touch 180: opaque primary field + reverse symbol
    body = (f'<rect width="180" height="180" fill="{PRIMARY}"/>'
            + f'<g transform="translate({fmt(90 - 500 * 0.9 * 180 / 1000)} '
              f'{fmt(90 - 500 * 0.9 * 180 / 1000)}) scale({fmt(0.9 * 180 / 1000)})">'
            + stroke_paths(SYMBOL, PAPER, width=46) + "</g>")
    render_svg(svg_doc(180, 180, body), 180, 180, BRAND / "favicon" / f"{PRODUCT}-appicon-180.png",
               background=PRIMARY)

    # maskable 192/512: keep the mark inside the central 80% safe circle
    for n in (192, 512):
        k = 0.78 * n / 778.0  # mark bounding diagonal = 778 U
        body = (f'<rect width="{n}" height="{n}" fill="{PRIMARY}"/>'
                + f'<g transform="translate({fmt(n / 2 - 500 * k)} {fmt(n / 2 - 500 * k)}) '
                  f'scale({fmt(k)})">' + stroke_paths(SYMBOL, PAPER, width=46) + "</g>")
        render_svg(svg_doc(n, n, body), n, n,
                   BRAND / "favicon" / f"{PRODUCT}-maskable-{n}.png", background=PRIMARY)

    # print ------------------------------------------------------------
    write_pdf(BRAND / "print" / f"{PRODUCT}-symbol-primary-color.pdf",
              [(" ".join(SYMBOL), "primary")], 1000, 1000, 170.08)
    _write_horizontal_pdf(BRAND / "print" / f"{PRODUCT}-horizontal-primary-color.pdf")
    write_eps(BRAND / "print" / f"{PRODUCT}-symbol-primary-color.eps",
              [(" ".join(SYMBOL), "primary")], 1000, 1000, 170.08)

    # manifest ---------------------------------------------------------
    write_manifest()


def platform_frame_svg(n: int, color: str) -> str:
    """Vector symbol scaled to the same tight frame as the pixel icons."""
    k = 0.9 * n / H_SYM
    body = (f'<g transform="translate({fmt(n / 2 - 500 * k)} {fmt(n / 2 - 500 * k)}) '
            f'scale({fmt(k)})">' + stroke_paths(SYMBOL, color) + "</g>")
    return svg_doc(n, n, body)


def _write_horizontal_pdf(path: Path):
    """Horizontal lockup PDF: stroke ops in lockup coordinates."""
    x0 = (H_W - (W_SYM + G + W_WORD)) / 2.0
    y0 = (H_H - H_SYM) / 2.0
    scale = 340.16 / H_W  # 120 mm wide
    page_h = H_H * scale
    lines = [f"{fmt(scale)} 0 0 {fmt(-scale)} 0 {fmt(page_h)} cm", "1 J 1 j"]
    c, m, y, k = CMYK["primary"]
    lines.append(f"{fmt(c)} {fmt(m)} {fmt(y)} {fmt(k)} K {STROKE} w")
    lines.append(f"q 1 0 0 1 {fmt(x0 - SYMBOL_BOX['x0'])} {fmt(y0 - SYMBOL_BOX['y0'])} cm")
    lines.append(pdf_ops(" ".join(SYMBOL)))
    lines.append("S Q")
    c, m, y, k = CMYK["ink"]
    lines.append(f"{fmt(c)} {fmt(m)} {fmt(y)} {fmt(k)} K {STROKE} w")
    wx = x0 + W_SYM + G
    wy = y0 + H_SYM - 24.0
    placed, _ = word_layout()
    for ch, x in placed:
        lines.append(f"q 1 0 0 1 {fmt(wx + x)} {fmt(wy)} cm")
        lines.append(pdf_ops(LETTERS[ch]["d"]))
        lines.append("S Q")
    path.write_bytes(_pdf_stream(340.16, page_h, scale, lines))


def write_manifest():
    files = []
    for sub in ("master", "svg", "png", "favicon", "print"):
        for p in sorted((BRAND / sub).glob("*")):
            if not p.is_file() or p.name.startswith("."):
                continue
            ext = p.suffix.lstrip(".")
            if ext not in ("svg", "png", "pdf", "eps", "ico"):
                continue
            name = p.stem
            lockup = next((k for k in ("horizontal", "stacked", "symbol") if k in name), "symbol")
            variant = next((v for v in ("primary-color", "mono-black", "reverse-white") if v in name), None)
            size = None
            m = re.search(r"-(\d+)$", name)
            if m:
                size = int(m.group(1))
            files.append({
                "path": p.relative_to(BRAND).as_posix(),
                "type": ext,
                "lockup": lockup,
                "variant": variant,
                "size": size,
            })
    manifest = {
        "id": PRODUCT,
        "name": NAME,
        "version": "1.0.0",
        "updated": "2026-12-02",
        "canonicalPath": "brand",
        "canvas": 1000,
        "grid": 20,
        "liveArea": 800,
        "keyline": "circle",
        "stroke": STROKE,
        "cornerRadius": 24,
        "symbol": {"height": H_SYM, "width": W_SYM},
        "wordmark": {"capHeight": CAP, "tracking": 0.0, "outlined": True},
        "ratio": {"symbolToCap": round(H_SYM / CAP, 3), "gap": round(G / CAP, 3)},
        "clearSpace": {"unit": "capHeight", "value": 1.0, "minPx": 4},
        "minSize": {"horizontal": 160, "horizontalSmall": 96, "stacked": 64,
                    "symbol": 24, "favicon": 16},
        "colors": {"primary": PRIMARY, "ink": INK, "paper": PAPER, "accent": None},
        "variants": ["primary-color", "mono-black", "reverse-white"],
        "files": files,
        "deprecated": False,
        "owners": {"product": "unassigned", "design": "unassigned",
                   "brand": "unassigned", "legal": "unassigned"},
        "approvals": [{"date": "2026-12-02", "role": "brand", "result": "pending"}],
    }
    (BRAND / f"{PRODUCT}-manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")


if __name__ == "__main__":
    main()
    print("wordmark width", round(W_WORD, 2), "horizontal", H_W, H_H,
          "stacked", S_W, S_H)
