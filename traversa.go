package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	crossheadStop       = 0x81
	crossheadZero       = 0x82
	crossheadReturn     = 0x83
	crossheadStopSettle = 250 * time.Millisecond
	jogHoldTimeout      = 500 * time.Millisecond
)

func jogOpcode(action string) byte {
	// Recovered from the LR/LRX console's named Up/Down/Fastup/FastDown callbacks.
	switch action {
	case "up":
		return 0x84
	case "down":
		return 0x85
	case "fast-up":
		return 0x86
	case "fast-down":
		return 0x87
	default:
		return 0
	}
}

func (s *liveSession) advanceMotionRevision() {
	s.motionRevision++
	s.status.MotionRevision = s.motionRevision
}

func (s *liveSession) queueCrosshead(action string) {
	s.manualRequest = action
	s.status.Movement = "queued"
	s.status.MotionNote = ""
	s.status.LoadPositionMM = nil
	s.advanceMotionRevision()
}

func (s *liveSession) requestCrosshead(action string, revision uint64, hold string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.status.Manual || s.status.Phase != "manual" {
		return fmt.Errorf("apri i comandi manuali della traversa")
	}
	now := time.Now()
	switch action {
	case "stop":
		s.holdID = ""
		s.queueCrosshead("stop")
		return nil
	case "release":
		if hold != "" && hold == s.holdID {
			s.holdID = ""
			s.queueCrosshead("stop")
		} else if hold != "" && s.holdID == "" && revision == s.motionRevision {
			// Invalidate a press request that is still on its way to the server.
			s.advanceMotionRevision()
		}
		return nil
	case "hold":
		if hold == "" || hold != s.holdID || !now.Before(s.holdUntil) {
			return fmt.Errorf("pressione terminata, rilascia il tasto prima di riprovare")
		}
		s.holdUntil = now.Add(jogHoldTimeout)
		return nil
	}
	if action != "zero" && action != "return" && action != "return-test" && jogOpcode(action) == 0 {
		return fmt.Errorf("comando traversa sconosciuto")
	}
	if s.status.Movement != "ready" || s.manualRequest != "" || time.Since(s.last) > time.Second {
		return fmt.Errorf("attendi che la traversa sia pronta e le letture siano disponibili")
	}
	if revision != s.status.MotionRevision {
		return fmt.Errorf("aggiorna lo stato della traversa prima di riprovare")
	}
	if action == "return" && !s.status.ZeroSet {
		return fmt.Errorf("imposta prima lo zero nella sessione corrente")
	}
	if action == "return-test" {
		if s.testZeroPort == "" || s.testZeroPort != s.activePort {
			return fmt.Errorf("attendi lo zero confermato di una prova su questa LR5K")
		}
		if s.sensor == nil || !s.sensor.probe.hasReading(now) {
			return fmt.Errorf("seleziona un sensore USB con una lettura valida per la discesa di 5 mm")
		}
	}
	if jogOpcode(action) != 0 {
		if hold == "" || len(hold) > 64 {
			return fmt.Errorf("pressione del tasto non valida")
		}
		s.holdID = hold
		s.holdUntil = now.Add(jogHoldTimeout)
	}
	s.queueCrosshead(action)
	return nil
}

// Control messages can be interleaved with measurement packets. In D2 replies
// the final byte can have its high bit set, so consume the full reply first.
type crossheadReplies struct {
	decoder lr5kDecoder
	header  byte
	count   int
	tag     byte
}

func (r *crossheadReplies) read(value byte) (reading lr5kReading, sample bool, message, argument byte) {
	if r.count != 0 {
		r.count--
		if r.count != 0 {
			r.tag = value
			return
		}
		if r.header == 0xd2 {
			value = r.tag
		}
		return reading, false, r.header, value
	}
	switch value {
	case 0xb6, 0xbf, 0xd2:
		r.decoder.size = 0
		r.header = value
		r.count = 1
		if value == 0xd2 {
			r.count = 2
		}
		return
	default:
		reading, sample = r.decoder.push(value)
		return
	}
}

