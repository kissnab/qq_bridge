"""生成 E03 的测试图片（只用标准库）。不是正式代码。

画面：白底，3 个红色圆，2 个蓝色正方形，1 个绿色三角形，左下角是七段数码管风格的数字 "47"。
用法：python3 -I make_png.py <宽> <高> <输出.png>
"""

import struct
import sys
import zlib

W, H = int(sys.argv[1]), int(sys.argv[2])
OUTP = sys.argv[3]
S = W / 800.0  # 以 800x600 为基准缩放

px = bytearray(b"\xff\xff\xff" * (W * H))


def put(x, y, c):
    if 0 <= x < W and 0 <= y < H:
        i = (y * W + x) * 3
        px[i:i + 3] = bytes(c)


def rect(x0, y0, x1, y1, c):
    for y in range(int(y0 * S), int(y1 * S)):
        for x in range(int(x0 * S), int(x1 * S)):
            put(x, y, c)


def circle(cx, cy, r, c):
    cx, cy, r = cx * S, cy * S, r * S
    for y in range(int(cy - r), int(cy + r) + 1):
        for x in range(int(cx - r), int(cx + r) + 1):
            if (x - cx) ** 2 + (y - cy) ** 2 <= r * r:
                put(x, y, c)


def triangle(x0, y0, x1, y1, x2, y2, c):
    pts = [(x0 * S, y0 * S), (x1 * S, y1 * S), (x2 * S, y2 * S)]
    ys = [p[1] for p in pts]
    for y in range(int(min(ys)), int(max(ys)) + 1):
        xs = []
        for (ax, ay), (bx, by) in zip(pts, pts[1:] + pts[:1]):
            if (ay <= y < by) or (by <= y < ay):
                xs.append(ax + (y - ay) * (bx - ax) / (by - ay))
        if len(xs) >= 2:
            for x in range(int(min(xs)), int(max(xs)) + 1):
                put(x, y, c)


RED, BLUE, GREEN, BLACK = (220, 30, 30), (30, 60, 220), (30, 170, 60), (20, 20, 20)
for cx, cy in [(120, 110), (300, 90), (480, 140)]:
    circle(cx, cy, 50, RED)
rect(600, 60, 700, 160, BLUE)
rect(560, 250, 660, 350, BLUE)
triangle(300, 230, 230, 360, 370, 360, GREEN)

# 七段数码管：段 a b c d e f g
SEG = {"4": "bcfg", "7": "abc"}


def digit(ch, x, y, w=60, h=110, t=12):
    s = SEG[ch]
    if "a" in s: rect(x, y, x + w, y + t, BLACK)
    if "b" in s: rect(x + w - t, y, x + w, y + h // 2, BLACK)
    if "c" in s: rect(x + w - t, y + h // 2, x + w, y + h, BLACK)
    if "d" in s: rect(x, y + h - t, x + w, y + h, BLACK)
    if "e" in s: rect(x, y + h // 2, x + t, y + h, BLACK)
    if "f" in s: rect(x, y, x + t, y + h // 2, BLACK)
    if "g" in s: rect(x, y + h // 2 - t // 2, x + w, y + h // 2 + t // 2, BLACK)


digit("4", 80, 440)
digit("7", 170, 440)

raw = b"".join(b"\x00" + bytes(px[y * W * 3:(y + 1) * W * 3]) for y in range(H))


def chunk(tag, data):
    c = struct.pack(">I", len(data)) + tag + data
    return c + struct.pack(">I", zlib.crc32(tag + data) & 0xFFFFFFFF)


png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", W, H, 8, 2, 0, 0, 0))
png += chunk(b"IDAT", zlib.compress(raw, 9)) + chunk(b"IEND", b"")
open(OUTP, "wb").write(png)
print(OUTP, W, H, len(png))
