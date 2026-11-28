package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

type loadSummary struct {
	samples int
	peak    float64
	bytes   int
	silence time.Duration
}

func italianDecimal(value float64, digits int) string {
	return strings.Replace(strconv.FormatFloat(value, 'f', digits, 64), ".", ",", 1)
}

type loadCSV struct {
	output *csv.Writer
	area   float64
}

func newLoadCSV(destination io.Writer, area float64) (loadCSV, error) {
	if _, err := io.WriteString(destination, "\uFEFF"); err != nil {
		return loadCSV{}, err
	}
	output := csv.NewWriter(destination)
	output.Comma = ';'
	header := []string{"tempo_ricezione_s", "carico_N"}
	if area > 0 {
		header = append(header, "sforzo_N_mm2")
	}
	return loadCSV{output, area}, output.Write(header)
}

func (c loadCSV) write(seconds, load float64) error {
	row := []string{italianDecimal(seconds, 6), italianDecimal(load, 8)}
	if c.area > 0 {
		row = append(row, italianDecimal(load/c.area, 8))
	}
	return c.output.Write(row)
}

func (c loadCSV) flush() error {
	c.output.Flush()
	return c.output.Error()
}

func recordLoad(ctx context.Context, source io.Reader, destination io.Writer, progress io.Writer, area float64, selectSample func(seconds, load float64) (recordedTime float64, keep bool)) (result loadSummary, err error) {
	output, err := newLoadCSV(destination, area)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, output.flush()) }()

	var decoder lr5kDecoder
	buffer := make([]byte, 256)
	start := time.Now()
	nextUpdate := start
	lastSample := start
	const staleAfter = time.Second
	var current float64
	for ctx.Err() == nil {
		count, readErr := source.Read(buffer)
		now := time.Now()
		result.bytes += count
		for _, value := range buffer[:count] {
			if ctx.Err() != nil {
				break
			}
			reading, complete := decoder.push(value)
			if !complete {
				continue
			}
			current = float64(reading.Channel1)
			elapsed := now.Sub(start).Seconds()
			if selectSample != nil {
				var keep bool
				elapsed, keep = selectSample(elapsed, current)
				if !keep {
					continue
				}
			}
			if result.samples == 0 || current > result.peak {
				result.peak = current
			}
			result.samples++
			lastSample = now
			if err := output.write(elapsed, current); err != nil {
				return result, err
			}
		}
		if !now.Before(nextUpdate) {
			if err := output.flush(); err != nil {
				return result, err
			}
			switch {
			case result.samples == 0:
				fmt.Fprintf(progress, "In attesa di campioni LR5K | Byte ricevuti %d\n", result.bytes)
			case now.Sub(lastSample) >= staleAfter:
				fmt.Fprintf(progress, "Nessun nuovo campione da %s | Campioni %d | Byte ricevuti %d\n",
					now.Sub(lastSample).Round(100*time.Millisecond), result.samples, result.bytes)
			default:
				fmt.Fprintf(progress, "Carico %s N | Picco %s N | Campioni %d\n",
					italianDecimal(current, 2), italianDecimal(result.peak, 2), result.samples)
			}
			nextUpdate = now.Add(time.Second)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return result, readErr
		}
	}
	result.silence = time.Since(lastSample)
	return result, nil
}