func (s *liveSession) controlCrosshead(ctx context.Context, name string) (resultErr error) {
	port, err := s.open(name)
	if err != nil {
		return err
	}
	defer port.close()

	idContext, cancelID := context.WithTimeout(ctx, 3*time.Second)
	err = startLR5KReadings(idContext, port)
	cancelID()
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, sendLR5KByte(port, crossheadStop), stopLR5KReadings(port))
	}()

	const responseTimeout = 2 * time.Second
	const returnTimeout = 60 * time.Second

	var replies crossheadReplies
	var buffer [256]byte
	var pendingConfirmation byte
	var tag = byte(0x6f)
	var deadline, stoppedAt time.Time
	var nextStatusAt time.Time
	var sawMotion, moving, checkJog bool
	var lastJogOpcode byte
	var lastJogStatus string
	var loadPosition *specimenPosition
	state := "checking"

	setState := func(phase string) {
		state = phase
		s.mu.Lock()
		defer s.mu.Unlock()
		s.status.Movement = phase
	}
	sendConfirmed := func(opcode byte, phase string) error {
		setState(phase)
		tag++
		if tag > 0x7e {
			tag = 0x70
		}
		packet := []byte{opcode, 0xd2, tag}
		n, err := port.Write(packet)
		if err == nil && n != len(packet) {
			err = fmt.Errorf("scrittura seriale parziale: %d byte", n)
		}
		pendingConfirmation = tag
		stoppedAt = time.Now()
		deadline = stoppedAt.Add(responseTimeout)
		return err
	}
	waitForLoadBaseline := func(now time.Time) {
		loadPosition.settledAfter = now.Add(crossheadStopSettle)
		deadline = now.Add(responseTimeout)
		setState("load-baseline")
	}
	s.mu.Lock()
	if ctx.Err() == nil {
		s.status.Phase = "manual"
	}
	s.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	if err := sendConfirmed(crossheadStop, "checking"); err != nil {
		return err
	}

	for ctx.Err() == nil {
		s.mu.Lock()
		now := time.Now()
		if s.holdID != "" && !now.Before(s.holdUntil) {
			s.holdID = ""
			s.queueCrosshead("stop")
		}
		action, lastPoll, lastReading := s.manualRequest, s.lastPoll, s.last
		s.manualRequest = ""
		s.mu.Unlock()
		if now.Sub(lastPoll) > responseTimeout {
			return fmt.Errorf("comandi manuali chiusi per mancato aggiornamento della pagina")
		}
		if !lastReading.IsZero() && now.Sub(lastReading) > time.Second {
			return fmt.Errorf("comandi manuali chiusi: flusso di misura interrotto")
		}
		switch {
		case action == "stop":
			loadPosition = nil
			checkJog = checkJog || state == "jogging"
			err = sendConfirmed(crossheadStop, "stopping")
		case action == "zero" && state == "ready" && !moving:
			s.mu.Lock()
			s.testZeroPort, s.atTestZero = "", false
			s.mu.Unlock()
			err = sendConfirmed(crossheadZero, "zeroing")
		case (action == "return" || action == "return-test") && state == "ready" && !moving:
			if ctx.Err() == nil {
				sawMotion = false
				deadline = now.Add(returnTimeout)
				if action == "return-test" {
					s.mu.Lock()
					probe, atZero := s.sensor.probe, s.atTestZero
					s.mu.Unlock()
					loadPosition = &specimenPosition{probe: probe}
					if atZero {
						waitForLoadBaseline(now)
						break
					}
					setState("returning-test")
					deadline = now.Add(responseTimeout)
				} else {
					setState("returning")
				}
				err = sendLR5KByte(port, crossheadReturn)
			}
		case state == "load-baseline":
			if moving {
				return fmt.Errorf("movimento inatteso mentre si misura la quota allo zero della prova")
			}
			if !now.Before(deadline) {
				return fmt.Errorf("lettura stabile del sensore USB non disponibile allo zero della prova")
			}
			if gap, valid := loadPosition.probe.settledDistance(now, loadPosition.settledAfter); valid {
				s.mu.Lock()
				canLower := s.manualRequest == "" && ctx.Err() == nil
				if canLower {
					s.atTestZero = false
					state, s.status.Movement = "lowering-test", "lowering-test"
				}
				s.mu.Unlock()
				if canLower {
					loadPosition.zeroGap, loadPosition.lastAdvance = gap, now
					sawMotion, deadline = false, now.Add(responseTimeout)
					err = sendLR5KByte(port, jogOpcode("down"))
				}
			}
		case state == "lowering-test":
			if stop, reason := loadPosition.monitor(now, deadline, sawMotion); stop {
				loadPosition.stopReason = reason
				loadPosition.settledAfter = time.Time{}
				err = sendConfirmed(crossheadStop, "load-stopping")
			}
		case state == "load-stopping" && !now.Before(deadline):
			return fmt.Errorf("arresto o quota finale della posizione carico provino non confermati")
		case jogOpcode(action) != 0 && state == "ready" && !moving:
			s.mu.Lock()
			stillHeld := ctx.Err() == nil && s.holdID != "" && time.Now().Before(s.holdUntil)
			if stillHeld {
				state = "jogging"
				s.status.Movement = state
				s.status.MotionConfirmed = false
				s.atTestZero = false
			}
			s.mu.Unlock()
			if stillHeld {
				sawMotion = false
				lastJogOpcode = jogOpcode(action)
				lastJogStatus = ""
				deadline = now.Add(responseTimeout)
				err = sendLR5KByte(port, lastJogOpcode)
			}
		case state == "jogging" && !sawMotion && !now.Before(deadline):
			s.mu.Lock()
			s.holdID = ""
			s.advanceMotionRevision()
			s.mu.Unlock()
			checkJog = true
			err = sendConfirmed(crossheadStop, "stopping")
		case (state == "returning" || state == "returning-test") && !now.Before(deadline):
			return fmt.Errorf("rientro a zero non confermato entro il tempo di sorveglianza")
		case state != "ready" && state != "jogging" && !now.Before(deadline):
			return fmt.Errorf("la LR5K non ha confermato il comando della traversa")
		}
		if err != nil {
			return err
		}
		// WinDAP polls with D2 7F throughout the serial session. The tag is
		// separate from the tags 70–7E used for STOP and zero confirmation.
		if !now.Before(nextStatusAt) {
			request := []byte{0xd2, 0x7f}
			n, err := port.Write(request)
			if err != nil {
				return fmt.Errorf("richiesta stato LR5K: %w", err)
			}
			if n != len(request) {
				return fmt.Errorf("richiesta stato LR5K incompleta")
			}
			nextStatusAt = now.Add(10 * time.Second)
		}
		n, err := port.Read(buffer[:])
		if err != nil {
			return err
		}
		for _, value := range buffer[:n] {
			reading, sample, message, argument := replies.read(value)
			if sample {
				at := time.Now()
				s.mu.Lock()
				s.last = at
				s.status.Current = float64(reading.Channel1)
				s.status.HasSignal = true
				s.mu.Unlock()
			}
			switch message {
			case 0xd2:
				if argument == pendingConfirmation {
					pendingConfirmation = 0
				}
			case 0xb6:
				moving = argument&0x0f != 0
				if state == "jogging" {
					lastJogStatus = fmt.Sprintf("B6 %02X", argument)
					s.mu.Lock()
					s.status.MotionConfirmed = moving
					s.mu.Unlock()
				}
				if state == "returning-test" {
					if moving {
						if direction := motionDirection(argument); direction != motionUp && direction != motionDown {
							return fmt.Errorf("movimento inatteso durante il ritorno alla posizione carico provino (B6 %02X)", argument)
						}
						if !sawMotion {
							deadline = time.Now().Add(returnTimeout)
						}
					} else if argument == 0 && sawMotion {
						s.mu.Lock()
						s.atTestZero = true
						s.mu.Unlock()
						waitForLoadBaseline(time.Now())
					}
				}
				if state == "lowering-test" || state == "load-stopping" {
					if moving {
						if motionDirection(argument) != motionDown {
							return fmt.Errorf("direzione inattesa durante la discesa della traversa (B6 %02X)", argument)
						}
						if state == "lowering-test" && !sawMotion {
							deadline = time.Now().Add(specimenLowerLimit)
						}
						loadPosition.settledAfter = time.Time{}
					} else if argument == 0 && state == "load-stopping" && loadPosition.settledAfter.IsZero() {
						loadPosition.settledAfter = time.Now().Add(crossheadStopSettle)
					} else if argument == 0 && state == "lowering-test" && sawMotion {
						return fmt.Errorf("la LR5K ha fermato la discesa prima del comando di arresto")
					}
				}
				if moving {
					sawMotion = true
					if state == "checking" {
						s.mu.Lock()
						s.atTestZero = false
						s.mu.Unlock()
					}
				} else if state == "returning" && sawMotion {
					setState("ready")
				}
			case 0xbf:
				if argument != 0 {
					return fmt.Errorf("errore %d segnalato dalla LR5K", argument)
				}
			}
		}
		if state == "load-stopping" && pendingConfirmation == 0 && !moving && !loadPosition.settledAfter.IsZero() {
			checkedAt := time.Now()
			if !checkedAt.Before(loadPosition.settledAfter) {
				gap, valid := loadPosition.probe.settledDistance(checkedAt, loadPosition.settledAfter)
				reason := loadPosition.stopReason
				if valid || reason != "" {
					travel := loadPosition.travel(gap)
					switch {
					case reason != "":
					case !sawMotion:
						reason = "La LR5K non ha confermato la discesa."
					case math.Abs(travel-specimenOffsetMM) > specimenToleranceMM:
						reason = fmt.Sprintf("Traversa ferma. Discesa misurata %s mm, richiesta 5 mm.", italianDecimal(travel, 1))
					}
					s.mu.Lock()
					state, s.status.Movement = "ready", "ready"
					s.status.MotionNote = reason
					if reason == "" {
						s.status.LoadPositionMM = &travel
					}
					s.mu.Unlock()
					loadPosition = nil
				}
			}
		}
		if pendingConfirmation == 0 && !moving && (state == "checking" || state == "stopping" || state == "zeroing") {
			s.mu.Lock()
			if s.status.HasSignal && time.Since(stoppedAt) >= crossheadStopSettle {
				if state == "zeroing" {
					s.status.ZeroSet = true
				}
				if checkJog && !sawMotion {
					if lastJogStatus == "" {
						s.status.MotionNote = fmt.Sprintf("Comando %02X inviato. Nessuna risposta B6 dalla LR5K.", lastJogOpcode)
					} else {
						s.status.MotionNote = fmt.Sprintf("Comando %02X inviato. Risposta %s senza movimento.", lastJogOpcode, lastJogStatus)
					}
				}
				checkJog = false
				state = "ready"
				s.status.Movement = "ready"
			}
			s.mu.Unlock()
		} else if state == "ready" && moving {
			return fmt.Errorf("movimento segnalato dalla LR5K durante l'attesa")
		}
	}
	return nil
}
