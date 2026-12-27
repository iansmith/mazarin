#!/usr/bin/env python3
"""Generates vt100.html: a 1:1 pixel mockup of the VT100 terminal window.

All geometry is in framebuffer pixels. fontsvc scales by pointSize/upem, so
18 point is 18 pixels. Usage: python3 gen.py
"""
import base64, os
from xml.sax.saxutils import escape as esc
HERE = os.path.dirname(os.path.abspath(__file__))
FONT = os.path.join(HERE, "../../../maz/linux/AtkinsonHyperlegibleMono-Regular.otf")

COLS, ROWS, CW, CH, PT = 80, 24, 12, 24, 18       # the character grid
W, H = 1370, 1006                                 # whole window
TX, TY = 118, 94                                  # top left of cell (0,0)
TW, TH = COLS*CW, ROWS*CH                         # 960 x 576
o = []
def add(s): o.append(s)
def rect(x, y, w, h, fill, r=0, extra=""):
    add(f'<rect x="{x:g}" y="{y:g}" width="{w:g}" height="{h:g}" rx="{r:g}" fill="{fill}" {extra}/>')
def path(d, fill, extra=""): add(f'<path d="{d}" fill="{fill}" {extra}/>')

# ---------------------------------------------------------------- monitor
path("M52 8 H1318 Q1334 8 1335 24 L1346 750 H24 L35 24 Q36 8 52 8Z", "url(#case)")
path("M52 8 H1318 Q1334 8 1335 24 L1346 750 H1338 L1327 24 Q1326 13 1316 13 H54Z", "#000", 'opacity=".10"')
path("M52 8 Q36 8 35 24 L24 750 H29 L40 26 Q41 12 54 12Z", "#fff", 'opacity=".45"')
rect(1140, 8, 178, 5, "#fff", 2, 'opacity=".45"')
# Dark bezel: wraps over the top edge, round only at the bottom.
path("M56 8 H1140 V674 Q1140 712 1102 712 H94 Q56 712 56 674Z", "#fff", 'opacity=".5" transform="translate(1.5 2)"')
path("M56 8 H1140 V674 Q1140 712 1102 712 H94 Q56 712 56 674Z", "url(#bezel)")
path("M56 8 H1140 V40 H56Z", "url(#roll)")
rect(56, 8, 1084, 704, "url(#grain)", 0, 'opacity=".25" clip-path="url(#bez)"')
# Recess: four walls sloping in to the glass.
path("M100 50 H1096 Q1118 50 1118 72 V674 Q1118 696 1096 696 H100 Q78 696 78 674 V72 Q78 50 100 50Z", "#0c0a09")
path("M82 58 L96 74 V690 L82 690Z", "#221e1b"); path("M1114 58 L1100 74 V690 H1114Z", "#2b2622")
path("M86 692 L100 682 H1096 L1110 692Z", "#4b433c")
# Glass: a picture tube has slightly bowed sides.
G = "M112 73 Q598 64 1084 73 Q1098 74 1099 88 Q1106 382 1099 676 Q1098 690 1084 691 Q598 698 112 691 Q98 690 97 676 Q90 382 97 88 Q98 74 112 73Z"
path(G, "url(#glass)", 'stroke="#000" stroke-width="2"')

path(G, "url(#vig)")
path("M112 73 Q598 64 1084 73 Q1098 74 1099 88 L1100 130 Q640 96 96 300 L97 88 Q98 74 112 73Z", "url(#sheen)")

# ---------------------------------------------------------------- screen
N, B, U, R = "", "b", "u", "r"                    # normal, bold, underline, reverse
def q(s): return s[:COLS]
ruler = "".join("%d" % ((i+1) % 10) for i in range(COLS))
L = [
 [(N,"mazzy login: "),(N,"ian")],
 [(N,"")],
 [(N,"$ stty size")],
 [(N,"24 80")],
 [(N,"$ cat ruler.txt")],
 [(N,"         1         2         3         4         5         6         7         8")],
 [(N,ruler)],
 [(N,"$ ls -l /usr/src/hello")],
 [(N,"total 12")],
 [(N,"-rw-r--r--  1 ian  staff    27 Dec 27 09:14 go.mod")],
 [(N,"-rw-r--r--  1 ian  staff   142 Dec 27 09:15 main.go")],
 [(N,"-rwxr-xr-x  1 ian  staff  2048 Dec 27 09:15 run.sh")],
 [(N,"$ vttest")],
 [(N,"")], [(N,"")], [(N,"")], [(N,"")], [(N,"")], [(N,"")], [(N,"")], [(N,"")],
 [(N,"$ echo \"0O 1lI| 5S 8B {}[]() ~^`'\"")],
 [(N,"0O 1lI| 5S 8B {}[]() ~^`'")],
 [(N,"$ ")],
]
assert len(L) == ROWS
INK = "#dce8f4"
def put(col, row, s, a=N):
    assert 0 <= col and col+len(s) <= COLS and 0 <= row < ROWS, (row, s)
    x, y = TX+col*CW, TY+row*CH
    if a == R: rect(x, y, len(s)*CW, CH, INK)
    cells = [(i, c) for i, c in enumerate(s) if c != " "]
    if cells:
        # Each glyph (11.38 wide) is placed on its own whole-pixel cell.
        xs = " ".join(str(x+i*CW) for i, _ in cells)
        cls = "t" + (" inv" if a == R else " bold" if a == B else "")
        add(f'<text class="{cls}" x="{xs}" y="{y+18}">{esc("".join(c for _, c in cells))}</text>')
    if a == U: rect(x, y+21, len(s)*CW, 1.5, INK)
