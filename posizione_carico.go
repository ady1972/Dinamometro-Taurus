package main

import (
	"math"
	"time"
)

const (
	specimenOffsetMM    = 5.0
	specimenToleranceMM = 0.5
	specimenLowerLimit  = 10 * time.Second
	specimenProgress    = 2 * time.Second
)

type specimenPosition struct {
	probe        *extensometer
	zeroGap      float64
	settledAfter time.Time
	lastAdvance  time.Time
	best         float64
	stopReason   string
}

func (p *specimenPosition) travel(gap float64) float64 {
	// Down is supervised by the LR5K. The optical gap can increase or
	// decrease according to the sensor mounting.
	return math.Abs(gap - p.zeroGap)
}

func (p *specimenPosition) monitor(now, deadline time.Time, confirmed bool) (bool, string) {
	gap, _ := p.probe.measurement(now)
	if gap == nil {
		return true, "Segnale del sensore USB perso durante la discesa."
	}
	if !now.Before(deadline) {
		if !confirmed {
			return true, "La LR5K non ha confermato la discesa."
		}
		return true, "Tempo di discesa esaurito."
	}
	travel := p.travel(*gap)
	if travel >= specimenOffsetMM {
		return true, ""
	}
	if travel >= p.best+0.2 {
		p.best, p.lastAdvance = travel, now
	}
	if now.Sub(p.lastAdvance) >= specimenProgress {
		return true, "Il sensore USB non rileva avanzamento durante la discesa."
	}
	return false, ""
}
