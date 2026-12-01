package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var comName = regexp.MustCompile("^COM[1-9][0-9]*$")

type livePort interface {
	io.ReadWriter
	close() error
}

type liveSettings struct {
	InternalExtension   bool `json:"internalExtension,omitempty"`
	sensorGaugeOffsetMM float64
	Port                string  `json:"port"`
	Area                float64 `json:"area"`
	Rupture             bool    `json:"rupture"`
	Manual              bool    `json:"manual"`
	Automatic           bool    `json:"automatic"`
	SeriesTarget        int     `json:"seriesTarget"`
	Gauge               float64 `json:"gauge"`
	ExtensionPort       string  `json:"extensionPort"`
	InvertSensor        bool    `json:"invertSensor"`
	TearAuto            bool    `json:"tearAuto"`
	TearThickness       float64 `json:"tearThickness"`
}

type livePoint struct {
	Seconds float64 `json:"seconds"`
	Load    float64 `json:"load"`
}

type liveStatus struct {
	InternalExtension bool        `json:"internalExtension,omitempty"`
	Phase             string      `json:"phase"`
	Error             string      `json:"error,omitempty"`
	Count             int         `json:"count"`
	Current           float64     `json:"current"`
	HasSignal         bool        `json:"hasSignal"`
	Peak              float64     `json:"peak"`
	Stale             bool        `json:"stale"`
	Area              float64     `json:"area"`
	Rupture           bool        `json:"rupture"`
	BreakLoad         *float64    `json:"breakLoad,omitempty"`
	ExtensionPort     string      `json:"extensionPort,omitempty"`
	ExtensionNow      *float64    `json:"extensionNow,omitempty"`
	ExtensionBreak    *float64    `json:"extensionBreak,omitempty"`
	ExtensionNotice   string      `json:"extensionNotice,omitempty"`
	DistancePort      string      `json:"distancePort,omitempty"`
	Distance          *float64    `json:"distance,omitempty"`
	DistanceError     string      `json:"distanceError,omitempty"`
	Gauge             float64     `json:"gauge,omitempty"`
	Points            []livePoint `json:"points"`
	Filename          string      `json:"filename,omitempty"`
	ResultFilename    string      `json:"resultFilename,omitempty"`
	Automatic         bool        `json:"automatic"`
	ReturnState       string      `json:"returnState,omitempty"`
	Manual            bool        `json:"manual"`
	Movement          string      `json:"movement,omitempty"`
	MotionNote        string      `json:"motionNote,omitempty"`
	MotionConfirmed   bool        `json:"motionConfirmed"`
	ZeroSet           bool        `json:"zeroSet"`
	TestZeroSet       bool        `json:"testZeroSet,omitempty"`
	AtTestZero        bool        `json:"atTestZero,omitempty"`
	LoadPositionMM    *float64    `json:"loadPositionMM,omitempty"`
	MotionRevision    uint64      `json:"motionRevision"`
	SeriesRevision    uint64      `json:"seriesRevision"`
	TearPhase         string      `json:"tearPhase,omitempty"`
	TearError         string      `json:"tearError,omitempty"`
	TearFilename      string      `json:"tearFilename,omitempty"`
	TearCount         int         `json:"tearCount"`
	TearPeak          float64     `json:"tearPeak"`
	TearAuto          bool        `json:"tearAuto"`
	TearSaved         bool        `json:"tearSaved"`
	TearThickness     float64     `json:"tearThickness,omitempty"`
	TearPoints        []livePoint `json:"tearPoints,omitempty"`
}

type liveSession struct {
	settingsMu     sync.Mutex
	mu             sync.Mutex
	status         liveStatus
	last           time.Time
	file           string
	resultFile     string
	tearFile       string
	cancel         context.CancelFunc
	done           chan struct{}
	cache          string
	open           func(string) (livePort, error)
	openSensor     func(string) (livePort, error)
	sensor         *sensorConnection
	previewPort    string
	activePort     string
	testZeroPort   string
	atTestZero     bool
	rupture        ruptureDetector
	tearCurve      reportCurve
	startedAt      float64
	manualRequest  string
	holdID         string
	holdUntil      time.Time
	lastPoll       time.Time
	motionRevision uint64
	series         seriesStore
	seriesRevision uint64
}

