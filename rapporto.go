package main

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"image/png"
	"slices"
	"strconv"
	"strings"
	"time"
)

func pdfLogo() (string, error) {
	logo, err := png.Decode(bytes.NewReader(companyLogo))
	if err != nil {
		return "", err
	}
	bounds := logo.Bounds()
	var encoded bytes.Buffer
	compressor := zlib.NewWriter(&encoded)
	row := make([]byte, bounds.Dx()*3)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := logo.At(x, y).RGBA()
			at := (x - bounds.Min.X) * 3
			row[at], row[at+1], row[at+2] = byte((r+65535-a)>>8), byte((g+65535-a)>>8), byte((b+65535-a)>>8)
		}
		if _, err := compressor.Write(row); err != nil {
			return "", err
		}
	}
	if err := compressor.Close(); err != nil {
		return "", err
	}
	return fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n%s\nendstream",
		bounds.Dx(), bounds.Dy(), encoded.Len(), encoded.String()), nil
}

func pdfLabel(text string) string {
	var escaped strings.Builder
	for _, ch := range text {
		switch {
		case ch == '\\' || ch == '(' || ch == ')':
			escaped.WriteByte('\\')
			escaped.WriteRune(ch)
		case ch >= 32 && ch < 127:
			escaped.WriteRune(ch)
		case ch >= 160 && ch <= 255:
			fmt.Fprintf(&escaped, "\\%03o", ch)
		case ch == '’':
			escaped.WriteString(`\222`)
		case ch == '€':
			escaped.WriteString(`\200`)
		default:
			escaped.WriteByte('?')
		}
	}
	return escaped.String()
}

const (
	reportTop          = 654
	reportBottom       = 72
	reportSectionGap   = 10
	reportTableHeading = 42
	reportRowHeight    = 14
	reportCurveGap     = 5
	reportCurveStep    = 91
)

type reportSection struct {
	kind       string
	first      int
	results    []specimenResult
	curveSlots int
}

func (part reportSection) height() int {
	table := reportTableHeading + len(part.results)*reportRowHeight
	if part.curveSlots > 0 {
		return table + reportCurveGap + (part.curveSlots+1)/2*reportCurveStep
	}
	return table + 15
}

func (s seriesStore) reportPages() [][]reportSection {
	count := max(len(s.Tensile.Results), len(s.Tear.Results))
	var pages [][]reportSection
	for first := 0; first < count; {
		var page []reportSection
		end := first
		for end < count {
			sections := make([]reportSection, 0, 2)
			height := 0
			for _, part := range []testSeries{s.Tensile, s.Tear} {
				if first >= len(part.Results) {
					continue
				}
				results := part.Results[first:min(end+1, len(part.Results))]
				section := reportSection{kind: part.Kind, first: first, results: results}
				if slices.ContainsFunc(results, func(result specimenResult) bool { return len(result.Curve) > 0 }) {
					for _, result := range results {
						if !result.Skipped {
							section.curveSlots++
						}
					}
				}
				height += section.height()
				sections = append(sections, section)
			}
			if height+(len(sections)-1)*reportSectionGap > reportTop-reportBottom {
				break
			}
			page = sections
			end++
		}
		pages = append(pages, page)
		first = end
	}
	return pages
}

