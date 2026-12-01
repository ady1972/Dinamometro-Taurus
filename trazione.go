package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	tensileSpeed = 450
	tearSpeed    = 400
	tearTravelMM = 800
)

const (
	motionUp   = 0x41
	motionDown = 0x61
)

// The same upward jog and return commands produced B6 replies both with and
// without bit 0x10. That bit does not identify the direction or the command.
func motionDirection(status byte) byte {
	return status &^ 0x10
}

// These are the two register writes that bracket GO in the WinDAP traces.
// The settings are scoped to the captured tensile profile on the LR5K v7.5.
const (
	tensileSetup = "\xd1\x0243E10000\xd3\x02\x02\xd1\x094479FFFF\xd3\x09\x00\xd1\x0a00000000"
	// lac.fsd stores 400 mm/min. Keep the traced drive registers and change
	// the speed field to IEEE-754 400 (43C80000).
	tearSetup         = "\xd1\x0243C80000\xd3\x02\x02\xd1\x094479FFFF\xd3\x09\x00\xd1\x0a00000000"
	tensileAfterStart = "\xd1\x0200000000\xd3\x02\x02\xd1\x094479FFFF\xd3\x09\x00\xd1\x0a40C00000"
	tensileGo         = 0xc9
)

func validTearThickness(thickness float64) bool {
	return finitePositive(thickness) && finitePositive(1000/thickness)
}

type tensileFrame struct {
	load     float64
	position float64
	sample   bool
	kind     byte
	value    byte
	at       time.Time
}

type tensileLink struct {
	port                livePort
	session             *liveSession
	sensor              *extensometer
	sensorGaugeOffsetMM float64
	internalExtension   bool
	replies             crossheadReplies
	buffer              [256]byte
	unread              []byte
	receivedAt          time.Time
	nextStatusAt        time.Time
	motion              byte
}

func (t *tensileLink) write(packet []byte) error {
	n, err := t.port.Write(packet)
	if err == nil && n != len(packet) {
		return io.ErrShortWrite
	}
	return err
}

func (t *tensileLink) next(ctx context.Context, deadline time.Time) (tensileFrame, error) {
	for {
		if err := ctx.Err(); err != nil {
			return tensileFrame{}, err
		}
		now := time.Now()
		if !deadline.IsZero() && !now.Before(deadline) {
			return tensileFrame{}, context.DeadlineExceeded
		}
		t.session.mu.Lock()
		lastPoll, lastReading := t.session.lastPoll, t.session.last
		t.session.mu.Unlock()
		if now.Sub(lastPoll) > 2*time.Second {
			return tensileFrame{}, fmt.Errorf("collegamento con la pagina interrotto")
		}
		if !lastReading.IsZero() && now.Sub(lastReading) > time.Second {
			return tensileFrame{}, fmt.Errorf("flusso di misura interrotto")
		}
		if !now.Before(t.nextStatusAt) {
			if err := t.write([]byte{0xd2, 0x7f}); err != nil {
				return tensileFrame{}, err
			}
			t.nextStatusAt = now.Add(10 * time.Second)
		}
		if len(t.unread) == 0 {
			n, err := t.port.Read(t.buffer[:])
			if err != nil {
				return tensileFrame{}, err
			}
			t.receivedAt = time.Now()
			t.unread = t.buffer[:n]
		}
		for len(t.unread) != 0 {
			reading, sample, kind, value := t.replies.read(t.unread[0])
			t.unread = t.unread[1:]
			if kind == 0xbf && value != 0 {
				return tensileFrame{}, fmt.Errorf("errore %d segnalato dalla LR5K", value)
			}
			if sample {
				load := float64(reading.Channel1)
				t.session.mu.Lock()
				t.session.last = t.receivedAt
				t.session.status.Current = load
				t.session.status.HasSignal = true
				t.session.mu.Unlock()
				return tensileFrame{load: load, position: float64(reading.Channel2), sample: true, at: t.receivedAt}, nil
			}
			if kind != 0 {
				if kind == 0xb6 {
					t.motion = value
				}
				return tensileFrame{kind: kind, value: value, at: t.receivedAt}, nil
			}
		}
	}
}

