package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxSpecimens = 1000

type specimenResult struct {
	Date      string      `json:"date"`
	Skipped   bool        `json:"skipped,omitempty"`
	Force     float64     `json:"force,omitempty"`
	Override  *float64    `json:"override,omitempty"`
	Area      float64     `json:"area,omitempty"`
	Gauge     float64     `json:"gauge,omitempty"`
	Extension *float64    `json:"extension,omitempty"`
	Thickness float64     `json:"thickness,omitempty"`
	From      float64     `json:"from,omitempty"`
	To        float64     `json:"to,omitempty"`
	Samples   int         `json:"samples,omitempty"`
	Curve     []livePoint `json:"curve,omitempty"`
}

type testSeries struct {
	Kind    string           `json:"kind"`
	Target  int              `json:"target"`
	Results []specimenResult `json:"results"`
}

type seriesStore struct {
	Tensile testSeries `json:"tensile"`
	Tear    testSeries `json:"tear"`
	Job     *testJob   `json:"job,omitempty"`
}

func (s seriesStore) withoutCurves() seriesStore {
	for _, series := range []*testSeries{&s.Tensile, &s.Tear} {
		series.Results = slices.Clone(series.Results)
		for i := range series.Results {
			series.Results[i].Curve = nil
		}
	}
	return s
}

func newSeries(kind string) testSeries {
	return testSeries{Kind: kind, Target: 1, Results: []specimenResult{}}
}

func loadSeries(directory string) (seriesStore, error) {
	store := seriesStore{Tensile: newSeries("tensile"), Tear: newSeries("tear")}
	data, err := os.ReadFile(filepath.Join(directory, "serie.json"))
	if os.IsNotExist(err) {
		return store, nil
	}
	if err != nil {
		return store, err
	}
	err = json.Unmarshal(data, &store)
	if err != nil || store.Tensile.Kind != "tensile" || store.Tear.Kind != "tear" ||
		!store.Tensile.valid() || !store.Tear.valid() || !store.validJob() {
		return store, fmt.Errorf("archivio delle serie non valido")
	}
	return store, nil
}

func (s *seriesStore) find(kind string) *testSeries {
	switch kind {
	case "tensile":
		return &s.Tensile
	case "tear":
		return &s.Tear
	}
	return nil
}

func validTarget(target int) bool {
	return target >= 1 && target <= maxSpecimens
}

func finitePositive(value float64) bool {
	return value > 0 && !math.IsInf(value, 0)
}

func finiteNonnegative(value float64) bool {
	return value >= 0 && !math.IsInf(value, 0)
}

func (r specimenResult) valid(kind string) bool {
	if _, err := time.Parse(time.RFC3339, r.Date); err != nil {
		return false
	}
	if r.Skipped {
		return r.Force == 0 && r.Override == nil && r.Area == 0 && r.Gauge == 0 && r.Extension == nil &&
			r.Thickness == 0 && r.From == 0 && r.To == 0 && r.Samples == 0 && len(r.Curve) == 0
	}
	if r.Samples < 1 || !finitePositive(r.Force) ||
		(r.Override != nil && !finiteNonnegative(*r.Override)) || !validReportCurve(r.Curve) {
		return false
	}
	if kind == "tear" {
		return finitePositive(r.Thickness) && finitePositive(r.Force/r.Thickness) &&
			finiteNonnegative(r.From) && finiteNonnegative(r.To) && r.From <= r.To &&
			r.Area == 0 && r.Gauge == 0 && r.Extension == nil
	}
	return finitePositive(r.Area) && finitePositive(r.Force/r.Area) && finiteNonnegative(r.Gauge) &&
		(r.Extension == nil || (finitePositive(r.Gauge) && finiteNonnegative(*r.Extension) &&
			finiteNonnegative(*r.Extension/r.Gauge*100))) &&
		r.Thickness == 0 && r.From == 0 && r.To == 0
}

func (r specimenResult) measuredMetric(kind string) float64 {
	if kind == "tear" {
		return r.Force / r.Thickness
	}
	return r.Force / r.Area
}

func (r specimenResult) finalMetric(kind string) float64 {
	if r.Override != nil {
		return *r.Override
	}
	return r.measuredMetric(kind)
}

func (s testSeries) valid() bool {
	if (s.Kind != "tensile" && s.Kind != "tear") || !validTarget(s.Target) || s.Results == nil || len(s.Results) > s.Target {
		return false
	}
	for _, result := range s.Results {
		if !result.valid(s.Kind) {
			return false
		}
	}
	return true
}

func writeSeriesFile(dir, filename string, value any) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, "serie-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(value)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(dir, filename))
}