func (s seriesStore) jobPDF() ([]byte, error) {
	logo, err := pdfLogo()
	if err != nil {
		return nil, fmt.Errorf("logo del rapporto: %w", err)
	}
	pages := s.reportPages()
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>", "",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>", logo,
	}
	var pageRefs strings.Builder
	for page, sections := range pages {
		var content strings.Builder
		put := func(font, size, x, y int, text string) {
			fmt.Fprintf(&content, "BT /F%d %d Tf 1 0 0 1 %d %d Tm (%s) Tj ET\n", font, size, x, y, pdfLabel(text))
		}
		content.WriteString("q 76 0 0 61 42 763 cm /Logo Do Q\n0.06 0.40 0.37 rg\n")
		put(2, 11, 140, 793, "TAURUS SAGES  |  LLOYD LR5K")
		content.WriteString("0.09 0.16 0.20 rg\n")
		put(2, 22, 140, 763, "Rapporto di prova")
		date, _ := time.Parse("2006-01-02", s.Job.Date)
		put(1, 10, 42, 742, "Data prova  "+date.Format("02/01/2006"))
		put(1, 10, 335, 742, fmt.Sprintf("Provini per prova  %d", s.Job.Target))
		putField := func(y int, label, value string) {
			put(2, 10, 42, y, label)
			runes := []rune(value)
			firstLine := min(46, len(runes))
			put(1, 10, 110, y, string(runes[:firstLine]))
			if firstLine < len(runes) {
				put(1, 10, 110, y-13, string(runes[firstLine:]))
			}
		}
		materialLabel, supplierLabel := "Materiale", "Fornitore"
		if s.Job.PartControl != "" {
			materialLabel, supplierLabel = "Articolo", "Cliente"
		}
		putField(724, materialLabel, s.Job.Material)
		supplier := s.Job.Supplier
		if supplier == "" {
			supplier = "-"
		}
		putField(702, supplierLabel, supplier)
		putField(680, "Lotto", s.Job.Lot)
		top := reportTop
		for _, part := range sections {
			drawReportSection(&content, put, part, top)
			top -= part.height() + reportSectionGap
		}
		put(1, 9, 42, 61, "Forza (N) = misura acquisita.")
		put(1, 9, 42, 45, fmt.Sprintf("Pagina %d di %d", page+1, len(pages)))
		pageID := len(objects) + 1
		fmt.Fprintf(&pageRefs, "%d 0 R ", pageID)
		objects = append(objects,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> /XObject << /Logo 5 0 R >> >> /Contents %d 0 R >>", pageID+1),
			fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", content.Len(), content.String()))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", pageRefs.String(), len(pages))
	return assemblePDF(objects), nil
}

func drawReportSection(content *strings.Builder, put func(int, int, int, int, string), part reportSection, top int) {
	title := "Carico di rottura e allungamento"
	accent := "0.06 0.40 0.37"
	headers := []string{"Provino", "Forza (N)", "Rottura (N/mm²)", "Allungam. (%)", "Sezione (mm²)"}
	if part.kind == "tear" {
		title, accent = "Lacerazione", "0.13 0.24 0.42"
		headers = []string{"Provino", "Forza max (N)", "Resistenza (N/mm)", "Spessore (mm)", "Intervallo (s)"}
	}
	fmt.Fprintf(content, "%s rg 40 %d 515 22 re f\n1 1 1 rg\n", accent, top-22)
	put(2, 13, 50, top-16, title)
	tableTop := top - reportTableHeading
	fmt.Fprintf(content, "0.90 0.95 0.94 rg 40 %d 515 20 re f\n0.09 0.16 0.20 rg\n", tableTop)
	x := []int{50, 116, 226, 354, 465}
	for i, heading := range headers {
		put(2, 9, x[i], tableTop+7, heading)
	}
	for index, result := range part.results {
		y := tableTop - 10 - index*reportRowHeight
		if index%2 == 1 {
			fmt.Fprintf(content, "0.96 0.97 0.97 rg 40 %d 515 %d re f\n0.09 0.16 0.20 rg\n", y-4, reportRowHeight)
		}
		if result.Skipped {
			put(1, 9, x[0], y, fmt.Sprint(part.first+index+1))
			put(1, 9, x[2], y, specimenSkipped)
			continue
		}
		cells := []string{fmt.Sprint(part.first + index + 1), italianDecimal(result.Force, 2),
			italianDecimal(result.finalMetric(part.kind), 2), "Non misurato", italianDecimal(result.Area, 2)}
		if result.Extension != nil {
			cells[3] = italianDecimal(*result.Extension/result.Gauge*100, 2)
		}
		if part.kind == "tear" {
			cells[3], cells[4] = italianDecimal(result.Thickness, 2),
				italianDecimal(result.From, 2)+" - "+italianDecimal(result.To, 2)
		}
		for i, cell := range cells {
			put(1, 9, x[i], y, cell)
		}
	}
	tableBottom := tableTop - len(part.results)*reportRowHeight
	if part.curveSlots > 0 {
		slot := 0
		for index, result := range part.results {
			if result.Skipped {
				continue
			}
			left := 40 + (slot%2)*262
			curveTop := tableBottom - reportCurveGap - (slot/2)*reportCurveStep
			drawReportCurve(content, put, result, part.kind, part.first+index+1, left, curveTop, accent)
			slot++
		}
	} else {
		put(1, 9, 42, tableBottom-12, "Curve non disponibili per i provini di questa sezione.")
	}
}

