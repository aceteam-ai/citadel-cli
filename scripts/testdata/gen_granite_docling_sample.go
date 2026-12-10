//go:build ignore

// gen_granite_docling_sample.go writes the sample page that
// scripts/granite-docling-smoke.sh sends to the engine: a synthetic one-page
// document (title, heading, paragraph, short list, small table) drawn in a
// bitmap font, so the smoke test needs no network and no real document.
//
//	go run scripts/testdata/gen_granite_docling_sample.go scripts/testdata/granite-docling-sample-page.png
//
// The output is deterministic.
package main

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

const (
	w, h  = 400, 520 // drawn at 1x, written at 2x
	scale = 2
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run gen_granite_docling_sample.go OUT.png")
		os.Exit(2)
	}
	img := image.NewGray(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.Gray{Y: 255}), image.Point{}, draw.Src)
	ink := image.NewUniform(color.Gray{Y: 0})
	d := &font.Drawer{Dst: img, Src: ink, Face: basicfont.Face7x13}
	text := func(x, y int, s string) {
		d.Dot = fixed.P(x, y)
		d.DrawString(s)
	}
	hline := func(x0, x1, y int) {
		for x := x0; x <= x1; x++ {
			img.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	vline := func(x, y0, y1 int) {
		for y := y0; y <= y1; y++ {
			img.SetGray(x, y, color.Gray{Y: 0})
		}
	}

	text(40, 50, "QUARTERLY NOTE")
	hline(40, 360, 58)
	text(40, 90, "Overview")
	for i, line := range []string{
		"Revenue grew twelve percent over the",
		"previous quarter while costs fell.",
		"The table below lists the results.",
	} {
		text(40, 115+i*16, line)
	}
	text(40, 185, "- Alpha release shipped")
	text(40, 201, "- Beta release planned")

	// A 3x3 table.
	x0, y0, cw, rh := 40, 230, 100, 24
	for r := 0; r <= 3; r++ {
		hline(x0, x0+3*cw, y0+r*rh)
	}
	for c := 0; c <= 3; c++ {
		vline(x0+c*cw, y0, y0+3*rh)
	}
	for r, row := range [][]string{{"Year", "Revenue", "Costs"}, {"2024", "10", "7"}, {"2025", "12", "6"}} {
		for c, cell := range row {
			text(x0+c*cw+8, y0+r*rh+16, cell)
		}
	}
	text(40, 480, "Page 1")

	big := image.NewGray(image.Rect(0, 0, w*scale, h*scale))
	for y := 0; y < h*scale; y++ {
		for x := 0; x < w*scale; x++ {
			big.SetGray(x, y, img.GrayAt(x/scale, y/scale))
		}
	}
	f, err := os.Create(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	if err := png.Encode(f, big); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