// Caller holds the session mutex. Publish the change only after saving it.
func (s *liveSession) updateSeries(replacement testSeries, archive bool) error {
	if !replacement.valid() {
		return fmt.Errorf("dati della serie non validi")
	}
	store := s.series
	previous := store.find(replacement.Kind)
	if archive && len(previous.Results) > 0 {
		name := fmt.Sprintf("%s-%s.json", previous.Kind, time.Now().Format("20060102-150405.000000000"))
		if err := writeSeriesFile(filepath.Join(s.cache, "serie-precedenti"), name, previous); err != nil {
			return err
		}
	}
	*previous = replacement
	return s.commitSeries(store)
}

func (s *liveSession) commitSeries(store seriesStore) error {
	if !store.validJob() {
		return fmt.Errorf("le serie non rispettano la sequenza della scheda")
	}
	if err := writeSeriesFile(s.cache, "serie.json", store); err != nil {
		return err
	}
	s.series = store
	s.seriesRevision++
	return nil
}

type seriesChange struct {
	Action    string      `json:"action"`
	Kind      string      `json:"kind"`
	Target    int         `json:"target"`
	Index     int         `json:"index"`
	Gauge     float64     `json:"gauge"`
	Extension *float64    `json:"extension"`
	Override  *float64    `json:"override"`
	Thickness float64     `json:"thickness"`
	From      float64     `json:"from"`
	To        float64     `json:"to"`
	Force     float64     `json:"force"`
	Samples   int         `json:"samples"`
	Curve     []livePoint `json:"curve,omitempty"`
}

func (s *liveSession) changeSeries(change seriesChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.series.find(change.Kind)
	if current == nil {
		return fmt.Errorf("tipo di prova non valido")
	}
	if s.seriesLocked() {
		return fmt.Errorf("attendi la fine della prova")
	}
	next := *current
	switch change.Action {
	case "configure":
		if s.series.Job != nil {
			return fmt.Errorf("imposta il numero di provini nella scheda")
		}
		if change.Target < len(next.Results) {
			return fmt.Errorf("il numero previsto non può essere inferiore ai provini già registrati")
		}
		next.Target = change.Target
	case "new":
		if s.series.Job != nil {
			return fmt.Errorf("usa Nuova prova per avviare un altro lotto")
		}
		next = newSeries(change.Kind)
		next.Target = change.Target
	case "elongation":
		if change.Kind != "tensile" || change.Index < 1 || change.Index > len(next.Results) || next.Results[change.Index-1].Skipped {
			return fmt.Errorf("scegli un provino della serie")
		}
		next.Results = slices.Clone(next.Results)
		row := &next.Results[change.Index-1]
		row.Gauge, row.Extension = change.Gauge, change.Extension
	case "review":
		if change.Index < 1 || change.Index > len(next.Results) || next.Results[change.Index-1].Skipped {
			return fmt.Errorf("scegli un provino della serie")
		}
		next.Results = slices.Clone(next.Results)
		row := &next.Results[change.Index-1]
		row.Override = change.Override
		if change.Kind == "tensile" {
			row.Gauge, row.Extension = change.Gauge, change.Extension
		} else {
			row.Thickness = change.Thickness
		}
	case "skip":
		if s.series.Job == nil {
			return fmt.Errorf("predisponi una scheda prima di saltare il provino")
		}
		if err := s.series.requireTest(change.Kind); err != nil {
			return err
		}
		if change.Index != len(next.Results)+1 || len(next.Results) >= next.Target {
			return fmt.Errorf("il provino non è più quello previsto")
		}
		if s.done != nil && (s.status.Phase != "manual" || s.status.Movement != "ready") {
			return fmt.Errorf("attendi che la traversa sia ferma")
		}
		next.Results = append(slices.Clone(next.Results), specimenResult{Date: time.Now().Format(time.RFC3339), Skipped: true})
	case "tear":
		if err := s.series.requireTest("tear"); err != nil {
			return err
		}
		if change.Kind != "tear" || len(next.Results) >= next.Target {
			return fmt.Errorf("la serie di lacerazione è completa")
		}
		result := specimenResult{Date: time.Now().Format(time.RFC3339), Force: change.Force, Thickness: change.Thickness,
			From: change.From, To: change.To, Samples: change.Samples, Curve: change.Curve}
		next.Results = append(slices.Clone(next.Results), result)
	default:
		return fmt.Errorf("azione sulla serie non valida")
	}
	return s.updateSeries(next, change.Action == "new")
}

// Caller holds the session mutex.
func (s *liveSession) seriesLocked() bool {
	return s.done != nil && !s.status.Manual
}

var tensileResultCSVHeader = []string{"data_ora_avvio", "prova", "velocita_mm_min", "sezione_mm2",
	"carico_rottura_N", "sforzo_rottura_N_mm2", "campioni"}
var tensileExtensionCSVHeader = []string{"lunghezza_iniziale_mm", "allungamento_mm", "allungamento_percento"}