func (t *tensileLink) wait(ctx context.Context, timeout time.Duration, accept func(tensileFrame) bool) error {
	deadline := time.Now().Add(timeout)
	for {
		frame, err := t.next(ctx, deadline)
		if err != nil || accept(frame) {
			return err
		}
	}
}

func (s *liveSession) tensilePhase(ctx context.Context, phase string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	s.status.Phase = phase
	return true
}

func (t *tensileLink) prepare(ctx context.Context, setup string) error {
	const readyTag = 0x70
	const setupTag = 0x71
	if err := t.write([]byte{crossheadStop, 0xd2, readyTag}); err != nil {
		return err
	}
	acknowledged := false
	var stillSince time.Time
	err := t.wait(ctx, 2*time.Second, func(frame tensileFrame) bool {
		acknowledged = acknowledged || (frame.kind == 0xd2 && frame.value == readyTag)
		if !acknowledged || t.motion&0x0f != 0 {
			stillSince = time.Time{}
			return false
		}
		if stillSince.IsZero() {
			stillSince = frame.at
		}
		return frame.sample && frame.at.Sub(stillSince) >= crossheadStopSettle
	})
	if err != nil {
		return fmt.Errorf("verifica della LR5K prima dello zero: %w", err)
	}
	packet := append([]byte{crossheadZero}, setup...)
	packet = append(packet, 0xd2, setupTag)
	if err := t.write(packet); err != nil {
		return err
	}
	acknowledged = false
	err = t.wait(ctx, 2*time.Second, func(frame tensileFrame) bool {
		acknowledged = acknowledged || (frame.kind == 0xd2 && frame.value == setupTag)
		return acknowledged && frame.sample && t.motion&0x0f == 0
	})
	if err != nil {
		return fmt.Errorf("conferma di azzeramento e impostazione della prova: %w", err)
	}
	return nil
}

func (t *tensileLink) record(ctx context.Context, output loadCSV, started time.Time, curve *reportCurve) error {
	lastFlush := started
	internal := t.internalExtension
	zeroPending := t.sensor != nil || internal
	var zeroPosition, beforeDrop float64
	for {
		frame, err := t.next(ctx, time.Time{})
		if err != nil {
			return err
		}
		if frame.kind == 0xb6 && motionDirection(frame.value) != motionUp {
			if frame.value == 0 {
				return fmt.Errorf("la LR5K ha terminato il movimento di prova prima della rilevazione della rottura")
			}
			return fmt.Errorf("movimento inatteso durante la prova (ricevuto B6 %02X, atteso B6 41 o B6 51)", frame.value)
		}
		if !frame.sample {
			continue
		}
		seconds, keep := t.session.selectSample(frame.at.Sub(started).Seconds(), frame.load)
		t.session.mu.Lock()
		broken := t.session.status.BreakLoad != nil
		if keep && zeroPending {
			// The first accepted load sample marks the end of slack take-up.
			zeroPending = false
			zeroPosition = frame.position
			if t.sensor != nil {
				distance, valid := t.sensor.zeroAt(frame.at)
				switch {
				case !valid:
					t.session.status.ExtensionNotice = "Nessuna lettura valida per azzerare l’estensimetro all’inizio del carico."
				case distance <= t.sensorGaugeOffsetMM:
					t.session.status.ExtensionNotice = fmt.Sprintf("La distanza iniziale del sensore deve essere maggiore di %g mm per calcolare l’allungamento percentuale.", t.sensorGaugeOffsetMM)
				default:
					t.session.status.Gauge = distance - t.sensorGaugeOffsetMM
				}
			}
		}
		if t.sensor != nil && !internal {
			t.session.status.ExtensionNow = t.sensor.extensionAt(frame.at)
			if broken && t.session.status.ExtensionNotice == "" {
				dropAt := frame.at.Add(time.Duration((t.session.rupture.dropStarted-seconds)*float64(time.Second)) - time.Nanosecond)
				extension := t.sensor.extensionAt(dropAt)
				switch {
				case extension == nil:
					t.session.status.ExtensionNotice = "Nessuna misura valida dell’estensimetro all’istante della rottura."
				case *extension < 0:
					t.session.status.ExtensionNotice = "Allungamento negativo a rottura. Verifica il verso di misura."
				case !finiteNonnegative(*extension / t.session.status.Gauge * 100):
					t.session.status.ExtensionNotice = "Percentuale non valida. Verifica la lunghezza iniziale del provino."
				default:
					t.session.status.ExtensionBreak = extension
				}
			}
		}
		if internal && keep {
			extension := frame.position - zeroPosition
			t.session.status.ExtensionNow = &extension
			// Retain the last sample before the sequence of low-load samples.
			if t.session.rupture.lowSamples == 0 {
				beforeDrop = extension
			}
			if broken && t.session.status.ExtensionNotice == "" {
				if !finiteNonnegative(beforeDrop / t.session.status.Gauge * 100) {
					t.session.status.ExtensionNotice = "Allungamento interno non valido a rottura. Verifica il verso e il tratto utile."
				} else {
					result := beforeDrop
					t.session.status.ExtensionBreak = &result
				}
			}
		}
		t.session.mu.Unlock()
		if !keep {
			continue
		}
		if err := output.write(seconds, frame.load); err != nil {
			return err
		}
		if curve != nil {
			curve.add(livePoint{Seconds: seconds, Load: frame.load})
		}
		if broken {
			return nil
		}
		if frame.at.Sub(lastFlush) >= time.Second {
			if err := output.flush(); err != nil {
				return err
			}
			lastFlush = frame.at
		}
	}
}

