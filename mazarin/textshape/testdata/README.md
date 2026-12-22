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