func readSpecimenCSV(source io.Reader) (specimenResult, error) {
	reader := csv.NewReader(source)
	reader.Comma = ';'
	header, err := reader.Read()
	if err != nil || len(header) < len(tensileResultCSVHeader) {
		return specimenResult{}, fmt.Errorf("CSV del singolo provino non riconosciuto")
	}
	header[0] = strings.TrimPrefix(header[0], "\uFEFF")
	fieldCount := len(tensileResultCSVHeader)
	hasExtension := slices.Equal(header[fieldCount:], tensileExtensionCSVHeader)
	if !slices.Equal(header[:fieldCount], tensileResultCSVHeader) || (len(header) != fieldCount && !hasExtension) {
		return specimenResult{}, fmt.Errorf("intestazione del risultato LR5K non riconosciuta")
	}
	row, err := reader.Read()
	if err != nil || row[1] != "Trazione" {
		return specimenResult{}, fmt.Errorf("risultato di trazione non valido")
	}
	area, areaErr := strconv.ParseFloat(strings.ReplaceAll(row[3], ",", "."), 64)
	force, forceErr := strconv.ParseFloat(strings.ReplaceAll(row[4], ",", "."), 64)
	samples, sampleErr := strconv.Atoi(row[6])
	result := specimenResult{Date: row[0], Area: area, Force: force, Samples: samples}
	if hasExtension {
		gauge, gaugeErr := strconv.ParseFloat(strings.ReplaceAll(row[fieldCount], ",", "."), 64)
		extension, extensionErr := strconv.ParseFloat(strings.ReplaceAll(row[fieldCount+1], ",", "."), 64)
		if gaugeErr != nil || extensionErr != nil {
			return specimenResult{}, fmt.Errorf("allungamento del singolo provino non valido")
		}
		result.Gauge, result.Extension = gauge, &extension
	}
	if _, tailErr := reader.Read(); tailErr != io.EOF || areaErr != nil || forceErr != nil || sampleErr != nil || !result.valid("tensile") {
		return specimenResult{}, fmt.Errorf("dati del singolo provino non validi")
	}
	return result, nil
}

var seriesCSVHeader = []string{
	"tipo_prova", "provini_previsti", "provino", "data_ora", "forza_N", "sezione_mm2",
	"sforzo_rottura_N_mm2", "lunghezza_iniziale_mm", "allungamento_mm", "allungamento_percento",
	"spessore_mm", "resistenza_lacerazione_N_mm", "da_s", "a_s", "campioni",
}

const (
	curveCSVHeader  = "curva_tempo_s_carico_N"
	statusCSVHeader = "stato_prova"
	specimenSkipped = "Saltata"
)

func (s testSeries) hasSkipped() bool {
	return slices.ContainsFunc(s.Results, func(result specimenResult) bool { return result.Skipped })
}

func specimenCSVHeader(includeCurve, includeStatus bool) []string {
	header := slices.Clone(seriesCSVHeader)
	if includeCurve {
		header = append(header, curveCSVHeader)
	}
	if includeStatus {
		header = append(header, statusCSVHeader)
	}
	return header
}

func specimenCSVColumns(header []string) (hasCurve, hasStatus, valid bool) {
	if len(header) < len(seriesCSVHeader) || !slices.Equal(header[:len(seriesCSVHeader)], seriesCSVHeader) {
		return false, false, false
	}
	extra := header[len(seriesCSVHeader):]
	if len(extra) > 0 && extra[0] == curveCSVHeader {
		hasCurve = true
		extra = extra[1:]
	}
	hasStatus = len(extra) == 1 && extra[0] == statusCSVHeader
	return hasCurve, hasStatus, len(extra) == 0 || hasStatus
}

func (s testSeries) writeCSV(destination io.Writer) error {
	if _, err := io.WriteString(destination, "\uFEFF"); err != nil {
		return err
	}
	writer := csv.NewWriter(destination)
	writer.Comma = ';'
	withStatus := s.hasSkipped()
	if err := writer.Write(specimenCSVHeader(false, withStatus)); err != nil {
		return err
	}
	if err := s.writeCSVRows(writer, nil, false, withStatus); err != nil {
		return err
	}
	writer.Flush()
	return writer.Error()
}

