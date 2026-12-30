#!/usr/bin/env python3
"""Shrink screenshot PNGs in place: *achromatopsia* / *grayfilter* images become 8-bit grayscale (that is what a
achromat sees anyway), everything else is palette-quantised. Usage: optimize-pngs.py DIR [DIR...]"""
import sys, os
from PIL import Image
total = 0
for d in sys.argv[1:]:
    for f in sorted(os.listdir(d)):
        if not f.endswith(".png"): continue
        p = os.path.join(d, f)
        before = os.path.getsize(p)
        im = Image.open(p).convert("RGB")
        if "achromatopsia" in f or "grayfilter" in f:
            im = im.convert("L")
        else:
            im = im.quantize(colors=int(os.environ.get("QCOLORS","96")), method=Image.Quantize.MEDIANCUT, dither=Image.Dither.NONE)
        im.save(p, optimize=True)
        total += os.path.getsize(p)
        print(f"{f}: {before//1024} KiB -> {os.path.getsize(p)//1024} KiB")
print(f"total {total/1024/1024:.2f} MiB")
