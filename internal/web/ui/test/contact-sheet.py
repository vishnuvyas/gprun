#!/usr/bin/env python3
"""Build screens/mobile/contact-sheet.png: a labelled grid of the main phone views, normal on top row, achromatopsia below."""
import os, sys
from PIL import Image, ImageDraw, ImageFont
base = os.path.join(os.path.dirname(os.path.abspath(__file__)), "screens")
# usage: contact-sheet.py [real]   ("real": the real-server screenshots incl. empty/error states -> screens/real/contact-sheet-mobile.png)
REAL = len(sys.argv) > 1 and sys.argv[1] == "real"
d = os.path.join(base, "real", "mobile") if REAL else os.path.join(base, "mobile")
sd = os.path.join(base, "real", "states")
views = [("01-dashboard-top", "dashboard"), ("02-dashboard-workers", "workers"), ("03-dashboard-queue", "queue"), ("04-worker-history", "worker history"),
         ("05-queue-page2", "queue page 2"), ("06-job-metrics", "job metrics"), ("07-log-search", "log search"), ("09-preview-running", "preview running"),
         ("10-preview-failed", "preview failed"), ("11-login", "login")]
W = 300
def font(n):
    for p in ("/System/Library/Fonts/Helvetica.ttc", "/System/Library/Fonts/Supplemental/Arial.ttf"):
        if os.path.exists(p): return ImageFont.truetype(p, n)
    return ImageFont.load_default()
f = font(16)
def load(name, achro):
    if name.startswith("S:"): p = os.path.join(sd, f"{name[2:]}-iphone14{'-achromatopsia' if achro else ''}.png")
    else: p = os.path.join(d, f"{name}-iphone14-light{'-achromatopsia' if achro else ''}.png")
    im = Image.open(p).convert("RGB"); h = int(im.height * W / im.width); return im.resize((W, h), Image.LANCZOS)
if REAL: views = [("01-dashboard-top", "dashboard"), ("S:03-offline-draining-workers", "workers (offline, draining)"), ("04-worker-history", "worker history"), ("05-queue-page2", "queue page 2"), ("06-job-metrics", "job detail"), ("07-log-search", "log search"), ("09-preview-running", "preview running"),
         ("10-preview-failed", "preview failed"), ("S:01-empty-dashboard", "empty (no jobs)"), ("S:04-server-error-500", "error 500"), ("S:05-server-unreachable", "server unreachable"), ("11-login", "login")]
cols = 6 if REAL else 5; rows = []
for i in range(0, len(views), cols): rows.append(views[i:i + cols])
cellh = int(844 * 2 * W / 780) + 28
sheet = Image.new("RGB", (cols * (W + 12) + 12, len(rows) * 2 * (cellh + 8) + 50), (255, 255, 255))
dr = ImageDraw.Draw(sheet)
dr.text((12, 10), "gpurun dashboard, iPhone 14 (390x844): top row of each pair = normal colour, bottom row = emulated achromatopsia (no colour)", fill=(0, 0, 0), font=f)
y = 40
for r in rows:
    for achro in (False, True):
        for c, (name, label) in enumerate(r):
            x = 12 + c * (W + 12)
            dr.text((x, y), f"{label}{' (grey)' if achro else ''}", fill=(0, 0, 0), font=f)
            sheet.paste(load(name, achro), (x, y + 22))
        y += cellh + 8
sheet = sheet.crop((0, 0, sheet.width, y)).quantize(colors=128, dither=Image.Dither.NONE)
out = os.path.join(base, "real", "contact-sheet-mobile.png") if REAL else os.path.join(d, "contact-sheet.png")
sheet.save(out, optimize=True)
print("contact sheet", sheet.size, os.path.getsize(out) // 1024, "KiB", out)
