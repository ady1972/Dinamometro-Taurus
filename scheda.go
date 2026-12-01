package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type testJob struct {
	Date        string `json:"date"`
	Material    string `json:"material"`
	Supplier    string `json:"supplier,omitempty"`
	Lot         string `json:"lot"`
	PartControl string `json:"partControl,omitempty"`
	Target      int    `json:"target"`
	Tensile     bool   `json:"tensile"`
	Tear        bool   `json:"tear"`
}

func validPartControl(value string) bool {
	return value == "" || value == "Controllo produzione" || value == "Controllo finale"
}

func (j testJob) valid() bool {
	if _, err := time.Parse("2006-01-02", j.Date); err != nil || !validTarget(j.Target) || (!j.Tensile && !j.Tear) || !validPartControl(j.PartControl) {
		return false
	}
	if strings.TrimSpace(j.Material) == "" || strings.TrimSpace(j.Lot) == "" {
		return false
	}
	for _, field := range []string{j.Material, j.Supplier, j.Lot} {
		if utf8.RuneCountInString(field) > 80 || strings.ContainsFunc(field, unicode.IsControl) {
			return false
		}
	}
	return true
}

func (s seriesStore) validJob() bool {
	j := s.Job
	if j == nil {
		return true
	}
	tensile, tear := len(s.Tensile.Results), len(s.Tear.Results)
	return j.valid() && s.Tensile.Target == j.Target && s.Tear.Target == j.Target &&
		(j.Tensile || tensile == 0) && (j.Tear || tear == 0) &&
		(tear == 0 || !j.Tensile || tensile == j.Target)
}

func (s seriesStore) nextTest() string {
	if j := s.Job; j != nil {
		if j.Tensile && len(s.Tensile.Results) < j.Target {
			return "tensile"
		}
		if j.Tear && len(s.Tear.Results) < j.Target {
			return "tear"
		}
	}
	return ""
}

func (s seriesStore) requireTest(kind string) error {
	if s.Job == nil || s.nextTest() == kind {
		return nil
	}
	switch s.nextTest() {
	case "tensile":
		return fmt.Errorf("completa prima i provini del carico di rottura")
	case "tear":
		return fmt.Errorf("passa alla prova di lacerazione")
	default:
		return fmt.Errorf("scheda completata")
	}
}

func (s *liveSession) archiveJob() error {
	if s.series.Job == nil && len(s.series.Tensile.Results)+len(s.series.Tear.Results) == 0 {
		return nil
	}
	name := "scheda-" + time.Now().Format("20060102-150405.000000000") + ".json"
	return writeSeriesFile(filepath.Join(s.cache, "serie-precedenti"), name, s.series)
}

// Caller holds the session mutex and has verified that acquisition is idle.
func (s *liveSession) resetLatestResults() {
	s.file, s.resultFile, s.tearFile = "", "", ""
	s.tearCurve = reportCurve{}
	s.status.Filename, s.status.ResultFilename, s.status.TearFilename = "", "", ""
	s.status.Count, s.status.Peak, s.status.BreakLoad, s.status.Points = 0, 0, nil, nil
	s.status.ExtensionPort, s.status.ExtensionNotice = "", ""
	s.status.InternalExtension = false
	s.status.ExtensionNow, s.status.ExtensionBreak = nil, nil
	s.status.Gauge = 0
	s.status.TearPhase, s.status.TearError = "", ""
	s.status.TearCount, s.status.TearPeak, s.status.TearThickness = 0, 0, 0
	s.status.TearSaved, s.status.TearAuto = false, false
	s.status.Error, s.status.ReturnState = "", ""
}

// Caller holds the session mutex or is initializing the desktop session.
func (s *liveSession) startNewJob() error {
	if err := s.archiveJob(); err != nil {
		return err
	}
	if err := s.commitSeries(seriesStore{Tensile: newSeries("tensile"), Tear: newSeries("tear")}); err != nil {
		return err
	}
	s.resetLatestResults()
	return nil
}