func (s *liveSession) start(settings liveSettings) error {
	if settings.InternalExtension && (!settings.Automatic || settings.TearAuto || settings.Manual ||
		(settings.ExtensionPort == "" && !finitePositive(settings.Gauge))) {
		return fmt.Errorf("per l’estensimetro interno seleziona il sensore USB per il tratto utile o inserisci una lunghezza iniziale positiva")
	}
	if settings.ExtensionPort != "" {
		if !settings.Automatic || settings.TearAuto || settings.Manual || !comName.MatchString(settings.ExtensionPort) || settings.ExtensionPort == settings.Port || s.openSensor == nil {
			return fmt.Errorf("scegli una porta COM dell’estensimetro distinta da quella della LR5K")
		}
		s.settingsMu.Lock()
		saved, err := readExportSettings(s.cache)
		s.settingsMu.Unlock()
		if err != nil {
			return fmt.Errorf("lettura della correzione del sensore: %w", err)
		}
		settings.sensorGaugeOffsetMM = saved.SensorGaugeOffsetMM
		settings.Gauge = 0 // Measure the usable length at the start of load.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return fmt.Errorf("c'è già un collegamento con la LR5K in corso")
	}
	if s.sensor != nil && s.sensor.port == settings.Port {
		return fmt.Errorf("la porta %s è in uso dall’estensimetro", settings.Port)
	}
	if settings.TearAuto {
		if s.series.Job == nil {
			return fmt.Errorf("predisponi una scheda di lacerazione prima di iniziare")
		}
		if err := s.series.requireTest("tear"); err != nil {
			return err
		}
	} else if settings.Automatic && s.series.Job != nil {
		settings.SeriesTarget = s.series.Job.Target
	}
	if !settings.TearAuto && settings.SeriesTarget != 0 {
		if err := s.series.requireTest("tensile"); err != nil {
			return err
		}
		series := s.series.Tensile
		if s.series.Job == nil {
			series.Target = settings.SeriesTarget
		}
		if len(series.Results) >= series.Target {
			return fmt.Errorf("la serie è completa. Imposta altri provini o crea una nuova serie")
		}
		if series.Target != s.series.Tensile.Target {
			if err := s.updateSeries(series, false); err != nil {
				return fmt.Errorf("salvataggio della serie: %w", err)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.done = cancel, make(chan struct{})
	s.activePort = settings.Port
	if settings.Automatic || s.testZeroPort != settings.Port {
		s.testZeroPort, s.atTestZero = "", false
	}
	previous := s.status
	s.status = liveStatus{Phase: "connecting", Area: settings.Area, Rupture: settings.Rupture, Manual: settings.Manual, Automatic: settings.Automatic,
		ExtensionPort: settings.ExtensionPort, InternalExtension: settings.InternalExtension, Gauge: settings.Gauge,
		TearPhase: previous.TearPhase, TearError: previous.TearError, TearFilename: previous.TearFilename, TearCount: previous.TearCount, TearPeak: previous.TearPeak,
		TearSaved: previous.TearSaved, TearThickness: previous.TearThickness}
	if settings.TearAuto {
		s.tearCurve = reportCurve{}
		s.status.TearAuto = true
		s.status.TearPhase, s.status.TearError = "preparing", ""
		s.status.TearFilename, s.tearFile = "", ""
		s.status.TearCount, s.status.TearPeak, s.status.TearSaved = 0, 0, false
		s.status.TearThickness = settings.TearThickness
	}
	if settings.Manual || settings.TearAuto {
		s.status.Filename, s.status.ResultFilename = previous.Filename, previous.ResultFilename
	} else {
		s.file, s.resultFile = "", ""
	}
	s.rupture = ruptureDetector{}
	s.startedAt = 0
	s.manualRequest = ""
	s.holdID = ""
	s.lastPoll = time.Now()
	s.advanceMotionRevision()
	s.last = time.Time{}
	go s.run(ctx, settings)
	return nil
}

func (s *liveSession) stop() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		s.status.Phase = "stopping"
		s.manualRequest = ""
		s.holdID = ""
		s.cancel()
	}
	return s.done
}

func (s *liveSession) run(ctx context.Context, settings liveSettings) {
	var path string
	var err error
	if settings.Manual {
		err = s.controlCrosshead(ctx, settings.Port)
	} else if settings.Automatic {
		path, err = s.runDrivenTest(ctx, settings)
	} else {
		path, err = s.record(ctx, settings)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.previewPort == "" {
		s.disconnectSensorLocked()
	}
	s.status.Phase = "finished"
	if err != nil {
		s.status.Error = err.Error()
	}
	if settings.Manual || err != nil {
		s.testZeroPort, s.atTestZero = "", false
	}
	if settings.TearAuto {
		s.status.TearCount, s.status.TearPeak = s.status.Count, s.status.Peak
		s.status.TearPhase = "interrupted"
		if s.status.TearSaved {
			s.status.TearPhase = "finished"
		}
		if err != nil {
			s.status.TearError = err.Error()
		}
		if path != "" {
			s.tearFile, s.status.TearFilename = path, filepath.Base(path)
		}
	} else if s.status.Count > 0 && path != "" {
		s.file = path
		s.status.Filename = filepath.Base(path)
	}
	close(s.done)
	s.cancel()
	s.cancel, s.done = nil, nil
	s.activePort = ""
}

func (s *liveSession) record(ctx context.Context, settings liveSettings) (path string, returnErr error) {
	if err := os.MkdirAll(s.cache, 0700); err != nil {
		return "", err
	}
	port, err := s.open(settings.Port)
	if err != nil {
		return "", err
	}
	defer port.close()

	idContext, cancelID := context.WithTimeout(ctx, 3*time.Second)
	err = startLR5KReadings(idContext, port)
	cancelID()
	if err != nil {
		return "", err
	}
	defer func() {
		s.mu.Lock()
		s.status.Phase = "stopping"
		s.mu.Unlock()
		returnErr = errors.Join(returnErr, stopLR5KReadings(port))
	}()

	file, err := os.CreateTemp(s.cache, "LR5K-"+time.Now().Format("20060102-150405")+"-*.csv")
	if err != nil {
		return "", err
	}
	defer func() {
		returnErr = errors.Join(returnErr, file.Close())
		if path == "" {
			returnErr = errors.Join(returnErr, os.Remove(file.Name()))
		}
	}()

	s.mu.Lock()
	if ctx.Err() == nil {
		s.status.Phase = "recording"
		if settings.Rupture {
			s.status.Phase = "armed"
		}
	}
	s.mu.Unlock()

	stats, err := recordLoad(ctx, port, file, io.Discard, settings.Area, s.selectSample)
	if stats.samples == 0 {
		if err == nil && ctx.Err() == nil {
			err = fmt.Errorf("nessun campione di prova registrato (%d byte ricevuti)", stats.bytes)
		}
		return "", err
	}
	return file.Name(), err
}

func (s *liveSession) selectSample(seconds, load float64) (float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status.Phase == "stopping" {
		return 0, false
	}
	s.status.Current = load
	s.status.HasSignal = true
	s.last = time.Now()
	if s.status.Phase == "armed" {
		if load <= 0 {
			return 0, false
		}
		s.status.Phase = "recording"
		s.startedAt = seconds
	}
	seconds -= s.startedAt
	if s.status.Count == 0 || load > s.status.Peak {
		s.status.Peak = load
	}
	if s.status.Rupture && s.status.BreakLoad == nil && s.rupture.observe(seconds, load, s.status.Peak) {
		peak := s.status.Peak
		s.status.BreakLoad = &peak
		s.status.Phase = "stopping"
		if !s.status.Automatic {
			s.cancel()
		}
	}
	s.status.Count++
	point := livePoint{seconds, load}
	if s.status.TearAuto {
		s.tearCurve.add(point)
	} else {
		s.status.Points = append(s.status.Points, point)
		const chartSamples = 1000
		if n := len(s.status.Points); n > chartSamples {
			s.status.Points = s.status.Points[n-chartSamples:]
		}
	}
	return seconds, true
}

func (s *liveSession) snapshot() liveStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastPoll = time.Now()
	status := s.status
	status.TestZeroSet = s.testZeroPort != "" && s.testZeroPort == s.activePort
	status.AtTestZero = status.TestZeroSet && s.atTestZero
	status.SeriesRevision = s.seriesRevision
	if status.TearAuto {
		status.TearCount, status.TearPeak = status.Count, status.Peak
		if status.Phase != "finished" {
			switch status.Phase {
			case "connecting", "preparing", "starting":
				status.TearPhase = status.Phase
			case "stopping":
				status.TearPhase = "finishing"
			default:
				status.TearPhase = status.Phase
			}
		}
	}
	status.Points = append([]livePoint(nil), status.Points...)
	status.TearPoints = s.tearCurve.points()
	status.Stale = status.HasSignal && time.Since(s.last) >= time.Second
	if s.sensor != nil {
		status.DistancePort = s.sensor.port
		distance, err := s.sensor.probe.measurement(s.lastPoll)
		status.Distance = distance
		if err != nil {
			status.DistanceError = fmt.Sprintf("Lettura dell’estensimetro interrotta: %v", err)
		}
	}
	return status
}

func runLR5KDesktop(browser func(string) error, ports func() ([]string, error), open, openSensor func(string) (livePort, error), folderPicker func(string) (string, error), archivePicker func(string, string) (string, error)) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	cache = filepath.Join(cache, "ArchivioProveLR5K", "acquisizioni")
	series, err := loadSeries(cache)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	host := listener.Addr().String()
	origin := "http://" + host
	prefix := "/" + rand.Text()
	session := liveSession{
		cache: cache, series: series, open: open, openSensor: openSensor, status: liveStatus{Phase: "idle"},
	}
	defer func() {
		session.mu.Lock()
		defer session.mu.Unlock()
		session.disconnectSensorLocked()
	}()
	if series.Job != nil || len(series.Tensile.Results)+len(series.Tear.Results) > 0 ||
		series.Tensile.Target != 1 || series.Tear.Target != 1 {
		if err := session.startNewJob(); err != nil {
			return fmt.Errorf("preparazione della nuova prova: %w", err)
		}
	}
	exit := make(chan struct{})
	var exitOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(viewer)
	})
	mux.HandleFunc("GET /porte", func(w http.ResponseWriter, _ *http.Request) {
		names, err := ports()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeLocalJSON(w, names)
	})
	mux.HandleFunc("GET /stato", func(w http.ResponseWriter, _ *http.Request) {
		writeLocalJSON(w, session.snapshot())
	})
	mux.HandleFunc("POST /estensimetro", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Port string `json:"port"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
			http.Error(w, "Porta estensimetro non valida.", http.StatusBadRequest)
			return
		}
		if err := session.previewSensor(request.Port); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /acquisisci", func(w http.ResponseWriter, r *http.Request) {
		var cfg liveSettings
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&cfg)
		if err == nil && cfg.TearAuto && (!cfg.Automatic || cfg.SeriesTarget != 0 || cfg.Area != 0 || cfg.Gauge != 0 || !validTearThickness(cfg.TearThickness)) {
			http.Error(w, "Controlla lo spessore del provino per la lacerazione.", http.StatusBadRequest)
			return
		}
		if err != nil || !comName.MatchString(cfg.Port) ||
			cfg.Area < 0 || math.IsInf(cfg.Area, 0) || math.IsNaN(cfg.Area) ||
			(cfg.Automatic && (cfg.Manual || !cfg.Rupture || (!cfg.TearAuto && (cfg.Area <= 0 || math.IsInf(math.MaxFloat32/cfg.Area, 0))))) ||
			(cfg.SeriesTarget != 0 && (!cfg.Automatic || !validTarget(cfg.SeriesTarget))) || !finiteNonnegative(cfg.Gauge) {
			http.Error(w, "Controlla porta e sezione del provino.", http.StatusBadRequest)
			return
		}
		if err := session.start(cfg); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /termina", func(w http.ResponseWriter, _ *http.Request) {
		session.stop()
		w.WriteHeader(http.StatusNoContent)
	})
	session.registerSeriesRoutes(mux)
	session.registerJobRoutes(mux, folderPicker, archivePicker, browser)
	mux.HandleFunc("POST /traversa", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Action   string `json:"action"`
			Revision uint64 `json:"revision"`
			Hold     string `json:"hold"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
			http.Error(w, "Comando non valido.", http.StatusBadRequest)
			return
		}
		if err := session.requestCrosshead(request.Action, request.Revision, request.Hold); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	for _, download := range []struct {
		url  string
		file *string
	}{{"GET /registrazione.csv", &session.file}, {"GET /risultato.csv", &session.resultFile}, {"GET /lacerazione.csv", &session.tearFile}} {
		mux.HandleFunc(download.url, func(w http.ResponseWriter, r *http.Request) {
			session.mu.Lock()
			path := *download.file
			session.mu.Unlock()
			if path == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(path)))
			http.ServeFile(w, r, path)
		})
	}
	mux.HandleFunc("POST /esci", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		exitOnce.Do(func() { close(exit) })
	})

	handler := http.StripPrefix(prefix, mux)
	server := http.Server{
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != host || !strings.HasPrefix(r.URL.Path, prefix+"/") {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodPost && r.Header.Get("Origin") != origin {
				http.Error(w, "Origine della richiesta non valida.", http.StatusForbidden)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src data:; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; frame-ancestors 'none'")
			handler.ServeHTTP(w, r)
		}),
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- server.Serve(listener) }()
	if err := browser(origin + prefix + "/"); err != nil {
		server.Close()
		return err
	}
	interrupt, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	var serveErr error
	select {
	case <-exit:
	case <-interrupt.Done():
	case err := <-serveResult:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	shutdown, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	done := session.stop()
	shutdownErr := server.Shutdown(shutdown)
	if done != nil {
		<-done
	}
	return errors.Join(serveErr, shutdownErr)
}

func writeLocalJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}
