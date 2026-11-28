package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

func (s *liveSession) registerSeriesRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /serie", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		current := s.series
		s.mu.Unlock()
		writeLocalJSON(w, current.withoutCurves())
	})
	mux.HandleFunc("POST /serie", func(w http.ResponseWriter, r *http.Request) {
		var change seriesChange
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&change); err != nil {
			http.Error(w, "Dati della serie non validi.", http.StatusBadRequest)
			return
		}
		if err := s.changeSeries(change); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /serie/importa", func(w http.ResponseWriter, r *http.Request) {
		imported, err := readSeriesCSV(http.MaxBytesReader(w, r.Body, 512*1024))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.seriesLocked() {
			http.Error(w, "Attendi la fine della prova.", http.StatusConflict)
			return
		}
		if err := s.updateSeries(imported, true); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, imported)
	})
	mux.HandleFunc("POST /serie/importa-provino", func(w http.ResponseWriter, r *http.Request) {
		result, err := readSpecimenCSV(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.seriesLocked() {
			http.Error(w, "Attendi la fine della prova.", http.StatusConflict)
			return
		}
		series := s.series.Tensile
		if err := s.series.requireTest("tensile"); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		for _, previous := range series.Results {
			// The earlier per-test CSV rounded force to eight decimal places.
			if previous.Date == result.Date && previous.Samples == result.Samples &&
				italianDecimal(previous.Force, 8) == italianDecimal(result.Force, 8) &&
				italianDecimal(previous.Area, 8) == italianDecimal(result.Area, 8) {
				http.Error(w, "Il provino è già presente nella serie.", http.StatusConflict)
				return
			}
		}
		if len(series.Results) >= series.Target {
			http.Error(w, "La serie di trazione è completa. Aumenta il numero di provini o crea una nuova serie.", http.StatusConflict)
			return
		}
		series.Results = append(slices.Clone(series.Results), result)
		if err := s.updateSeries(series, false); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, series)
	})
	mux.HandleFunc("GET /serie/{tipo}/{formato}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		current := s.series.find(r.PathValue("tipo"))
		var series testSeries
		if current != nil {
			series = *current
		}
		s.mu.Unlock()
		if len(series.Results) == 0 {
			http.NotFound(w, r)
			return
		}
		name := "LR5K-serie-trazione"
		if series.Kind == "tear" {
			name = "LR5K-serie-lacerazione"
		}
		switch r.PathValue("formato") {
		case "csv":
			var csvData bytes.Buffer
			if err := series.writeCSV(&csvData); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".csv"))
			w.Write(csvData.Bytes())
		case "pdf":
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".pdf"))
			w.Write(series.reportPDF())
		default:
			http.NotFound(w, r)
		}
	})
}

func (s testSeries) reportPDF() []byte {
	const rowsPerPage = 26
	pages := (len(s.Results) + rowsPerPage - 1) / rowsPerPage
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>",
	}
	var pageRefs strings.Builder
	for page := 0; page < pages; page++ {
		var content strings.Builder
		put := func(font int, size, x, y int, text string) {
			text = strings.NewReplacer("\\", "\\\\", "(", "\\(", ")", "\\)", "²", `\262`).Replace(text)
			fmt.Fprintf(&content, "BT /F%d %d Tf 1 0 0 1 %d %d Tm (%s) Tj ET\n", font, size, x, y, text)
		}
		content.WriteString("0.06 0.40 0.37 rg\n")
		put(2, 11, 42, 798, "TAURUS SAGES  |  LLOYD LR5K")
		title := "Carico di rottura e allungamento"
		if s.Kind == "tear" {
			title = "Prova di lacerazione"
		}
		content.WriteString("0.09 0.16 0.20 rg\n")
		put(2, 21, 42, 767, title)
		put(1, 10, 42, 744, fmt.Sprintf("Provini registrati %d su %d", len(s.Results), s.Target))
		if s.Kind == "tear" {
			put(1, 9, 42, 728, "Risultato = forza massima nell'intervallo / spessore")
		}
		content.WriteString("0.91 0.95 0.94 rg 40 681 515 34 re f\n0.09 0.16 0.20 rg\n")
		x := []int{46, 87, 205, 293, 382, 474}
		headers := []string{"Provino", "Data e ora", "Sezione (mm²)", "Carico (N)", "Rottura (N/mm²)", "Allungam. (%)"}
		if s.Kind == "tear" {
			headers = []string{"Provino", "Data e ora", "Spessore (mm)", "Forza max (N)", "Resistenza (N/mm)", "Intervallo (s)"}
		}
		for index, header := range headers {
			put(2, 8, x[index], 695, header)
		}
		first := page * rowsPerPage
		for index, result := range s.Results[first:min(first+rowsPerPage, len(s.Results))] {
			y := 666 - index*22
			if index%2 == 1 {
				fmt.Fprintf(&content, "0.96 0.97 0.97 rg 40 %d 515 22 re f\n0.09 0.16 0.20 rg\n", y-7)
			}
			stamp, _ := time.Parse(time.RFC3339, result.Date)
			if result.Skipped {
				put(1, 8, x[0], y, fmt.Sprint(first+index+1))
				put(1, 8, x[1], y, stamp.Format("02/01/2006 15:04"))
				put(1, 8, x[4], y, specimenSkipped)
				continue
			}
			cells := []string{fmt.Sprint(first + index + 1), stamp.Format("02/01/2006 15:04"),
				italianDecimal(result.Area, 2), italianDecimal(result.Force, 2),
				italianDecimal(result.finalMetric(s.Kind), 2), "Non misurato"}
			if result.Extension != nil {
				cells[5] = italianDecimal(*result.Extension/result.Gauge*100, 2)
			}
			if s.Kind == "tear" {
				cells[2] = italianDecimal(result.Thickness, 2)
				cells[4] = italianDecimal(result.finalMetric(s.Kind), 2)
				cells[5] = italianDecimal(result.From, 2) + " - " + italianDecimal(result.To, 2)
			}
			for field, cell := range cells {
				put(1, 8, x[field], y, cell)
			}
		}
		put(1, 9, 42, 54, fmt.Sprintf("Pagina %d di %d", page+1, pages))
		pageID := len(objects) + 1
		fmt.Fprintf(&pageRefs, "%d 0 R ", pageID)
		objects = append(objects,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>", pageID+1),
			fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", content.Len(), content.String()))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", pageRefs.String(), pages)
	return assemblePDF(objects)
}

func assemblePDF(objects []string) []byte {
	var output bytes.Buffer
	output.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for index, object := range objects {
		offsets[index] = output.Len()
		fmt.Fprintf(&output, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	xref := output.Len()
	fmt.Fprintf(&output, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&output, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&output, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return output.Bytes()
}
