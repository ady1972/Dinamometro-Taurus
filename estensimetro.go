package main

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	extensionMaxAge            = 300 * time.Millisecond
	defaultSensorGaugeOffsetMM = 50.0
)

var distanceLine = regexp.MustCompile(`^D,([0-9]{1,4}\.[0-9])$`)

type distanceSample struct {
	at    time.Time
	mm    float64
	valid bool
}

type extensometer struct {
	mu       sync.Mutex
	samples  [32]distanceSample
	next     int
	count    int
	readErr  error
	zero     distanceSample
	inverted bool
}

type sensorConnection struct {
	port   string
	probe  *extensometer
	cancel context.CancelFunc
	done   chan struct{}
}

// The session mutex serializes changes of port while the probe reads independently.
func (s *liveSession) connectSensorLocked(name string) (*extensometer, error) {
	if s.sensor != nil && s.sensor.port == name {
		select {
		case <-s.sensor.done:
		default:
			return s.sensor.probe, nil
		}
	}
	s.disconnectSensorLocked()
	port, err := s.openSensor(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	link := &sensorConnection{port: name, probe: &extensometer{}, cancel: cancel, done: make(chan struct{})}
	s.sensor = link
	go func() {
		defer close(link.done)
		defer port.close()
		link.probe.read(ctx, port)
	}()
	return link.probe, nil
}

func (s *liveSession) disconnectSensorLocked() {
	if s.sensor != nil {
		s.sensor.cancel()
		<-s.sensor.done
		s.sensor = nil
	}
}

func (s *liveSession) previewSensor(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.status.Movement {
	case "queued", "returning-test", "load-baseline", "lowering-test", "load-stopping":
		return fmt.Errorf("attendi la fine del posizionamento prima di cambiare sensore")
	}
	if name == "" {
		s.previewPort = ""
		if s.done == nil || s.status.ExtensionPort == "" {
			s.disconnectSensorLocked()
		}
		return nil
	}
	if !comName.MatchString(name) || s.openSensor == nil {
		return fmt.Errorf("scegli una porta COM dell’estensimetro")
	}
	if s.done != nil && !s.status.Manual {
		return fmt.Errorf("attendi la fine della prova per cambiare estensimetro")
	}
	if s.done != nil && name == s.activePort {
		return fmt.Errorf("scegli una porta COM distinta da quella della LR5K")
	}
	s.previewPort = name
	if _, err := s.connectSensorLocked(name); err != nil {
		return fmt.Errorf("apertura estensimetro: %w", err)
	}
	return nil
}

func (s *liveSession) startTestSensor(name string, inverted bool) (*extensometer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.previewPort != name {
		s.previewPort = ""
	}
	probe, err := s.connectSensorLocked(name)
	if err != nil {
		return nil, fmt.Errorf("apertura estensimetro: %w", err)
	}
	probe.mu.Lock()
	probe.zero = distanceSample{}
	probe.inverted = inverted
	probe.mu.Unlock()
	return probe, nil
}

func (e *extensometer) read(ctx context.Context, port io.Reader) {
	var buffer [256]byte
	line := make([]byte, 0, 33)
	for ctx.Err() == nil {
		n, err := port.Read(buffer[:])
		at := time.Now()
		for _, b := range buffer[:n] {
			if b == '\n' {
				if len(line) <= 32 {
					e.accept(strings.TrimSuffix(string(line), "\r"), at)
				}
				line = line[:0]
			} else if len(line) <= 32 {
				line = append(line, b)
			}
		}
		if err != nil {
			e.accept("ERR", at)
			e.mu.Lock()
			e.readErr = err
			e.mu.Unlock()
			return
		}
	}
}

func (e *extensometer) accept(line string, at time.Time) {
	sample := distanceSample{at: at}
	if line != "ERR" {
		match := distanceLine.FindStringSubmatch(line)
		if match == nil {
			return
		}
		mm, err := strconv.ParseFloat(match[1], 64)
		if err != nil || mm < 20 || mm > 4000 {
			return
		}
		sample.mm, sample.valid = mm, true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.samples[e.next] = sample
	e.next = (e.next + 1) % len(e.samples)
	e.count = min(e.count+1, len(e.samples))
}

// The caller holds the mutex. Index zero is the most recent received sample.
func (e *extensometer) recent(index int) distanceSample {
	return e.samples[(e.next+len(e.samples)-1-index)%len(e.samples)]
}

func (e *extensometer) ready(now time.Time) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readErr != nil {
		return false, e.readErr
	}
	const initialSamples = 5
	if e.count < initialSamples {
		return false, nil
	}
	last := now
	for i := range initialSamples {
		sample := e.recent(i)
		if !sample.valid || last.Sub(sample.at) > extensionMaxAge {
			return false, nil
		}
		last = sample.at
	}
	// A buffered burst alone is not evidence of a live stream.
	return e.recent(0).at.Sub(last) >= 250*time.Millisecond, nil
}

func (e *extensometer) waitForReadings(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("attese cinque letture valide e consecutive del sensore")
			}
			return ctx.Err()
		case <-ticker.C:
			if ready, err := e.ready(time.Now()); ready || err != nil {
				return err
			}
		}
	}
}

// The caller holds the mutex. Never use a sample received after the requested time.
func (e *extensometer) distanceAt(at time.Time) distanceSample {
	for i := 0; i < e.count; i++ {
		sample := e.recent(i)
		if sample.at.After(at) {
			continue
		}
		if !sample.valid || at.Sub(sample.at) > extensionMaxAge {
			return distanceSample{}
		}
		return sample
	}
	return distanceSample{}
}

func (e *extensometer) hasReading(at time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.distanceAt(at).valid
}

func (e *extensometer) measurement(now time.Time) (*float64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readErr != nil {
		return nil, e.readErr
	}
	sample := e.distanceAt(now)
	if !sample.valid {
		return nil, nil
	}
	return &sample.mm, nil
}

func (e *extensometer) settledDistance(now, after time.Time) (float64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.readErr != nil || !e.distanceAt(now).valid {
		return 0, false
	}
	var readings [3]float64
	previous := now
	count := 0
	for i := 0; i < e.count; i++ {
		sample := e.recent(i)
		if sample.at.After(now) || count > 0 && sample.at.Equal(previous) {
			continue
		}
		if !sample.valid || sample.at.Before(after) || previous.Sub(sample.at) > extensionMaxAge {
			break
		}
		readings[count], previous = sample.mm, sample.at
		count++
		if count == len(readings) {
			slices.Sort(readings[:])
			return readings[1], true
		}
	}
	return 0, false
}

func (e *extensometer) zeroAt(at time.Time) (float64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.zero = e.distanceAt(at)
	return e.zero.mm, e.zero.valid
}

func (e *extensometer) extensionAt(at time.Time) *float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	sample := e.distanceAt(at)
	if !e.zero.valid || !sample.valid || at.Before(e.zero.at) {
		return nil
	}
	mm := sample.mm - e.zero.mm
	if e.inverted && mm != 0 {
		mm = -mm
	}
	return &mm
}
