package app

import (
	"bytes"
	"fmt"
	"strings"
)

// A minimal PDF writer: one or more A4 pages of Helvetica text lines and rules,
// enough for an invoice, with no dependency. Text is limited to printable
// ASCII (the standard fonts have no rupee sign, so amounts say "Rs.").

type pdfLine struct {
	x, y  float64
	size  float64
	bold  bool
	text  string
	rule  bool    // a horizontal line from x to x2 instead of text
	x2    float64 // end of a rule
	right bool    // text ends at x
}

type pdfDoc struct{ pages [][]pdfLine }

func pdfText(s string) string {
	s = strings.ReplaceAll(s, "₹", "Rs. ")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '(' || r == ')' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r >= 32 && r < 127:
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

// width estimates Helvetica text width in points (good enough to right-align numbers).
func width(s string, size float64, bold bool) float64 {
	if bold {
		return float64(len(s)) * size * 0.6
	}
	return float64(len(s)) * size * 0.52
}

func (d *pdfDoc) bytes() []byte {
	var objs []string
	add := func(s string) int { objs = append(objs, s); return len(objs) }
	catalog := add("") // filled below
	pagesObj := add("")
	font := add("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	bold := add("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	var kids []string
	for _, lines := range d.pages {
		var c bytes.Buffer
		for _, l := range lines {
			if l.rule {
				fmt.Fprintf(&c, "0.8 G %.1f %.1f m %.1f %.1f l S 0 G\n", l.x, l.y, l.x2, l.y)
				continue
			}
			f := "F1"
			if l.bold {
				f = "F2"
			}
			t := pdfText(l.text)
			x := l.x
			if l.right {
				x -= width(t, l.size, l.bold)
			}
			fmt.Fprintf(&c, "BT /%s %.1f Tf %.1f %.1f Td (%s) Tj ET\n", f, l.size, x, l.y, t)
		}
		content := add(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", c.Len(), c.String()))
		page := add(fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 %d 0 R /F2 %d 0 R >> >> /Contents %d 0 R >>", pagesObj, font, bold, content))
		kids = append(kids, fmt.Sprintf("%d 0 R", page))
	}
	objs[catalog-1] = fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", pagesObj)
	objs[pagesObj-1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids))
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, catalog, xref)
	return out.Bytes()
}
