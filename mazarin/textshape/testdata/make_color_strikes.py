"""Writes ColorStrikes.ttf, a bitmap-only font of exactly known colours.

    python3 make_color_strikes.py ColorStrikes.ttf    (fontTools 4.69.1)

The font has two CBDT strikes, 16 and 32 pixels per em, and no outlines. In
both strikes a glyph has the same shape, and its bitmap is one em square with
its bottom a quarter em below the baseline:

    A  one colour: red (255, 0, 0) in strike 16, blue (0, 0, 255) in strike 32
    B  quadrants, clockwise from top left: red, green, blue, and black at
       alpha 128
    C  green, in strike 32 only: Chrome draws nothing at any size, because it
       takes a glyph for a bitmap one only if the font's first strike has it
    D  red, its PNG 8 x 8 in both strikes, not the size its metrics give:
       Chrome draws the PNG at its own size, from the metrics' top left
    E  a PNG cut off in its image data: Chrome draws nothing
"""

import struct
import sys
import zlib

from fontTools.fontBuilder import FontBuilder
from fontTools.ttLib import newTable
from fontTools.ttLib.tables.BitmapGlyphMetrics import SmallGlyphMetrics
from fontTools.ttLib.tables.C_B_D_T_ import cbdt_bitmap_format_17
from fontTools.ttLib.tables.E_B_L_C_ import (
    BitmapSizeTable, SbitLineMetrics, Strike, eblc_index_sub_table_1)

UPEM = 1000
RED, GREEN, BLUE = (255, 0, 0, 255), (0, 255, 0, 255), (0, 0, 255, 255)
HALF_BLACK = (0, 0, 0, 128)


def png(size, color_at):
    def chunk(tag, data):
        return (struct.pack(">I", len(data)) + tag + data
                + struct.pack(">I", zlib.crc32(tag + data)))
    rows = b"".join(
        b"\0" + b"".join(bytes(color_at(x, y)) for x in range(size))
        for y in range(size))
    return (b"\x89PNG\r\n\x1a\n"
            + chunk(b"IHDR", struct.pack(">IIBBBBB", size, size, 8, 6, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(rows, 9)) + chunk(b"IEND", b""))


def glyph(ppem, data):
    g = cbdt_bitmap_format_17(b"", None)
    g.metrics = SmallGlyphMetrics()
    g.metrics.width = g.metrics.height = g.metrics.Advance = ppem
    g.metrics.BearingX, g.metrics.BearingY = 0, ppem * 3 // 4
    g.imageData = data
    return g


def strike(ppem):
    def quadrant(x, y):
        right, bottom = x >= ppem // 2, y >= ppem // 2
        return [[RED, GREEN], [HALF_BLACK, BLUE]][bottom][right]
    solid = RED if ppem == 16 else BLUE
    glyphs = {"A": glyph(ppem, png(ppem, lambda x, y: solid)),
              "B": glyph(ppem, png(ppem, quadrant))}
    if ppem == 32:
        glyphs["C"] = glyph(ppem, png(ppem, lambda x, y: GREEN))
    glyphs["D"] = glyph(ppem, png(8, lambda x, y: RED))
    glyphs["E"] = glyph(ppem, png(ppem, lambda x, y: RED)[:45])
    return glyphs


def line_metrics(ppem):
    m = SbitLineMetrics()
    for name in ("caretSlopeNumerator", "caretSlopeDenominator", "caretOffset",
                 "minOriginSB", "minAdvanceSB", "maxBeforeBL", "minAfterBL",
                 "pad1", "pad2"):
        setattr(m, name, 0)
    m.ascender, m.descender, m.widthMax = ppem * 3 // 4, -(ppem // 4), ppem
    return m


def main(path):
    order = [".notdef", "space", "A", "B", "C", "D", "E"]
    fb = FontBuilder(UPEM, isTTF=True)
    fb.setupGlyphOrder(order)
    fb.setupCharacterMap({ord(" "): "space", **{ord(c): c for c in "ABCDE"}})
    fb.setupHorizontalMetrics({name: (UPEM, 0) for name in order})
    fb.setupHorizontalHeader(ascent=750, descent=-250)
    fb.setupNameTable({"familyName": "ColorStrikes", "styleName": "Regular"})
    fb.setupOS2(sTypoAscender=750, usWinAscent=750, usWinDescent=250)
    fb.setupPost()
    font = fb.font
    font["maxp"].tableVersion = 0x00005000
    font["head"].created = font["head"].modified = 0
    font.recalcTimestamp = False

    cbdt, cblc = newTable("CBDT"), newTable("CBLC")
    cbdt.version = cblc.version = 3.0
    cbdt.strikeData, cblc.strikes = [], []
    for ppem in (16, 32):
        glyphs = strike(ppem)
        cbdt.strikeData.append(glyphs)
        s = Strike()
        size = s.bitmapSizeTable = BitmapSizeTable()
        size.hori, size.vert = line_metrics(ppem), line_metrics(ppem)
        size.colorRef, size.flags, size.bitDepth = 0, 1, 32
        size.ppemX = size.ppemY = ppem
        index = eblc_index_sub_table_1(b"", None)
        index.indexFormat, index.imageFormat = 1, 17
        index.names = list(glyphs)
        s.indexSubTables = [index]
        cblc.strikes.append(s)
    font["CBDT"], font["CBLC"] = cbdt, cblc
    font.save(path)


main(sys.argv[1])
