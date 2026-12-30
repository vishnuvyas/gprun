#!/usr/bin/env python3
"""Build screens/mobile/contact-sheet.png: a labelled grid of the main phone views, normal on top row, achromatopsia below."""
import os, sys
from PIL import Image, ImageDraw, ImageFont
d = os.path.join(os.path.dirname(os.path.abspath(__file__)), "screens", "mobile")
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
    p = os.path.join(d, f"{name}-iphone14-light{'-achromatopsia' if achro else ''}.png")
    im = Image.open(p).convert("RGB"); h = int(im.height * W / im.width); return im.resize((W, h), Image.LANCZOS)
cols = 5; rows = []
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
sheet.save(os.path.join(d, "contact-sheet.png"), optimize=True)
print("contact sheet", sheet.size, os.path.getsize(os.path.join(d, "contact-sheet.png")) // 1024, "KiB")
