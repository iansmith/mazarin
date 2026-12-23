# Font samples for testing

- `Amiri-Subset.ttf`: Amiri Regular, SIL Open Font License 1.1 (`OFL.txt`),
  https://github.com/alif-type/amiri. Subset with fonttools from the copy in
  go-text/typesetting v0.3.4 (`font/testdata/Amiri-Regular.ttf`):
  `pyftsubset Amiri-Regular.ttf --unicodes=0020,0061-007A,0627,0628,0644,0645,064E
  --layout-features=init,medi,fina,isol,rlig,ccmp,kern,mark,mkmk --notdef-outline`
- `UnderlineTest-VF.ttf`: Variable Underline Test, Apache License 2.0
  (https://www.apache.org/licenses/LICENSE-2.0), unchanged from
  web-platform-tests `css/css-text-decor/resources/`. Axes UNDO and UNDS move
  the underline through the MVAR table.
- `NotoColorEmoji-Subset.ttf`: Noto Color Emoji 2.047, SIL Open Font License
  1.1 (`OFL.txt`), Copyright 2022 Google Inc.,
  https://github.com/googlefonts/noto-emoji. Four glyphs of the font's one CBDT
  strike, 109 pixels per em, subset with fonttools from
  `fonts/NotoColorEmoji.ttf`:
  `pyftsubset NotoColorEmoji.ttf --unicodes=0020,1F600,2764,1F1FA,1F1F8
  --layout-features='*'`
- `ColorStrikes.ttf`: made for these tests by `make_color_strikes.py`, which
  says what each glyph is.
- `color_glyphs.html`, `color_glyphs.png`: text in the two colour fonts, as a
  page and as Chrome 159 draws it on Linux. The test draws the page's cases and
  compares. To take the picture again, in this directory:
  `chrome-headless-shell --disable-gpu --hide-scrollbars
  --allow-file-access-from-files --virtual-time-budget=3000
  --window-size=480,560 --screenshot=color_glyphs.png
  file://$PWD/color_glyphs.html`
