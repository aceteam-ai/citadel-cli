package extract

import (
	"reflect"
	"testing"
)

func TestSpecForCoversTheDesignedTypes(t *testing.T) {
	want := []string{".doc", ".docx", ".jpeg", ".jpg", ".msg", ".pdf", ".pst", ".pub", ".wps", ".xls", ".xlsx"}
	if got := Extensions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Extensions() = %v, want %v", got, want)
	}
	s, ok := SpecFor("/a/B.DOC")
	if !ok || s.Format != FormatDOC || !reflect.DeepEqual(s.Chain, []string{"antiword", "catdoc", "wvText"}) {
		t.Fatalf("SpecFor(.DOC) = %+v %v", s, ok)
	}
	if s, _ := SpecFor("x.jpg"); !s.OCR {
		t.Error("an image is OCR input")
	}
	if s, _ := SpecFor("x.pdf"); s.OCR {
		t.Error("a PDF is OCR'd per page, not as a whole file")
	}
	if _, ok := SpecFor("x.bin"); ok {
		t.Error(".bin must not be extracted")
	}
	// The returned chain is a copy: callers cannot edit the table.
	s, _ = SpecFor("x.xls")
	s.Chain[0] = "changed"
	if s2, _ := SpecFor("x.xls"); s2.Chain[0] != "python-calamine" {
		t.Fatal("SpecFor leaked the table's chain slice")
	}
}

func TestOCRPagesIsPerPage(t *testing.T) {
	cases := []struct {
		chars []int
		want  []int
	}{
		{[]int{450, 0, 12, 99, 100}, []int{2, 3, 4}},
		{[]int{300, 300}, nil},
		{[]int{-1, 500}, []int{1}},
		{nil, nil},
	}
	for _, c := range cases {
		if got := OCRPages(c.chars); !reflect.DeepEqual(got, c.want) {
			t.Errorf("OCRPages(%v) = %v, want %v", c.chars, got, c.want)
		}
	}
}