func drawReportCurve(content *strings.Builder, put func(int, int, int, int, string), result specimenResult,
	kind string, number, left, top int, accent string) {
	const width, height = 251, 86
	fmt.Fprintf(content, "0.97 0.98 0.98 rg %d %d %d %d re f\n0.81 0.87 0.87 RG 0.5 w %d %d %d %d re S\n",
		left, top-height, width, height, left, top-height, width, height)
	fmt.Fprintf(content, "%s rg\n", accent)
	put(2, 10, left+9, top-15, fmt.Sprintf("Curva provino %d", number))
	content.WriteString("0.09 0.16 0.20 rg\n")
	if len(result.Curve) == 0 {
		put(1, 9, left+9, top-37, "Curva non disponibile")
		return
	}
	factor, unit := result.Area, "N/mm²"
	if kind == "tear" {
		factor, unit = result.Thickness, "N/mm"
	}
	label := func(v float64) string { return strings.Replace(strconv.FormatFloat(v, 'g', 4, 64), ".", ",", 1) }
	metric := result.finalMetric(kind)
	value := italianDecimal(metric, 2)
	if len(value) > 10 {
		value = label(metric)
	}
	put(1, 8, left+133, top-15, "Risultato "+value+" "+unit)
	loadForPlot := func(load float64) float64 { return load / factor }
	if result.Override != nil {
		// Match the plotted peak to the entered result, preserving the recorded samples.
		peak := 0.0
		for _, point := range result.Curve {
			peak = max(peak, point.Load)
		}
		if peak == 0 {
			peak = result.Force
		}
		loadForPlot = func(load float64) float64 {
			if metric == 0 {
				return 0
			}
			return load / peak * metric
		}
	}
	yMin, yMax := 0.0, 0.0
	for _, p := range result.Curve {
		load := loadForPlot(p.Load)
		yMin, yMax = min(yMin, load), max(yMax, load)
	}
	if !finiteNonnegative(yMax - yMin) {
		put(1, 9, left+9, top-37, "Scala della curva non disponibile")
		return
	}
	if yMin == yMax {
		yMax++
	}
	first := result.Curve[0].Seconds
	last := result.Curve[len(result.Curve)-1].Seconds
	duration := max(last-first, 0.001)
	x0, x1, y0, y1 := left+45, left+width-16, top-66, top-30
	fmt.Fprintf(content, "0.78 0.83 0.83 RG 0.6 w %d %d m %d %d l %d %d l S\n", x0, y1, x0, y0, x1, y0)
	put(1, 8, left+8, top-26, unit)
	put(1, 8, left+8, y1-11, label(yMax))
	put(1, 8, left+8, y0-1, label(yMin))
	put(1, 8, x0, y0-13, label(first))
	put(1, 8, x1-28, y0-13, label(last)+" s")
	fmt.Fprintf(content, "%s RG %s rg 1.2 w\n", accent, accent)
	for i, p := range result.Curve {
		x := float64(x0) + (p.Seconds-first)/duration*float64(x1-x0)
		y := float64(y0) + (loadForPlot(p.Load)-yMin)/(yMax-yMin)*float64(y1-y0)
		if len(result.Curve) == 1 {
			fmt.Fprintf(content, "%.2f %.2f 2 2 re f\n", x-1, y-1)
		} else if i == 0 {
			fmt.Fprintf(content, "%.2f %.2f m\n", x, y)
		} else {
			fmt.Fprintf(content, "%.2f %.2f l\n", x, y)
		}
	}
	if len(result.Curve) > 1 {
		content.WriteString("S\n")
	}
	content.WriteString("0.09 0.16 0.20 rg\n")
}