func (s *liveSession) runDrivenTest(ctx context.Context, settings liveSettings) (path string, resultErr error) {
	if err := os.MkdirAll(s.cache, 0700); err != nil {
		return "", err
	}
	started := time.Now()
	prefix, setup := "LR5K-", tensileSetup
	testName := "trazione"
	if settings.TearAuto {
		prefix, setup = "LR5K-lacerazione-", tearSetup
		testName = "lacerazione"
	}
	file, err := os.CreateTemp(s.cache, prefix+started.Format("20060102-150405")+"-*.csv")
	if err != nil {
		return "", err
	}
	output, err := newLoadCSV(file, settings.Area)
	if err != nil {
		return "", errors.Join(err, file.Close(), os.Remove(file.Name()))
	}
	curveClosed := false
	closeCurve := func() error {
		curveClosed = true
		return errors.Join(output.flush(), file.Close())
	}
	defer func() {
		if !curveClosed {
			resultErr = errors.Join(resultErr, closeCurve())
		}
		s.mu.Lock()
		samples := s.status.Count
		s.mu.Unlock()
		if samples == 0 {
			resultErr = errors.Join(resultErr, os.Remove(file.Name()))
		} else {
			path = file.Name()
		}
	}()

	var sensor *extensometer
	if settings.ExtensionPort != "" {
		if !s.tensilePhase(ctx, "checking-extension") {
			return "", nil
		}
		sensor, err = s.startTestSensor(settings.ExtensionPort, settings.InvertSensor)
		if err != nil {
			return "", err
		}
		if err := sensor.waitForReadings(ctx); err != nil {
			if ctx.Err() != nil {
				return "", nil
			}
			return "", fmt.Errorf("verifica estensimetro su %s: %w", settings.ExtensionPort, err)
		}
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
		if ctx.Err() != nil {
			return "", nil
		}
		return "", err
	}
	needsStop := true
	defer func() {
		if errors.Is(resultErr, context.Canceled) {
			resultErr = nil
		}
		if needsStop {
			resultErr = errors.Join(resultErr, sendLR5KByte(port, crossheadStop))
		}
		resultErr = errors.Join(resultErr, stopLR5KReadings(port))
	}()

	link := tensileLink{port: port, session: s, sensor: sensor, sensorGaugeOffsetMM: settings.sensorGaugeOffsetMM, internalExtension: settings.InternalExtension, nextStatusAt: time.Now().Add(10 * time.Second)}
	if !s.tensilePhase(ctx, "preparing") {
		return "", ctx.Err()
	}
	if err := link.prepare(ctx, setup); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.testZeroPort, s.atTestZero = settings.Port, true
	s.mu.Unlock()
	if sensor != nil && !sensor.hasReading(time.Now()) {
		return "", fmt.Errorf("lettura dell’estensimetro assente prima dell’avvio")
	}
	if !s.tensilePhase(ctx, "starting") {
		return "", ctx.Err()
	}
	moveCtx := ctx
	if settings.TearAuto {
		// The second serial channel can be an external extensometer and is
		// not a trustworthy position input. Supervise travel by commanded speed.
		const maxMoveTime = tearTravelMM * time.Minute / tearSpeed
		var cancelMove context.CancelFunc
		moveCtx, cancelMove = context.WithTimeout(ctx, maxMoveTime)
		defer cancelMove()
	}
	if err := moveCtx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.atTestZero = false
	s.mu.Unlock()
	if err := sendLR5KByte(port, tensileGo); err != nil {
		return "", err
	}
	err = link.wait(moveCtx, 2*time.Second, func(frame tensileFrame) bool {
		return frame.kind == 0xb6 && frame.value&0x0f != 0
	})
	if err != nil {
		if errors.Is(moveCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("limite di corsa stimata raggiunto durante l’avvio")
		}
		return "", fmt.Errorf("movimento di prova non confermato dalla LR5K: %w", err)
	}
	if motionDirection(link.motion) != motionUp {
		return "", fmt.Errorf("avvio %s interrotto: movimento inatteso segnalato dalla LR5K (ricevuto B6 %02X, atteso B6 41 o B6 51)", testName, link.motion)
	}
	if err := link.write([]byte(tensileAfterStart)); err != nil {
		return "", err
	}
	if !s.tensilePhase(ctx, "armed") {
		return "", ctx.Err()
	}
	var curve *reportCurve
	if !settings.TearAuto {
		curve = &reportCurve{}
	}
	recordErr := link.record(moveCtx, output, started, curve)
	s.mu.Lock()
	breakLoad, samples, extension := s.status.BreakLoad, s.status.Count, s.status.ExtensionBreak
	gauge := settings.Gauge
	if sensor != nil {
		gauge = s.status.Gauge
	}
	s.mu.Unlock()
	if breakLoad == nil {
		if errors.Is(moveCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("limite di corsa stimata raggiunto prima del rilevamento della lacerazione")
		}
		return "", recordErr
	}

	const stopTag = 0x72
	stopErr := link.write([]byte{crossheadStop, 0xd2, stopTag})
	curveErr := closeCurve()
	storageErr := errors.Join(recordErr, curveErr)
	if !settings.TearAuto {
		result := specimenResult{Date: started.Format(time.RFC3339), Area: settings.Area, Gauge: gauge, Force: *breakLoad,
			Extension: extension, Samples: samples, Curve: curve.points()}
		storageErr = errors.Join(storageErr, s.storeTensileBreak(file.Name(), result, settings.SeriesTarget > 0, curveErr == nil))
	}
	if stopErr != nil {
		return "", errors.Join(storageErr, fmt.Errorf("invio STOP: %w", stopErr))
	}
	stopped, acknowledged := false, false
	err = link.wait(ctx, 2*time.Second, func(frame tensileFrame) bool {
		stopped = stopped || (frame.kind == 0xb6 && frame.value == 0)
		acknowledged = acknowledged || (frame.kind == 0xd2 && frame.value == stopTag)
		return stopped && acknowledged
	})
	if err != nil {
		if ctx.Err() != nil {
			return "", storageErr
		}
		return "", errors.Join(storageErr, fmt.Errorf("arresto dopo rottura non confermato: %w", err))
	}
	needsStop = false
	if settings.TearAuto && storageErr == nil {
		s.mu.Lock()
		if ctx.Err() == nil {
			series := s.series.Tear
			series.Results = append(slices.Clone(series.Results), specimenResult{
				Date: started.Format(time.RFC3339), Force: *breakLoad, Thickness: settings.TearThickness,
				To: s.tearCurve.last.Seconds, Samples: samples,
				Curve: s.tearCurve.points(),
			})
			if err := s.updateSeries(series, false); err != nil {
				storageErr = fmt.Errorf("salvataggio del provino nella serie: %w", err)
			} else {
				s.status.TearSaved = true
			}
		}
		s.mu.Unlock()
	}
	if !s.tensilePhase(ctx, "returning") {
		return "", storageErr
	}
	needsStop = true
	if err := sendLR5KByte(port, crossheadReturn); err != nil {
		return "", errors.Join(storageErr, fmt.Errorf("invio del ritorno a zero: %w", err))
	}
	err = link.wait(ctx, 2*time.Second, func(frame tensileFrame) bool {
		return frame.kind == 0xb6 && frame.value&0x0f != 0
	})
	if err == nil && motionDirection(link.motion) != motionDown {
		err = fmt.Errorf("movimento inatteso al ritorno a zero (ricevuto B6 %02X, atteso B6 61 o B6 71)", link.motion)
	}
	if err == nil {
		var unexpected bool
		err = link.wait(ctx, 60*time.Second, func(frame tensileFrame) bool {
			if frame.kind != 0xb6 {
				return false
			}
			unexpected = frame.value != 0 && motionDirection(frame.value) != motionDown
			return frame.value == 0 || unexpected
		})
		if unexpected {
			err = fmt.Errorf("movimento inatteso durante il ritorno a zero (ricevuto B6 %02X)", link.motion)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			s.mu.Lock()
			s.status.ReturnState = "interrupted"
			s.mu.Unlock()
			return "", storageErr
		}
		return "", errors.Join(storageErr, fmt.Errorf("arrivo a zero non confermato dalla LR5K: %w", err))
	}
	needsStop = false
	s.mu.Lock()
	s.status.ReturnState = "confirmed"
	s.atTestZero = true
	s.mu.Unlock()
	return "", storageErr
}

