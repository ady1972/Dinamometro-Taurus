package main

import "math"

// lr5kReading stores the two floating point values without applying specimen
// geometry or a zero offset. Their interpretation was checked at rest.
type lr5kReading struct {
	Channel1 float32
	Channel2 float32
}

// lr5kDecoder decodes the ten-byte message observed in the LR5K v7.5
// recordings. It accepts input in chunks of arbitrary size.
type lr5kDecoder struct {
	frame [10]byte
	size  int
}

func (d *lr5kDecoder) push(value byte) (lr5kReading, bool) {
	if value&0x80 != 0 {
		d.size = 0
		if value&0xf0 == 0xe0 {
			d.frame[0] = value
			d.size = 1
		}
		return lr5kReading{}, false
	}
	if d.size == 0 {
		return lr5kReading{}, false
	}
	d.frame[d.size] = value
	d.size++
	if d.size < len(d.frame) {
		return lr5kReading{}, false
	}

	d.size = 0
	if d.frame[5] > 0x0f {
		return lr5kReading{}, false
	}
	reading := lr5kReading{
		Channel1: unpackLR5KFloat(d.frame[:5]),
		Channel2: unpackLR5KFloat(d.frame[5:]),
	}
	for _, value := range []float64{float64(reading.Channel1), float64(reading.Channel2)} {
		if math.IsInf(value, 0) || math.IsNaN(value) {
			return lr5kReading{}, false
		}
	}
	return reading, true
}

func unpackLR5KFloat(field []byte) float32 {
	bits := uint32(field[0] & 0x0f)
	for _, value := range field[1:] {
		bits = bits<<7 | uint32(value)
	}
	return math.Float32frombits(bits)
}
