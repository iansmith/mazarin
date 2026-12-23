# Slides

Put the deck's images here. The slides app embeds this directory at build
time and shows one slide per image, ordered by file name. An `.html` file
with the same stem as an image is drawn over it.

The images are not kept in git (`*.jpeg`, `*.jpg` and `*.png` in this
directory are ignored). This file is, because the build needs the
directory to exist and to hold at least one file it can embed. With no
images the app builds and shows nothing.
