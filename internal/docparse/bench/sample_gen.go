package bench

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"

	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

// The bundled sample set is four synthetic pages drawn here with a bitmap font,
// each with a ground-truth Markdown file. It exists to exercise the harness
// (and give an operator a first run that needs no documents); the benchmark set
// itself is chosen by the operator. Nothing in it is a real document.
//
// Regenerate the committed files with:
//
//	go test ./internal/docparse/bench -run TestSampleSetIsUpToDate -update-sample

const (
	sampleW, sampleH = 400, 520 // drawn at 1x, written at 2x
	sampleScale      = 2
)

// samplePage is one page's drawing plus its ground truth.
type samplePage struct {
	name  string
	draw  func(c *canvas)
	truth string
}

type canvas struct {
	img  *image.Gray
	face font.Face
}

func newCanvas() *canvas {
	img := image.NewGray(image.Rect(0, 0, sampleW, sampleH))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.Gray{Y: 255}), image.Point{}, draw.Src)
	return &canvas{img: img, face: basicfont.Face7x13}
}

func (c *canvas) text(x, y int, s string) {
	d := &font.Drawer{Dst: c.img, Src: image.NewUniform(color.Gray{Y: 0}), Face: c.face, Dot: fixed.P(x, y)}
	d.DrawString(s)
}

// lines draws consecutive lines 16 px apart from (x, y) and returns the next y.
func (c *canvas) lines(x, y int, ls ...string) int {
	for _, l := range ls {
		c.text(x, y, l)
		y += 16
	}
	return y
}

func (c *canvas) hline(x0, x1, y int) {
	for x := x0; x <= x1; x++ {
		c.img.SetGray(x, y, color.Gray{Y: 0})
	}
}

func (c *canvas) vline(x, y0, y1 int) {
	for y := y0; y <= y1; y++ {
		c.img.SetGray(x, y, color.Gray{Y: 0})
	}
}

// table draws a ruled grid of rows (cell text left-aligned) and returns the y
// below it.
func (c *canvas) table(x0, y0, colW, rowH int, rows [][]string) int {
	cols := len(rows[0])
	for r := 0; r <= len(rows); r++ {
		c.hline(x0, x0+cols*colW, y0+r*rowH)
	}
	for k := 0; k <= cols; k++ {
		c.vline(x0+k*colW, y0, y0+len(rows)*rowH)
	}
	for r, row := range rows {
		for k, cell := range row {
			c.text(x0+k*colW+8, y0+r*rowH+16, cell)
		}
	}
	return y0 + len(rows)*rowH
}

func (c *canvas) scaled() *image.Gray {
	big := image.NewGray(image.Rect(0, 0, sampleW*sampleScale, sampleH*sampleScale))
	for y := 0; y < sampleH*sampleScale; y++ {
		for x := 0; x < sampleW*sampleScale; x++ {
			big.SetGray(x, y, c.img.GrayAt(x/sampleScale, y/sampleScale))
		}
	}
	return big
}

func samplePages() []samplePage {
	return []samplePage{
		{
			name: "page-01-memo",
			draw: func(c *canvas) {
				c.text(40, 50, "FIELD TRIAL MEMO")
				c.hline(40, 360, 58)
				c.text(40, 90, "Summary")
				y := c.lines(40, 115,
					"The trial ran for six weeks at two sites.",
					"Staff reported fewer delays and clearer",
					"handovers between shifts.")
				c.text(40, y+20, "Next steps")
				c.lines(40, y+45,
					"- Extend the trial to a third site",
					"- Review the handover checklist",
					"- Report back in March")
				c.text(40, 480, "Page 1")
			},
			truth: "# FIELD TRIAL MEMO\n\n## Summary\n\nThe trial ran for six weeks at two sites. Staff reported fewer delays and clearer handovers between shifts.\n\n## Next steps\n\n- Extend the trial to a third site\n- Review the handover checklist\n- Report back in March\n\nPage 1\n",
		},
		{
			name: "page-02-table",
			draw: func(c *canvas) {
				c.text(40, 50, "QUARTERLY RESULTS")
				c.hline(40, 360, 58)
				c.text(40, 90, "Figures are in thousands of units.")
				y := c.table(40, 110, 80, 26, [][]string{
					{"Region", "Q1", "Q2", "Q3"},
					{"North", "120", "135", "142"},
					{"South", "98", "104", "111"},
					{"East", "76", "81", "79"},
					{"West", "143", "150", "158"},
				})
				c.text(40, y+30, "Source: internal records")
				c.text(40, 480, "Page 2")
			},
			truth: "# QUARTERLY RESULTS\n\nFigures are in thousands of units.\n\n| Region | Q1 | Q2 | Q3 |\n|---|---|---|---|\n| North | 120 | 135 | 142 |\n| South | 98 | 104 | 111 |\n| East | 76 | 81 | 79 |\n| West | 143 | 150 | 158 |\n\nSource: internal records\n\nPage 2\n",
		},
		{
			name: "page-03-checklist",
			draw: func(c *canvas) {
				c.text(40, 50, "SETUP CHECKLIST")
				c.hline(40, 360, 58)
				y := c.lines(40, 90,
					"1. Unpack the unit and check the parts",
					"2. Connect the power cable",
					"3. Attach the network cable",
					"4. Press and hold the start button",
					"5. Wait for the green light",
					"6. Run the self test")
				c.text(40, y+20, "Notes")
				c.lines(40, y+45,
					"If the light stays amber, restart the unit",
					"and repeat steps four and five.")
				c.text(40, 480, "Page 3")
			},
			truth: "# SETUP CHECKLIST\n\n1. Unpack the unit and check the parts\n2. Connect the power cable\n3. Attach the network cable\n4. Press and hold the start button\n5. Wait for the green light\n6. Run the self test\n\n## Notes\n\nIf the light stays amber, restart the unit and repeat steps four and five.\n\nPage 3\n",
		},
		{
			name: "page-04-mixed",
			draw: func(c *canvas) {
				c.text(40, 50, "SITE SURVEY")
				c.hline(40, 360, 58)
				c.text(40, 90, "Method")
				y := c.lines(40, 115,
					"Each site was visited twice and rated",
					"on three measures by the same reviewer.")
				y = c.table(40, y+15, 100, 26, [][]string{
					{"Site", "Access", "Safety"},
					{"Alpha", "good", "fair"},
					{"Beta", "fair", "good"},
				})
				c.text(40, y+30, "Findings")
				c.lines(40, y+55,
					"Both sites met the minimum standard.",
					"Beta needs better signage at the gate.")
				c.text(40, 480, "Page 4")
			},
			truth: "# SITE SURVEY\n\n## Method\n\nEach site was visited twice and rated on three measures by the same reviewer.\n\n| Site | Access | Safety |\n|---|---|---|\n| Alpha | good | fair |\n| Beta | fair | good |\n\n## Findings\n\nBoth sites met the minimum standard. Beta needs better signage at the gate.\n\nPage 4\n",
		},
	}
}

// GenerateSample writes the sample set into dir (created if absent): for each
// page a PNG and a Markdown ground-truth file with the same base name. The
// output is deterministic.
func GenerateSample(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, p := range samplePages() {
		c := newCanvas()
		p.draw(c)
		var buf bytes.Buffer
		if err := png.Encode(&buf, c.scaled()); err != nil {
			return fmt.Errorf("encode %s: %w", p.name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, p.name+".png"), buf.Bytes(), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, p.name+".md"), []byte(p.truth), 0o644); err != nil {
			return err
		}
	}
	return nil
}