func (s testSeries) writeCSVRows(writer *csv.Writer, prefix []string, includeCurve, includeStatus bool) error {
	decimal := func(n float64) string {
		return strings.Replace(strconv.FormatFloat(n, 'g', -1, 64), ".", ",", 1)
	}
	for index, r := range s.Results {
		row := make([]string, len(seriesCSVHeader))
		row[0], row[1], row[2] = s.Kind, strconv.Itoa(s.Target), strconv.Itoa(index+1)
		row[3] = r.Date
		if !r.Skipped {
			row[4], row[14] = decimal(r.Force), strconv.Itoa(r.Samples)
			if s.Kind == "tensile" {
				row[5], row[6] = decimal(r.Area), decimal(r.finalMetric(s.Kind))
				if r.Gauge > 0 {
					row[7] = decimal(r.Gauge)
				}
				if r.Extension != nil {
					row[8], row[9] = decimal(*r.Extension), decimal(*r.Extension/r.Gauge*100)
				}
			} else {
				row[10], row[11], row[12], row[13] = decimal(r.Thickness), decimal(r.finalMetric(s.Kind)), decimal(r.From), decimal(r.To)
			}
		}
		if includeCurve {
			var curve string
			if len(r.Curve) > 0 {
				data, err := json.Marshal(r.Curve)
				if err != nil {
					return err
				}
				curve = string(data)
			}
			row = append(row, curve)
		}
		if includeStatus {
			status := "Eseguita"
			if r.Skipped {
				status = specimenSkipped
			}
			row = append(row, status)
		}
		if err := writer.Write(append(prefix[:len(prefix):len(prefix)], row...)); err != nil {
			return err
		}
	}
	return nil
}

func readSeriesCSV(source io.Reader) (testSeries, error) {
	reader := csv.NewReader(source)
	reader.Comma = ';'
	header, err := reader.Read()
	if err != nil || len(header) < len(seriesCSVHeader) {
		return testSeries{}, fmt.Errorf("seleziona un CSV esportato dalla funzione Serie di prove")
	}
	header[0] = strings.TrimPrefix(header[0], "\uFEFF")
	hasCurve, hasStatus, valid := specimenCSVColumns(header)
	if !valid {
		return testSeries{}, fmt.Errorf("intestazione del CSV serie non riconosciuta")
	}
	var series testSeries
	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		line := len(series.Results) + 1
		if err != nil || line > maxSpecimens {
			return testSeries{}, fmt.Errorf("riga del provino %d non valida", line)
		}
		target, targetErr := strconv.Atoi(row[1])
		number, numberErr := strconv.Atoi(row[2])
		if line == 1 {
			series = testSeries{Kind: row[0], Target: target}
		}
		if targetErr != nil || numberErr != nil || !validTarget(target) ||
			target != series.Target || number != line || line > target || row[0] != series.Kind {
			return testSeries{}, fmt.Errorf("indice o serie non coerenti al provino %d", line)
		}
		if hasStatus {
			switch row[len(row)-1] {
			case specimenSkipped:
				if slices.ContainsFunc(row[4:len(row)-1], func(cell string) bool { return cell != "" }) {
					return testSeries{}, fmt.Errorf("il provino saltato %d contiene misure", line)
				}
				series.Results = append(series.Results, specimenResult{Date: row[3], Skipped: true})
				continue
			case "Eseguita", "":
			default:
				return testSeries{}, fmt.Errorf("stato non valido al provino %d", line)
			}
		}
		samples, sampleErr := strconv.Atoi(row[14])
		if sampleErr != nil {
			return testSeries{}, fmt.Errorf("numero di campioni non valido al provino %d", line)
		}
		fields := make(map[int]float64)
		for _, column := range []int{4, 5, 7, 8, 10, 12, 13} {
			if row[column] == "" {
				continue
			}
			value, err := strconv.ParseFloat(strings.ReplaceAll(row[column], ",", "."), 64)
			if err != nil || !finiteNonnegative(value) {
				return testSeries{}, fmt.Errorf("valore numerico non valido al provino %d", line)
			}
			fields[column] = value
		}
		result := specimenResult{Date: row[3], Force: fields[4], Area: fields[5], Gauge: fields[7], Thickness: fields[10],
			From: fields[12], To: fields[13], Samples: samples}
		if hasCurve && row[len(seriesCSVHeader)] != "" {
			if err := json.Unmarshal([]byte(row[len(seriesCSVHeader)]), &result.Curve); err != nil || !validReportCurve(result.Curve) {
				return testSeries{}, fmt.Errorf("curva non valida al provino %d", line)
			}
		}
		if extension, exists := fields[8]; exists {
			result.Extension = &extension
		}
		metricColumn := 6
		if series.Kind == "tear" {
			metricColumn = 11
		}
		if row[metricColumn] != "" {
			metric, err := strconv.ParseFloat(strings.ReplaceAll(row[metricColumn], ",", "."), 64)
			if err != nil || !finiteNonnegative(metric) {
				return testSeries{}, fmt.Errorf("risultato non valido al provino %d", line)
			}
			if math.Abs(metric-result.measuredMetric(series.Kind)) > 1e-7 {
				result.Override = &metric
			}
		}
		series.Results = append(series.Results, result)
	}
	if len(series.Results) == 0 || !series.valid() {
		return testSeries{}, fmt.Errorf("il CSV non contiene una serie valida")
	}
	return series, nil
}
