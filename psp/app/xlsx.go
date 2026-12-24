package app

import (
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
)

// xlsxSheet writes a one-sheet .xlsx workbook (Office Open XML) with no dependency:
// a header row in bold, then rows of text or numbers. Numbers are written as
// numbers so a spreadsheet can add them up.
func xlsxSheet(name string, header []string, rows [][]any) ([]byte, error) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	put := func(path, body string) error {
		w, err := z.Create(path)
		if err != nil {
			return err
		}
		_, err = w.Write([]byte(body))
		return err
	}
	esc := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			switch {
			case r == '&':
				b.WriteString("&amp;")
			case r == '<':
				b.WriteString("&lt;")
			case r == '>':
				b.WriteString("&gt;")
			case r == '"':
				b.WriteString("&quot;")
			case r < 0x20 && r != '\t' && r != '\n' && r != '\r':
				// not allowed in XML 1.0
			default:
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	col := func(i int) string {
		s := ""
		for i++; i > 0; i = (i - 1) / 26 {
			s = string(rune('A'+(i-1)%26)) + s
		}
		return s
	}
	var sheet strings.Builder
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	writeRow := func(r int, cells []any, style string) {
		fmt.Fprintf(&sheet, `<row r="%d">`, r)
		for i, c := range cells {
			ref := fmt.Sprintf("%s%d", col(i), r)
			switch v := c.(type) {
			case int64:
				fmt.Fprintf(&sheet, `<c r="%s"%s><v>%d</v></c>`, ref, style, v)
			case float64:
				fmt.Fprintf(&sheet, `<c r="%s"%s><v>%.2f</v></c>`, ref, style, v)
			default:
				fmt.Fprintf(&sheet, `<c r="%s" t="inlineStr"%s><is><t>%s</t></is></c>`, ref, style, esc(fmt.Sprint(v)))
			}
		}
		sheet.WriteString(`</row>`)
	}
	hdr := make([]any, len(header))
	for i, h := range header {
		hdr[i] = h
	}
	writeRow(1, hdr, ` s="1"`)
	for i, r := range rows {
		writeRow(i+2, r, "")
	}
	sheet.WriteString(`</sheetData></worksheet>`)
	files := []struct{ path, body string }{
		{"[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`},
		{"xl/workbook.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="` + esc(name) + `" sheetId="1" r:id="rId1"/></sheets></workbook>`},
		{"xl/_rels/workbook.xml.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`},
		{"xl/styles.xml", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><fonts count="2"><font/><font><b/></font></fonts><fills count="1"><fill/></fills><borders count="1"><border/></borders><cellStyleXfs count="1"><xf/></cellStyleXfs><cellXfs count="2"><xf/><xf fontId="1" applyFont="1"/></cellXfs></styleSheet>`},
		{"xl/worksheets/sheet1.xml", sheet.String()},
	}
	for _, f := range files {
		if err := put(f.path, f.body); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
