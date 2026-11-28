package main

// This heuristic detects the fast load drop seen in the LR5K tensile-test
// captures. The caller holds the first detected result for the session.
type ruptureDetector struct {
	lastNearPeak float64
	dropStarted  float64
	lowSamples   int
}

func (d *ruptureDetector) observe(seconds, load, peak float64) bool {
	const minimumPeak = 5.0
	const nearPeak = 0.90
	const remainingLoad = 0.50
	const dropWindow = 0.5
	const requiredSamples = 4
	if peak < minimumPeak || load >= nearPeak*peak {
		d.lastNearPeak = seconds
		d.lowSamples = 0
		return false
	}
	if load > remainingLoad*peak || (d.lowSamples == 0 && seconds-d.lastNearPeak > dropWindow) {
		d.lowSamples = 0
		return false
	}
	if d.lowSamples == 0 {
		d.dropStarted = seconds
	}
	d.lowSamples++
	return d.lowSamples == requiredSamples
}
