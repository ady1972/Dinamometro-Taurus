package main

import (
	"context"
	"fmt"
	"io"
	"time"
)

// WinDAP requests the identity with BD. Its C0 command precedes the first
// measurement and starts the same console timer that C1 cancels.
func startLR5KReadings(ctx context.Context, link io.ReadWriter) error {
	const identify = 0xbd
	const startReadings = 0xc0
	identity := []byte("\xbdLR5K\x00v7.5\x00")

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sendLR5KByte(link, identify); err != nil {
		return fmt.Errorf("richiesta modello: %w", err)
	}
	var buffer [128]byte
	var matched, received int
	for ctx.Err() == nil {
		count, err := link.Read(buffer[:])
		received += count
		for _, value := range buffer[:count] {
			if value == identity[matched] {
				matched++
			} else {
				matched = 0
				if value == identity[0] {
					matched = 1
				}
			}
			if matched == len(identity) {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := sendLR5KByte(link, startReadings); err != nil {
					return fmt.Errorf("avvio del flusso: %w", err)
				}
				return nil
			}
		}
		if err != nil && err != io.EOF {
			return fmt.Errorf("lettura risposta modello: %w", err)
		}
		if err == io.EOF {
			break
		}
	}
	return fmt.Errorf("identità LR5K v7.5 non confermata (%d byte ricevuti nella verifica)", received)
}

func sendLR5KByte(link io.Writer, value byte) error {
	count, err := link.Write([]byte{value})
	if err == nil && count != 1 {
		return io.ErrShortWrite
	}
	return err
}

// Request the end of the measurement stream before closing the serial port.
// The port has a bounded read timeout so the quiet period can be observed.
func stopLR5KReadings(link io.ReadWriter) error {
	const stopReadings = 0xc1
	const quietPeriod = 250 * time.Millisecond
	if err := sendLR5KByte(link, stopReadings); err != nil {
		return fmt.Errorf("invio di fine letture: %w", err)
	}
	lastByte := time.Now()
	deadline := lastByte.Add(2 * time.Second)
	var buffer [256]byte
	for time.Now().Before(deadline) {
		count, err := link.Read(buffer[:])
		if err != nil {
			return fmt.Errorf("verifica di fine letture: %w", err)
		}
		now := time.Now()
		if count > 0 {
			lastByte = now
		} else if now.Sub(lastByte) >= quietPeriod {
			return nil
		}
	}
	return fmt.Errorf("ricezione ancora attiva dopo la richiesta di fine letture")
}