func (s *liveSession) configureJob(job testJob) error {
	job.Material = strings.TrimSpace(job.Material)
	job.Supplier = strings.TrimSpace(job.Supplier)
	job.Lot = strings.TrimSpace(job.Lot)
	if !validPartControl(job.PartControl) {
		return fmt.Errorf("scegli Controllo produzione o Controllo finale")
	}
	if !job.valid() {
		return fmt.Errorf("compila data, materiale e lotto, indica i provini e scegli le prove")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seriesLocked() {
		return fmt.Errorf("attendi la fine della prova")
	}
	next := s.series
	if next.Job == nil {
		if err := s.archiveJob(); err != nil {
			return err
		}
		next.Tensile, next.Tear = newSeries("tensile"), newSeries("tear")
	} else if len(next.Tensile.Results)+len(next.Tear.Results) > 0 &&
		(next.Job.Target != job.Target || next.Job.Tensile != job.Tensile || next.Job.Tear != job.Tear) {
		return fmt.Errorf("per cambiare numero o tipo di prove dopo il primo risultato, usa Nuova prova")
	}
	if next.Job != nil && *next.Job == job {
		return nil
	}
	next.Job = &job
	next.Tensile.Target, next.Tear.Target = job.Target, job.Target
	return s.commitSeries(next)
}

var (
	jobCSVPrefix       = []string{"data_scheda", "materiale", "fornitore", "lotto", "carico_di_rottura", "lacerazione"}
	legacyJobCSVPrefix = []string{"data_scheda", "materiale", "lotto", "carico_di_rottura", "lacerazione"}
)

const (
	maxJobCSVBytes       = 32 << 20
	partControlCSVHeader = "controlli_su_particolari"
)

func csvText(value string) string {
	if value != "" && strings.ContainsRune("=+-@'", rune(value[0])) {
		return "'" + value
	}
	return value
}

func restoreCSVText(value string) string {
	if len(value) > 1 && value[0] == '\'' && strings.ContainsRune("=+-@'", rune(value[1])) {
		return value[1:]
	}
	return value
}

func (s seriesStore) writeJobCSV(output io.Writer) error {
	if _, err := io.WriteString(output, "\uFEFF"); err != nil {
		return err
	}
	w := csv.NewWriter(output)
	w.Comma = ';'
	withStatus := s.Tensile.hasSkipped() || s.Tear.hasSkipped()
	j := s.Job
	prefix := []string{j.Date, csvText(j.Material), csvText(j.Supplier), csvText(j.Lot), strconv.FormatBool(j.Tensile), strconv.FormatBool(j.Tear)}
	header := slices.Clone(jobCSVPrefix)
	if j.PartControl != "" {
		header = append(header, partControlCSVHeader)
		prefix = append(prefix, j.PartControl)
	}
	if err := w.Write(append(header, specimenCSVHeader(true, withStatus)...)); err != nil {
		return err
	}
	for _, series := range []testSeries{s.Tensile, s.Tear} {
		if err := series.writeCSVRows(w, prefix, true, withStatus); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func readJobCSV(source io.Reader) (seriesStore, error) {
	r := csv.NewReader(source)
	r.Comma = ';'
	header, err := r.Read()
	if err != nil || len(header) < len(legacyJobCSVPrefix)+len(seriesCSVHeader) {
		return seriesStore{}, fmt.Errorf("intestazione del CSV scheda non riconosciuta")
	}
	header[0] = strings.TrimPrefix(header[0], "\uFEFF")
	prefix := legacyJobCSVPrefix
	if slices.Equal(header[:len(jobCSVPrefix)], jobCSVPrefix) {
		prefix = jobCSVPrefix
	} else if !slices.Equal(header[:len(legacyJobCSVPrefix)], legacyJobCSVPrefix) {
		return seriesStore{}, fmt.Errorf("intestazione del CSV scheda non riconosciuta")
	}
	payloadStart := len(prefix)
	hasPartControl := header[payloadStart] == partControlCSVHeader
	if hasPartControl {
		payloadStart++
	}
	payloadHeader := header[payloadStart:]
	if _, _, valid := specimenCSVColumns(payloadHeader); !valid {
		return seriesStore{}, fmt.Errorf("colonne provino del CSV scheda non riconosciute")
	}
	var job *testJob
	var tensileCSV, tearCSV bytes.Buffer
	tensileWriter, tearWriter := csv.NewWriter(&tensileCSV), csv.NewWriter(&tearCSV)
	for _, w := range []*csv.Writer{tensileWriter, tearWriter} {
		w.Comma = ';'
		if err := w.Write(payloadHeader); err != nil {
			return seriesStore{}, err
		}
	}
	for i := 0; ; i++ {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil || i >= 2*maxSpecimens {
			return seriesStore{}, fmt.Errorf("riga %d del CSV scheda non valida", i+2)
		}
		part := row[payloadStart:]
		tensile, tensileErr := strconv.ParseBool(row[len(prefix)-2])
		tear, tearErr := strconv.ParseBool(row[len(prefix)-1])
		target, targetErr := strconv.Atoi(part[1])
		next := testJob{Date: row[0], Material: restoreCSVText(row[1]), Lot: restoreCSVText(row[len(prefix)-3]),
			Target: target, Tensile: tensile, Tear: tear}
		if len(prefix) == len(jobCSVPrefix) {
			next.Supplier = restoreCSVText(row[2])
		}
		if hasPartControl {
			next.PartControl = row[len(prefix)]
		}
		if tensileErr != nil || tearErr != nil || targetErr != nil || !next.valid() || (job != nil && next != *job) {
			return seriesStore{}, fmt.Errorf("dati della scheda non coerenti alla riga %d", i+2)
		}
		job = &next
		w := tensileWriter
		switch part[0] {
		case "tensile":
		case "tear":
			w = tearWriter
		default:
			return seriesStore{}, fmt.Errorf("tipo di prova non valido alla riga %d", i+2)
		}
		if err := w.Write(part); err != nil {
			return seriesStore{}, err
		}
	}
	if job == nil {
		return seriesStore{}, fmt.Errorf("il CSV non contiene provini")
	}
	store := seriesStore{Job: job, Tensile: newSeries("tensile"), Tear: newSeries("tear")}
	for _, part := range []struct {
		enabled bool
		series  *testSeries
		data    *bytes.Buffer
		writer  *csv.Writer
	}{{job.Tensile, &store.Tensile, &tensileCSV, tensileWriter}, {job.Tear, &store.Tear, &tearCSV, tearWriter}} {
		part.writer.Flush()
		if err := part.writer.Error(); err != nil {
			return seriesStore{}, err
		}
		part.series.Target = job.Target
		if part.enabled {
			series, err := readSeriesCSV(part.data)
			if err != nil || series.Kind != part.series.Kind {
				return seriesStore{}, fmt.Errorf("provini della scheda non validi")
			}
			*part.series = series
		} else if bytes.Count(part.data.Bytes(), []byte{'\n'}) != 1 {
			return seriesStore{}, fmt.Errorf("il CSV contiene risultati di una prova non selezionata")
		}
	}
	if !store.validJob() || store.nextTest() != "" {
		return seriesStore{}, fmt.Errorf("la scheda importata è incompleta")
	}
	return store, nil
}

type exportSettings struct {
	Folder              string  `json:"folder"`
	SensorGaugeOffsetMM float64 `json:"sensorGaugeOffsetMM"`
}

func readExportSettings(cache string) (exportSettings, error) {
	settings := exportSettings{SensorGaugeOffsetMM: defaultSensorGaugeOffsetMM}
	data, err := os.ReadFile(filepath.Join(cache, "impostazioni.json"))
	if os.IsNotExist(err) {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return settings, homeErr
		}
		settings.Folder = filepath.Join(home, "Documents", "Rapporti LR5K")
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return settings, err
	}
	if !finiteNonnegative(settings.SensorGaugeOffsetMM) {
		return settings, fmt.Errorf("correzione del sensore non valida")
	}
	return settings, nil
}

func (s *liveSession) registerJobRoutes(mux *http.ServeMux, pickFolder func(string) (string, error), pickArchive func(string, string) (string, error), openPDF func(string) error) {
	var folderDialogMutex sync.Mutex
	mux.HandleFunc("POST /scheda", func(w http.ResponseWriter, r *http.Request) {
		var request testJob
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
			http.Error(w, "Dati della scheda non validi.", http.StatusBadRequest)
			return
		}
		if err := s.configureJob(request); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /scheda/importa", func(w http.ResponseWriter, r *http.Request) {
		store, err := readJobCSV(http.MaxBytesReader(w, r.Body, maxJobCSVBytes))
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
		if err := s.archiveJob(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := s.commitSeries(store); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.resetLatestResults()
		writeLocalJSON(w, store.withoutCurves())
	})
	mux.HandleFunc("POST /scheda/nuova", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.seriesLocked() {
			http.Error(w, "Attendi la fine della prova.", http.StatusConflict)
			return
		}
		if err := s.startNewJob(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, s.series)
	})
	mux.HandleFunc("GET /impostazioni", func(w http.ResponseWriter, _ *http.Request) {
		s.settingsMu.Lock()
		settings, err := readExportSettings(s.cache)
		s.settingsMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, settings)
	})
	mux.HandleFunc("POST /impostazioni", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Folder              string   `json:"folder"`
			SensorGaugeOffsetMM *float64 `json:"sensorGaugeOffsetMM"`
			Choose              bool     `json:"choose"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&request); err != nil {
			http.Error(w, "Impostazioni non valide.", http.StatusBadRequest)
			return
		}
		folder := strings.TrimSpace(request.Folder)
		if request.Choose {
			if pickFolder == nil {
				http.Error(w, "Inserisci il percorso della cartella.", http.StatusBadRequest)
				return
			}
			if !folderDialogMutex.TryLock() {
				http.Error(w, "Il selettore delle cartelle è già aperto.", http.StatusConflict)
				return
			}
			selected, err := pickFolder(folder)
			folderDialogMutex.Unlock()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if selected == "" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			folder = selected
		}
		s.settingsMu.Lock()
		defer s.settingsMu.Unlock()
		settings, err := readExportSettings(s.cache)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		folder = filepath.Clean(folder)
		if request.Choose || folder != filepath.Clean(settings.Folder) {
			info, err := os.Stat(folder)
			if err != nil || !filepath.IsAbs(folder) || !info.IsDir() {
				http.Error(w, "Indica una cartella esistente con percorso completo.", http.StatusBadRequest)
				return
			}
			settings.Folder = folder
		}
		if !request.Choose && request.SensorGaugeOffsetMM != nil {
			if !finiteNonnegative(*request.SensorGaugeOffsetMM) {
				http.Error(w, "Inserisci una correzione del sensore maggiore o uguale a zero.", http.StatusBadRequest)
				return
			}
			settings.SensorGaugeOffsetMM = *request.SensorGaugeOffsetMM
		}
		if err := writeSeriesFile(s.cache, "impostazioni.json", settings); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, settings)
	})
	for route, extension := range map[string]string{"POST /archivio/report": ".pdf", "POST /archivio/dati": ".csv"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			if pickArchive == nil {
				http.Error(w, "Il selettore dei file richiede l’applicazione Windows.", http.StatusNotImplemented)
				return
			}
			if !folderDialogMutex.TryLock() {
				http.Error(w, "Un selettore è già aperto.", http.StatusConflict)
				return
			}
			defer folderDialogMutex.Unlock()
			s.settingsMu.Lock()
			settings, err := readExportSettings(s.cache)
			s.settingsMu.Unlock()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			folder := settings.Folder
			if extension == ".csv" {
				folder = filepath.Join(folder, "dati")
			}
			if info, err := os.Stat(folder); err != nil || !info.IsDir() {
				http.Error(w, "Cartella di archivio non disponibile. Salva una prova o verifica la cartella nelle impostazioni.", http.StatusNotFound)
				return
			}
			path, err := pickArchive(folder, extension)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if path == "" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), extension) {
				http.Error(w, "Seleziona un file "+extension+" valido.", http.StatusBadRequest)
				return
			}
			if extension == ".pdf" {
				if err := openPDF(path); err != nil {
					http.Error(w, "Windows non ha aperto il report PDF.", http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			store, err := readArchivedCSV(path)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeLocalJSON(w, struct {
				Name string `json:"name"`
				seriesStore
			}{filepath.Base(path), store})
		})
	}
	mux.HandleFunc("POST /scheda/salva", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		store, locked := s.series, s.seriesLocked()
		s.mu.Unlock()
		if locked || store.Job == nil || store.nextTest() != "" {
			http.Error(w, "Completa le prove selezionate prima di salvare.", http.StatusConflict)
			return
		}
		s.settingsMu.Lock()
		settings, err := readExportSettings(s.cache)
		s.settingsMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		files, err := store.saveJob(settings.Folder)
		if err != nil {
			http.Error(w, "Salvataggio PDF e CSV: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, files)
	})
}

type reportFiles struct {
	PDF string `json:"pdf"`
	CSV string `json:"csv"`
}

func reportFileStem(lot string) string {
	name := strings.Trim(strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, lot), " .")
	if name == "" {
		return "Lotto"
	}
	device, _, _ := strings.Cut(name, ".")
	switch strings.ToUpper(strings.TrimSpace(device)) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³":
		return "_" + name
	}
	return name
}

func (s seriesStore) saveJob(folder string) (reportFiles, error) {
	var csvData bytes.Buffer
	if err := s.writeJobCSV(&csvData); err != nil {
		return reportFiles{}, err
	}
	pdf, err := s.jobPDF()
	if err != nil {
		return reportFiles{}, err
	}
	stem := s.Job.Lot
	if s.Job.PartControl != "" {
		folder = filepath.Join(folder, "ARTICOLI")
		stem = strings.Join([]string{s.Job.Material, s.Job.Lot, s.Job.PartControl}, "-")
	}
	dataFolder := filepath.Join(folder, "dati")
	if err := os.MkdirAll(dataFolder, 0700); err != nil {
		return reportFiles{}, err
	}
	stem = reportFileStem(stem)
	for number := 1; ; number++ {
		name := stem
		if number > 1 {
			name += "-" + strconv.Itoa(number)
		}
		files := reportFiles{filepath.Join(folder, name+".pdf"), filepath.Join(dataFolder, name+".csv")}
		saved, err := writeReportPair(files, pdf, csvData.Bytes())
		if err != nil {
			return reportFiles{}, err
		}
		if saved {
			return files, nil
		}
	}
}

// Reserve both names before writing. A collision leaves the earlier export
// intact, and an error only removes the files created by this attempt.
func writeReportPair(files reportFiles, pdfData, csvData []byte) (bool, error) {
	const exclusive = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	pdf, err := os.OpenFile(files.PDF, exclusive, 0600)
	if os.IsExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	csvFile, err := os.OpenFile(files.CSV, exclusive, 0600)
	if err != nil {
		cleanupErr := errors.Join(pdf.Close(), os.Remove(files.PDF))
		if os.IsExist(err) {
			return false, cleanupErr
		}
		return false, errors.Join(err, cleanupErr)
	}
	write := func(file *os.File, data []byte) error {
		_, err := file.Write(data)
		if err == nil {
			err = file.Sync()
		}
		return errors.Join(err, file.Close())
	}
	if err := errors.Join(write(pdf, pdfData), write(csvFile, csvData)); err != nil {
		return false, errors.Join(err, os.Remove(files.PDF), os.Remove(files.CSV))
	}
	return true, nil
}

// Preview exports without changing the current session or importing results.
func readArchivedCSV(path string) (seriesStore, error) {
	file, err := os.Open(path)
	if err != nil {
		return seriesStore{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return seriesStore{}, err
	}
	if info.Size() > maxJobCSVBytes {
		return seriesStore{}, fmt.Errorf("il CSV supera la dimensione massima consentita")
	}
	store, jobErr := readJobCSV(io.LimitReader(file, maxJobCSVBytes))
	if jobErr == nil {
		return store, nil
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return seriesStore{}, err
	}
	series, err := readSeriesCSV(io.LimitReader(file, maxJobCSVBytes))
	if err != nil {
		return seriesStore{}, jobErr
	}
	store = seriesStore{Tensile: newSeries("tensile"), Tear: newSeries("tear")}
	if series.Kind == "tensile" {
		store.Tensile = series
	} else {
		store.Tear = series
	}
	return store, nil
}