func (s *liveSession) storeTensileBreak(curvePath string, specimen specimenResult, inSeries, curveOK bool) error {
	result, saveErr := saveTensileResult(curvePath, specimen)
	s.mu.Lock()
	defer s.mu.Unlock()
	if curveOK {
		s.file = curvePath
		s.status.Filename = filepath.Base(curvePath)
	}
	if saveErr == nil {
		s.resultFile = result
		s.status.ResultFilename = filepath.Base(result)
	}
	if inSeries {
		series := s.series.Tensile
		series.Results = append(slices.Clone(series.Results), specimen)
		if err := s.updateSeries(series, false); err != nil {
			return errors.Join(saveErr, fmt.Errorf("salvataggio del provino nella serie: %w", err))
		}
	}
	return saveErr
}

func saveTensileResult(curve string, specimen specimenResult) (string, error) {
	path := strings.TrimSuffix(curve, ".csv") + "-risultato.csv"
	file, err := os.CreateTemp(filepath.Dir(path), "risultato-*.tmp")
	if err != nil {
		return "", fmt.Errorf("salvataggio risultato: %w", err)
	}
	defer os.Remove(file.Name())
	if _, err := io.WriteString(file, "\uFEFF"); err != nil {
		return "", errors.Join(err, file.Close())
	}
	output := csv.NewWriter(file)
	output.Comma = ';'
	header := tensileResultCSVHeader
	row := []string{specimen.Date, "Trazione", strconv.Itoa(tensileSpeed), italianDecimal(specimen.Area, 8),
		italianDecimal(specimen.Force, 8), italianDecimal(specimen.Force/specimen.Area, 8), strconv.Itoa(specimen.Samples)}
	if specimen.Extension != nil {
		header = append(slices.Clone(header), tensileExtensionCSVHeader...)
		for _, value := range []float64{specimen.Gauge, *specimen.Extension, *specimen.Extension / specimen.Gauge * 100} {
			row = append(row, strings.Replace(strconv.FormatFloat(value, 'g', -1, 64), ".", ",", 1))
		}
	}
	err = output.WriteAll([][]string{header, row})
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return "", fmt.Errorf("salvataggio risultato: %w", err)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return "", fmt.Errorf("salvataggio risultato: %w", err)
	}
	return path, nil
}