add('<g filter="url(#glow)">')
for r, runs in enumerate(L):
    c = 0
    for a, s in runs: put(c, r, s, a); c += len(s)
# Line drawing. The font has no box glyphs, so cells are stroked, and join.
def cx(c): return TX+c*CW+CW/2
def cy(r): return TY+r*CH+CH/2
x0, x1, xm, y0, y1, ym = cx(2), cx(77), cx(39), cy(13), cy(20), cy(15)
add(f'<path d="M{x0} {y0}H{x1}V{y1}H{x0}Z M{x0} {ym}H{x1} M{xm} {ym}V{y1}" fill="none" stroke="{INK}" stroke-width="1.6"/>')
put(4, 14, "VT100 video attributes"); put(41, 14, "Special graphics")
put(4, 16, "normal"); put(19, 16, "bold", B)
put(4, 17, "underscore", U); put(19, 17, " reverse ", R)
put(4, 18, "blink"); put(19, 18, "bold underscore", U); put(19, 18, "bold underscore", B)
put(4, 19, "cursor: block or line")
gx, gy = cx(42), cy(16)
add(f'<path d="M{gx} {gy}H{gx+8*CW}V{gy+3*CH}H{gx}Z M{gx} {gy+CH}H{gx+8*CW} M{gx+4*CW} {gy}V{gy+3*CH}" fill="none" stroke="{INK}" stroke-width="1.6"/>')
for i in range(12):                                # checkerboard cells
    for yy in range(0, CH, 4):
        for xx in range(0, CW, 4):
            rect(TX+(54+i)*CW+xx+(yy//4%2)*2, TY+17*CH+yy, 2, 2, INK)
pts = [(54, 4), (57, 1), (60, 0), (63, 2), (66, 4)]
for i, (c, s) in enumerate(pts[:-1]):              # scan lines 1,3,5,7,9
    yy = TY+18*CH+4+s*4
    add(f'<path d="M{TX+c*CW} {yy}h{3*CW}" stroke="{INK}" stroke-width="1.6"/>')
put(68, 17, "checker"); put(68, 18, "scans")
rect(TX+2*CW, TY+23*CH, CW, CH, INK)               # block cursor
add('</g>')
path(G, "url(#scan)")

# ---------------------------------------------------------------- badge, chin
bx, by = 1158, 560
rect(bx, by, 164, 32, "#1d1817", 3, 'stroke="#fff" stroke-opacity=".35"')
for i, ch in enumerate("digital"):
    rect(bx+7+i*12, by+6, 11, 20, "#efebe0")
    add(f'<text class="logo" x="{bx+12.5+i*12}" y="{by+21}">{ch}</text>')
add(f'<text class="vt" x="{bx+97}" y="{by+22}" textLength="59">VT100</text>')
path("M24 750 H1346 L1345 768 Q1344 776 1336 776 H34 Q26 776 25 768Z", "url(#lip)")
rect(24, 748.5, 1322, 2, "#6d5f45"); rect(24, 750.5, 1322, 1.5, "#fff", 0, 'opacity=".5"')

# ---------------------------------------------------------------- keyboard
path("M40 776 H1330 L1336 792 H34Z", "#4c4231")
path("M34 786 H1336 Q1342 786 1343 792 L1362 968 H8 L27 792 Q28 786 34 786Z", "url(#kcase)")
path("M8 966 H1362 V978 Q1362 992 1348 992 H22 Q8 992 8 978Z", "url(#lip)")
rect(8, 965, 1354, 1.5, "#fff", 0, 'opacity=".55"')
rect(8, 984, 1354, 1.5, "#6d5f45", 0, 'opacity=".6"')
path("M44 794 H1326 Q1330 794 1331 799 L1344 948 Q1345 960 1334 960 H36 Q25 960 26 948 L39 799 Q40 794 44 794Z", "url(#deck)")
P, PH, KX, KY = 54, 26, 82, 800                    # key pitch and origin
KPX = 18.3                                         # keypad column, in keys
def kpath(x, y, w, h, inset=0): return x+1+inset, y+1, w-2-2*inset, h-2
def key(u, row, w, legend, h=1, small=None):
    x, y, ww, hh = KX+u*P, KY+row*PH, w*P, h*PH
    rect(x+1, y+1, ww-2, hh-1, "#0a0908", 4)
    rect(x+4, y+1.5, ww-8, hh-6, "url(#cap)", 3.5)
    label(x+ww/2, y+hh/2-1.5, legend)
def label(mx, my, legend):
    if isinstance(legend, tuple):                  # (unshifted, shifted)
        n = len(legend); step = 15 if n == 2 else 12
        for i, c in enumerate(legend):
            add(f'<text class="k" x="{mx+(i-(n-1)/2)*step:g}" y="{my+4.5:g}">{esc(c)}</text>')
    elif "\n" in legend:
        a, b = legend.split("\n")
        add(f'<text class="kt" x="{mx:g}" y="{my-0.6:g}">{a}</text><text class="kt" x="{mx:g}" y="{my+7.6:g}">{b}</text>')
    elif legend in ("up","down","left","right"):
        a = {"up":0,"right":90,"down":180,"left":270}[legend]
        add(f'<path transform="translate({mx:g} {my:g}) rotate({a})" d="M0 6V-5M-4 -1L0 -5.5L4 -1" fill="none" stroke="#f1ede2" stroke-width="1.7"/>')
    elif len(legend) == 1: add(f'<text class="k" x="{mx:g}" y="{my+4.8:g}">{esc(legend)}</text>')
    else: add(f'<text class="ks" x="{mx:g}" y="{my+3.4:g}">{esc(legend)}</text>')

key(.98, 0, 1.4, "SET-UP")
for i, a in enumerate(("up","down","left","right")): key(11.98+i, 0, 1, a)
u = .98
for k in ["ESC",("1","!"),("2","@"),("3","#","£"),("4","$"),("5","%"),("6","^"),("7","&"),("8","*"),("9","("),("0",")"),("-","_"),("=","+"),("`","~"),"BACK\nSPACE","BREAK"]:
    key(u, 1, 1, k); u += 1
key(1.12, 2, 1.36, "TAB")
for i, k in enumerate(list("QWERTYUIOP")+[("[","{"),("]","}")]): key(2.48+i, 2, 1, k)
key(0, 3, 1, "CTRL"); key(1, 3, 1.73, "CAPS\nLOCK")
for i, k in enumerate(list("ASDF")+["BELL\nG"]+list("HJKL")+[(";",":"),("'",'"')]): key(2.73+i, 3, 1, k)
# RETURN is one L-shaped key across two rows.
rx, ry = KX+14.48*P, KY+2*PH
add(f'<path d="M{rx+1} {ry+1}h{P-2}v{2*PH-1}h{-(1.45*P-2)}v{-(PH-1)}h{.45*P}Z" fill="#0a0908"/>')
add(f'<path d="M{rx+4} {ry+2}h{P-8}v{2*PH-6}h{-(1.45*P-8)}v{-(PH-5)}h{.45*P}Z" fill="url(#cap)" stroke="url(#cap)" stroke-width="2" stroke-linejoin="round"/>')
label(rx+P-1.45*P/2, ry+1.5*PH-1.5, "RETURN")
key(15.48, 2, 1, "DELETE"); key(15.48, 3, 1, ("\\","|"))
key(0, 4, 1, "NO\nSCROLL"); key(1, 4, 2.23, "SHIFT")
for i, k in enumerate(list("ZXCVBNM")+[(",","<"),(".",">"),("/","?")]): key(3.23+i, 4, 1, k)
key(13.23, 4, 1.73, "SHIFT"); key(14.96, 4, 1, "LINE\nFEED")
key(3.6, 5, 9.1, " ")
for r, ks in enumerate([["PF1","PF2","PF3","PF4"],list("789-"),list("456,"),list("123")]):
    for i, k in enumerate(ks): key(KPX+i, r, 1, k)
key(KPX+3, 3, 1, "ENTER", h=2); key(KPX, 4, 2, "0"); key(KPX+2, 4, 1, ".")
# Indicator lamps, between SET-UP and the arrows.
rect(KX+2.65*P, KY+1, 9.1*P, PH-3, "#191615", 2)
for i, (n, on) in enumerate([("ON LINE",1),("LOCAL",0),("KBD LOCKED",0),("L1",0),("L2",0),("L3",0),("L4",0)]):
    lx = KX+(3.3+i*1.3)*P
    add(f'<text class="led" x="{lx:g}" y="{KY+9}">{n}</text>')
    if on: add(f'<circle cx="{lx:g}" cy="{KY+17}" r="8" fill="url(#lit)"/>')
    add(f'<circle cx="{lx:g}" cy="{KY+17}" r="3.4" fill="{"#ff5a48" if on else "#4d1512"}"/>')

def grad(id, stops, d="0 0 0 1"):
    a = d.split()
    return f'<linearGradient id="{id}" x1="{a[0]}" y1="{a[1]}" x2="{a[2]}" y2="{a[3]}">' + "".join(f'<stop offset="{p}" stop-color="{c}"'+(f' stop-opacity="{op[0]}"' if op else '')+'/>' for p, c, *op in stops) + '</linearGradient>'
defs = (grad("case",[(0,"#e9dfc6"),(.06,"#e2d6ba"),(.8,"#d9ccae"),(1,"#cdbf9f")])
 + grad("kcase",[(0,"#d3c6a7"),(.8,"#dfd3b6"),(1,"#e6dbc0")])
 + grad("lip",[(0,"#ded2b4"),(.45,"#c9bb9a"),(1,"#8f8265")])
 + grad("bezel",[(0,"#3d3631"),(.08,"#342e2a"),(1,"#2b2623")])
 + grad("roll",[(0,"#1f1b19",.9),(.35,"#6a5f56",.75),(1,"#342e2a",0)])
 + grad("deck",[(0,"#2a2624"),(1,"#3a3431")])
 + grad("cap",[(0,"#3a3634"),(.15,"#2a2725"),(1,"#1b1918")])
 + grad("sheen",[(0,"#cfe0e6",.10),(1,"#cfe0e6",0)],"0 0 .35 1")
 + '<radialGradient id="glass" cx=".5" cy=".45" r=".75"><stop offset="0" stop-color="#1b2123"/><stop offset="1" stop-color="#0b0e0f"/></radialGradient>'
 '<radialGradient id="vig" cx=".5" cy=".5" r=".72"><stop offset=".78" stop-color="#000" stop-opacity="0"/><stop offset="1" stop-color="#000" stop-opacity=".45"/></radialGradient>'
 '<radialGradient id="lit"><stop offset="0" stop-color="#ff4a38" stop-opacity=".7"/><stop offset="1" stop-color="#ff4a38" stop-opacity="0"/></radialGradient>'
 '<pattern id="scan" width="4" height="2" patternUnits="userSpaceOnUse"><rect width="4" height="1" fill="#000" opacity=".13"/></pattern>'
 '<pattern id="grain" width="5" height="5" patternUnits="userSpaceOnUse"><rect x="1" y="1" width="1" height="1" fill="#8b7d70" opacity=".5"/><rect x="3" y="4" width="1" height="1" fill="#000" opacity=".6"/></pattern>'
 '<clipPath id="bez"><path d="M56 8 H1140 V674 Q1140 712 1102 712 H94 Q56 712 56 674Z M78 50 V696 H1118 V50Z" clip-rule="evenodd"/></clipPath>'
 '<filter id="glow" x="-2%" y="-2%" width="104%" height="104%"><feGaussianBlur stdDeviation="2.2" result="b"/><feComponentTransfer in="b" result="c"><feFuncA type="linear" slope=".45"/></feComponentTransfer><feMerge><feMergeNode in="c"/><feMergeNode in="SourceGraphic"/></feMerge></filter>')
f64 = base64.b64encode(open(FONT, "rb").read()).decode()
css = f"""@font-face{{font-family:AHM;src:url(data:font/otf;base64,{f64})}}
html,body{{margin:0;background:transparent}} svg{{display:block;width:100%;max-width:{W}px;height:auto;margin:0 auto}}
text{{font-family:AHM,monospace;fill:#f1ede2;text-anchor:middle}}
.t{{font-size:{PT}px;fill:{INK};text-anchor:start}} .inv{{fill:#0f1314}} .bold{{fill:#fff;stroke:#fff;stroke-width:.7}}
.k{{font-size:14px}} .ks{{font-size:10px}} .kt{{font-size:8px}} .led{{font-size:8px;fill:#cfc8ba}}
.logo{{font-family:Helvetica,Arial,sans-serif;font-size:15px;fill:#1d1817}}
.vt{{font-family:"Avant Garde","Century Gothic",Futura,Helvetica,Arial,sans-serif;font-size:18px;fill:#e2583a;text-anchor:start}}"""
svg = f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" role="img" aria-label="VT100 terminal mockup"><defs>{defs}</defs>{"".join(o)}</svg>'
open(os.path.join(HERE, "vt100.html"), "w").write(f'<!DOCTYPE html><html><head><meta charset="utf-8"><title>VT100 terminal</title><style>{css}</style></head><body>{svg}</body></html>')
print(f"window {W}x{H}, text {TW}x{TH} at ({TX},{TY}), cell {CW}x{CH}")
